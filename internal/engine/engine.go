// Package engine schedules sensor frames for batched inference.
package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
)

// Config sets queue capacity, worker count, and batch limits.
type Config struct {
	QueueSize int
	BatchSize int
	Workers   int
	BatchWait time.Duration
	// Gyro thresholds are rad/s. A zero high threshold disables adaptive batching.
	GyroLowThreshold  float64
	GyroHighThreshold float64
	// Observer, if set, receives dispatch and completion events (for example Prometheus metrics).
	Observer Observer
	// Decide, if set, receives each frame's scheduling decisions (for example
	// session playback, which labels every captured frame with its outcome).
	Decide DecideFunc
}

// Observer receives scheduling events. Methods are called outside the engine
// lock from several goroutines, so implementations must be concurrency-safe
// and must not block.
type Observer interface {
	// Dispatched reports a batch of frames handed to an inference worker.
	Dispatched(frames int)
	// Finished reports one frame's submit-to-reply latency once its inference
	// call returns. Frames canceled before their call starts are not reported.
	Finished(latency time.Duration, failed bool)
}

type noopObserver struct{}

func (noopObserver) Dispatched(int)               {}
func (noopObserver) Finished(time.Duration, bool) {}

// InferFunc returns the number of detections in a batch. It may be called
// concurrently and should stop promptly when its context is canceled.
type InferFunc func(context.Context, []*pb.Frame) (int, error)

// Engine owns the bounded queue and worker pool for one inference run.
type Engine struct {
	config  Config
	infer   InferFunc
	changed chan struct{}
	runOnce sync.Once

	mu             sync.Mutex
	closed         bool
	queue          pendingQueue
	stats          Stats
	latencies      latencySamples
	settings       Settings
	startedAt      time.Time
	lastAccepted   time.Duration
	hasAccepted    bool
	adaptiveBatch  int
	highVelocity   bool
	previousGray   []byte
	previousWidth  uint32
	previousHeight uint32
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
	if math.IsNaN(config.GyroLowThreshold) || math.IsInf(config.GyroLowThreshold, 0) || config.GyroLowThreshold < 0 || math.IsNaN(config.GyroHighThreshold) || math.IsInf(config.GyroHighThreshold, 0) || config.GyroHighThreshold < 0 || (config.GyroHighThreshold > 0 && config.GyroLowThreshold >= config.GyroHighThreshold) {
		return nil, errors.New("gyro thresholds must be finite and satisfy 0 <= low < high, or high must be zero to disable")
	}
	if infer == nil {
		return nil, errors.New("inference function is required")
	}
	if config.Observer == nil {
		config.Observer = noopObserver{}
	}
	return &Engine{
		config: config, infer: infer, queue: newPendingQueue(), changed: make(chan struct{}, 1),
		startedAt: time.Now(), settings: Settings{BatchSize: config.BatchSize, MaxDropIntervalMS: 1000},
	}, nil
}

// Submit offers an immutable frame to the bounded queue. At capacity, a frame
// normally displaces the weakest pending frame only if its priority is higher.
func (e *Engine) Submit(frame *pb.Frame) {
	e.SubmitMotion(frame, motionPriority(frame), time.Since(e.startedAt))
}

// SubmitMotion offers a frame with its measured motion and monotonic capture
// offset. Forced samples get dispatch priority and remain queued until served.
func (e *Engine) SubmitMotion(frame *pb.Frame, priority float64, elapsed time.Duration) {
	e.SubmitMotionWithIMU(frame, priority, elapsed, frame != nil && frame.Imu != nil)
}

// SubmitMotionWithIMU distinguishes real IMU readings from placeholder data.
func (e *Engine) SubmitMotionWithIMU(frame *pb.Frame, priority float64, elapsed time.Duration, hasIMU bool) {
	verdicts := e.newDecisions()
	e.mu.Lock()
	e.submit(&verdicts, frame, priority, elapsed, hasIMU)
	e.mu.Unlock()
	e.deliver(verdicts)
}

