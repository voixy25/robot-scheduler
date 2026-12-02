package engine

import (
	"context"
	"time"

	pb "example.com/robot-scheduler/gen/perception/v1"
)

type batchInbox chan []*pendingFrame

func (e *Engine) dispatch(ctx context.Context, available <-chan batchInbox) {
	for {
		e.mu.Lock()
		drained := e.closed && e.queue.len() == 0
		e.mu.Unlock()
		if drained {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-e.changed:
		case inbox := <-available:
			batch := e.awaitBatch(ctx)
			inbox <- batch
			if len(batch) == 0 {
				return
			}
		}
	}
}

// awaitBatch is called only after a worker offers to take the batch. Until
// dispatch, frames stay in the priority queue and count toward its capacity.
func (e *Engine) awaitBatch(ctx context.Context) []*pendingFrame {
	target := min(e.config.BatchSize, e.config.QueueSize)
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for ctx.Err() == nil {
		e.mu.Lock()
		var delay time.Duration
		queued := e.queue.len()
		if queued > 0 {
			delay = time.Until(e.queue.oldest.submittedAt.Add(e.config.BatchWait))
			if queued >= target || e.closed || delay <= 0 {
				batch := e.takeBatch(min(queued, target))
				e.mu.Unlock()
				return batch
			}
		}
		closed := e.closed
		e.mu.Unlock()
		if closed {
			return nil
		}
		var timeout <-chan time.Time
		if delay > 0 {
			if timer == nil {
				timer = time.NewTimer(delay)
			} else {
				timer.Reset(delay)
			}
			timeout = timer.C
		}
		select {
		case <-ctx.Done():
			return nil
		case <-e.changed:
		case <-timeout:
		}
	}
	return nil
}

func (e *Engine) takeBatch(size int) []*pendingFrame {
	batch := make([]*pendingFrame, size)
	for i := range batch {
		batch[i] = e.queue.pop()
	}
	e.stats.Pending -= uint64(size)
	e.stats.InFlight += uint64(size)
	return batch
}

func (e *Engine) work(ctx context.Context, available chan<- batchInbox, stop <-chan struct{}) {
	inbox := make(batchInbox)
	for {
		select {
		case <-stop:
			return
		case available <- inbox:
		}
		batch := <-inbox
		if len(batch) == 0 {
			return
		}
		e.runBatch(ctx, batch)
	}
}

func (e *Engine) runBatch(ctx context.Context, batch []*pendingFrame) {
	size := uint64(len(batch))
	if ctx.Err() != nil {
		e.mu.Lock()
		e.stats.InFlight -= size
		e.stats.Dropped += size
		e.stats.DroppedCanceled += size
		e.mu.Unlock()
		return
	}
	frames := make([]*pb.Frame, len(batch))
	for i, frame := range batch {
		frames[i] = frame.frame
	}
	detections, err := e.infer(ctx, frames)
	finishedAt := time.Now()

	e.mu.Lock()
	defer e.mu.Unlock()
	e.stats.InFlight -= size
	e.stats.Batches++
	if err != nil || detections < 0 {
		e.stats.Failed += size
	} else {
		e.stats.Completed += size
		e.stats.Detections += uint64(detections)
	}
	for _, frame := range batch {
		e.latencies.add(finishedAt.Sub(frame.submittedAt))
	}
}
