// Package engine schedules sensor frames for batched inference.
package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	pb "example.com/robot-scheduler/gen/perception/v1"
)

// Config sets queue capacity, worker count, and batch limits.
type Config struct {
	QueueSize int
	BatchSize int
	Workers   int
	BatchWait time.Duration
}

// InferFunc returns the number of detections in a batch. It may be called
// concurrently and should stop promptly when its context is canceled.
type InferFunc func(context.Context, []*pb.Frame) (int, error)

// Engine owns the bounded queue and worker pool for one inference run.
type Engine struct {
	config  Config
	infer   InferFunc
	changed chan struct{}
	runOnce sync.Once

	mu        sync.Mutex
	closed    bool
	queue     pendingQueue
	stats     Stats
	latencies latencySamples
}

// New constructs a scheduler. Call Run to start processing submitted frames.
func New(config Config, infer InferFunc) (*Engine, error) {
	if config.QueueSize < 1 || config.QueueSize > 65536 {
		return nil, fmt.Errorf("queue size must be in [1, 65536], got %d", config.QueueSize)
	}
	if config.BatchSize < 1 || config.BatchSize > 32 {
		return nil, fmt.Errorf("batch size must be in [1, 32], got %d", config.BatchSize)
	}
	if config.Workers < 1 || config.Workers > 64 {
		return nil, fmt.Errorf("worker count must be in [1, 64], got %d", config.Workers)
	}
	if config.BatchWait < 0 {
		return nil, fmt.Errorf("batch wait must be nonnegative, got %v", config.BatchWait)
	}
	if infer == nil {
		return nil, errors.New("inference function is required")
	}
	return &Engine{config: config, infer: infer, queue: newPendingQueue(), changed: make(chan struct{}, 1)}, nil
}

// Submit offers an immutable frame to the bounded queue. At capacity, a frame
// displaces the weakest pending frame only if it has strictly higher priority.
func (e *Engine) Submit(frame *pb.Frame) {
	submittedAt := time.Now()
	priority := motionPriority(frame)

	e.mu.Lock()
	defer e.mu.Unlock()
	e.stats.Submitted++
	if e.closed || frame == nil {
		e.stats.Rejected++
		e.stats.Dropped++
		return
	}
	if e.queue.len() == e.config.QueueSize {
		e.stats.Dropped++
		e.stats.DroppedOverload++
		weakest := e.queue.lowest.frames[0]
		if priority <= weakest.motion {
			return
		}
		e.queue.remove(weakest)
	}
	e.queue.push(&pendingFrame{frame: frame, submittedAt: submittedAt, motion: priority, sequence: e.stats.Submitted})
	e.stats.Pending = uint64(e.queue.len())
	e.stats.PeakPending = max(e.stats.PeakPending, e.stats.Pending)
	e.signalChange()
}

// Close stops acceptance and wakes the dispatcher to flush pending batches.
func (e *Engine) Close() {
	e.mu.Lock()
	e.closed = true
	e.mu.Unlock()
	e.signalChange()
}

// Run blocks until the queue drains after Close, or ctx is canceled and the
// running inference calls return. The engine executes a single run.
func (e *Engine) Run(ctx context.Context) {
	e.runOnce.Do(func() {
		available := make(chan batchInbox)
		stop := make(chan struct{})
		var workers sync.WaitGroup
		for i := 0; i < e.config.Workers; i++ {
			workers.Add(1)
			go func() {
				defer workers.Done()
				e.work(ctx, available, stop)
			}()
		}
		e.dispatch(ctx, available)
		e.discardPending()
		close(stop)
		workers.Wait()
	})
}

func (e *Engine) signalChange() {
	select {
	case e.changed <- struct{}{}:
	default:
	}
}

func (e *Engine) discardPending() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.closed = true
	e.stats.Dropped += e.stats.Pending
	e.stats.DroppedCanceled += e.stats.Pending
	e.stats.Pending = 0
	e.queue = newPendingQueue()
}