// submit applies the motion gate and queue policy. The caller holds e.mu.
func (e *Engine) submit(verdicts *decisions, frame *pb.Frame, priority float64, elapsed time.Duration, hasIMU bool) {
	submittedAt := time.Now()
	e.stats.Submitted++
	if e.closed || frame == nil || elapsed < 0 || priority < 0 || math.IsNaN(priority) || math.IsInf(priority, 0) {
		e.stats.Rejected++
		e.stats.Dropped++
		if frame != nil {
			verdicts.add(frame.Id, DecisionRejected)
		}
		return
	}
	visual, urgent, compared := e.visualChange(frame)
	if hasIMU && frame.Imu != nil {
		priority = max(priority, motionPriority(frame))
	}
	if compared {
		if hasIMU {
			priority = max(priority, visual)
		} else {
			// Recompute visual scores from pixels for both new and older RSFs.
			priority = visual
		}
	}
	if hasIMU {
		e.updateGyro(frame)
	}
	if e.highVelocity {
		// Retain an urgent frame, or the newest frame, until the incoming
		// sample has passed the motion gate.
		var keep *pendingFrame
		if e.queue.len() > 0 {
			keep = e.queue.newest
			if e.queue.highest.frames[0].urgent {
				keep = e.queue.highest.frames[0]
			}
		}
		for e.queue.len() > 1 {
			drop := e.queue.oldest
			if drop == keep {
				drop = drop.next
			}
			e.queue.remove(drop)
			e.stats.Dropped++
			e.stats.DroppedOverload++
			verdicts.record(drop, DecisionDroppedOverload)
		}
		e.stats.Pending = uint64(e.queue.len())
		e.signalChange()
	}
	lowMotion := priority < e.settings.MotionThreshold
	interval := time.Duration(e.settings.MaxDropIntervalMS) * time.Millisecond
	due := !e.hasAccepted || (interval > 0 && elapsed-e.lastAccepted >= interval)
	forced := lowMotion && due
	if lowMotion && !forced && !urgent {
		e.stats.Dropped++
		e.stats.DroppedMotion++
		verdicts.add(frame.Id, DecisionDroppedMotion)
		return
	}
	if e.highVelocity {
		// Keep only the newest capture while turning rapidly.
		if e.queue.len() > 0 && e.queue.highest.frames[0].urgent && !urgent {
			e.stats.Dropped++
			e.stats.DroppedOverload++
			verdicts.add(frame.Id, DecisionDroppedOverload)
			return
		}
		for e.queue.len() > 0 {
			verdicts.record(e.queue.oldest, DecisionDroppedOverload)
			e.queue.remove(e.queue.oldest)
			e.stats.Dropped++
			e.stats.DroppedOverload++
		}
		e.stats.Pending = 0
	}
	if e.queue.len() == e.config.QueueSize {
		e.stats.Dropped++
		e.stats.DroppedOverload++
		weakest := e.queue.lowest.frames[0]
		if priority <= weakest.motion && due {
			forced = true
		}
		if (!urgent && (weakest.protected || (!forced && priority <= weakest.motion))) || (urgent && weakest.urgent) {
			verdicts.add(frame.Id, DecisionDroppedOverload)
			return
		}
		verdicts.record(weakest, DecisionDroppedOverload)
		e.queue.remove(weakest)
	}
	e.lastAccepted = max(e.lastAccepted, elapsed)
	e.hasAccepted = true
	verdict := DecisionAccepted
	if forced {
		e.stats.Forced++
		verdict = DecisionForced
	}
	verdicts.add(frame.Id, verdict)
	e.queue.push(&pendingFrame{frame: frame, submittedAt: submittedAt, motion: priority, sequence: e.stats.Submitted, protected: forced, urgent: urgent})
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
	verdicts := e.newDecisions()
	e.mu.Lock()
	for frame := e.queue.oldest; frame != nil; frame = frame.next {
		verdicts.record(frame, DecisionDroppedCanceled)
	}
	e.closed = true
	e.stats.Dropped += e.stats.Pending
	e.stats.DroppedCanceled += e.stats.Pending
	e.stats.Pending = 0
	e.queue = newPendingQueue()
	e.mu.Unlock()
	e.deliver(verdicts)
}
