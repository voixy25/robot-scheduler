package engine

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
)

type recordingObserver struct {
	mu         sync.Mutex
	dispatched int
	batches    int
	completed  int
	failed     int
	latencies  []time.Duration
}

func (o *recordingObserver) Dispatched(frames int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.dispatched += frames
	o.batches++
}

func (o *recordingObserver) Finished(latency time.Duration, failed bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.latencies = append(o.latencies, latency)
	if failed {
		o.failed++
	} else {
		o.completed++
	}
}

func TestObserverSeesDispatchAndLatency(t *testing.T) {
	for _, test := range []struct {
		name          string
		err           error
		wantCompleted int
		wantFailed    int
	}{
		{"success", nil, 3, 0},
		{"failure", errors.New("sidecar down"), 0, 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			observer := &recordingObserver{}
			config := Config{QueueSize: 4, BatchSize: 2, Workers: 1, Observer: observer}
			e := newTestEngine(t, config, func(context.Context, []*pb.Frame) (int, error) {
				return 0, test.err
			})
			for i := range 3 {
				e.Submit(testFrame(uint64(i+1), 1))
			}
			e.Close()
			e.Run(context.Background())

			observer.mu.Lock()
			defer observer.mu.Unlock()
			if observer.dispatched != 3 || observer.batches != 2 {
				t.Fatalf("dispatched %d frames in %d batches, want 3 in 2", observer.dispatched, observer.batches)
			}
			if observer.completed != test.wantCompleted || observer.failed != test.wantFailed {
				t.Fatalf("completed %d failed %d, want %d and %d",
					observer.completed, observer.failed, test.wantCompleted, test.wantFailed)
			}
			for _, latency := range observer.latencies {
				if latency < 0 {
					t.Fatalf("negative latency %v", latency)
				}
			}
		})
	}
}

func TestCanceledBatchIsNotReportedFinished(t *testing.T) {
	observer := &recordingObserver{}
	ctx, cancel := context.WithCancel(context.Background())
	config := Config{QueueSize: 4, BatchSize: 1, Workers: 1, Observer: observer}
	e := newTestEngine(t, config, func(context.Context, []*pb.Frame) (int, error) { return 0, nil })
	if err := e.SetSettings(Settings{BatchSize: 1, ArtificialDelayMS: 10_000}); err != nil {
		t.Fatal(err)
	}
	e.Submit(testFrame(1, 1))
	done := make(chan struct{})
	go func() { defer close(done); e.Run(ctx) }()
	time.Sleep(20 * time.Millisecond)
	cancel()
	<-done

	observer.mu.Lock()
	defer observer.mu.Unlock()
	if observer.completed+observer.failed != 0 {
		t.Fatalf("canceled frames reported finished: %+v", observer)
	}
}
