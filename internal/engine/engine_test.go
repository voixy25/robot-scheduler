package engine

import (
	"context"
	"fmt"
	"math"
	"reflect"
	"sync"
	"testing"
	"time"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
)

func TestNewRejectsInvalidConfig(t *testing.T) {
	infer := func(context.Context, []*pb.Frame) (int, error) { return 0, nil }
	valid := Config{QueueSize: 1, BatchSize: 1, Workers: 1}
	for _, test := range []struct {
		name   string
		config Config
		infer  InferFunc
	}{
		{"zero queue capacity", Config{BatchSize: 1, Workers: 1}, infer},
		{"oversized queue", Config{QueueSize: 65537, BatchSize: 1, Workers: 1}, infer},
		{"zero batch size", Config{QueueSize: 1, Workers: 1}, infer},
		{"oversized batch", Config{QueueSize: 1, BatchSize: 33, Workers: 1}, infer},
		{"zero workers", Config{QueueSize: 1, BatchSize: 1}, infer},
		{"too many workers", Config{QueueSize: 1, BatchSize: 1, Workers: 65}, infer},
		{"negative wait", Config{QueueSize: 1, BatchSize: 1, Workers: 1, BatchWait: -1}, infer},
		{"missing inference", valid, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			if e, err := New(test.config, test.infer); err == nil || e != nil {
				t.Fatalf("New = (%p, %v), want no engine and an error", e, err)
			}
		})
	}
}

func TestPriorityAndOverload(t *testing.T) {
	var batches [][]uint64
	e := newTestEngine(t, Config{QueueSize: 4, BatchSize: 2, Workers: 1}, func(_ context.Context, batch []*pb.Frame) (int, error) {
		var ids []uint64
		for _, frame := range batch {
			ids = append(ids, frame.Id)
		}
		batches = append(batches, ids)
		return len(batch), nil
	})
	for i, gyro := range []float32{0.1, 1.5, 0.9, -2.6, 0.9, 0.9} {
		e.Submit(testFrame(uint64(i+1), gyro))
	}
	e.Close()
	e.Run(context.Background())

	if want := [][]uint64{{4, 2}, {3, 5}}; !reflect.DeepEqual(batches, want) {
		t.Fatalf("batches = %v, want %v", batches, want)
	}
	stats := e.Stats()
	if stats.Submitted != 6 || stats.DroppedOverload != 2 || stats.Completed != 4 || stats.Detections != 4 || stats.Batches != 2 || stats.PeakPending != 4 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	checkConservation(t, stats)
}

func TestRegularlyServesOldestPendingFrame(t *testing.T) {
	var ids []uint64
	e := newTestEngine(t, Config{QueueSize: 10, BatchSize: 1, Workers: 1}, func(_ context.Context, batch []*pb.Frame) (int, error) {
		ids = append(ids, batch[0].Id)
		return 0, nil
	})
	for id := uint64(1); id <= 10; id++ {
		e.Submit(testFrame(id, float32(id)))
	}
	e.Close()
	e.Run(context.Background())
	if want := []uint64{10, 9, 8, 7, 6, 5, 4, 1, 3, 2}; !reflect.DeepEqual(ids, want) {
		t.Fatalf("inference order = %v, want %v", ids, want)
	}
}

func TestDispatchesPartialBatchOnTimeout(t *testing.T) {
	started := make(chan int, 1)
	e := newTestEngine(t, Config{QueueSize: 8, BatchSize: 4, Workers: 1, BatchWait: time.Millisecond}, func(_ context.Context, batch []*pb.Frame) (int, error) {
		started <- len(batch)
		return 0, nil
	})
	done := startEngine(t, e)
	e.Submit(&pb.Frame{Id: 1})
	if batchSize := receive(t, started); batchSize != 1 {
		t.Fatalf("batch size = %d, want 1", batchSize)
	}
	e.Close()
	receive(t, done)
	stats := e.Stats()
	if stats.LatencyP50MS <= 0 || stats.LatencyP95MS < stats.LatencyP50MS || stats.LatencyP99MS < stats.LatencyP95MS {
		t.Fatalf("invalid latency percentiles: %+v", stats)
	}
}

func TestCloseFlushesPartialBatchAndRejectsLateSubmissions(t *testing.T) {
	started := make(chan int, 1)
	e := newTestEngine(t, Config{QueueSize: 8, BatchSize: 4, Workers: 1, BatchWait: time.Hour}, func(_ context.Context, batch []*pb.Frame) (int, error) {
		started <- len(batch)
		return 0, nil
	})
	done := startEngine(t, e)
	e.Submit(&pb.Frame{Id: 1})
	e.Submit(nil)
	e.Close()
	e.Close()
	e.Submit(&pb.Frame{Id: 2})
	if batchSize := receive(t, started); batchSize != 1 {
		t.Fatalf("batch size = %d, want 1", batchSize)
	}
	receive(t, done)
	stats := e.Stats()
	if stats.Rejected != 2 || stats.Completed != 1 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	checkConservation(t, stats)
}

func TestQueueCapacityBoundsAllFramesWaitingForWorkers(t *testing.T) {
	started := make(chan struct{}, 10)
	release := make(chan struct{})
	var releaseOnce sync.Once
	stopBlocking := func() { releaseOnce.Do(func() { close(release) }) }
	defer stopBlocking()
	e := newTestEngine(t, Config{QueueSize: 2, BatchSize: 8, Workers: 2, BatchWait: time.Hour}, func(_ context.Context, batch []*pb.Frame) (int, error) {
		started <- struct{}{}
		<-release
		return len(batch), nil
	})
	done := startEngine(t, e)
	for id := uint64(1); id <= 4; id += 2 {
		e.Submit(testFrame(id, 1))
		e.Submit(testFrame(id+1, 1))
		receive(t, started)
	}
	for id := uint64(5); id <= 9; id++ {
		e.Submit(testFrame(id, float32(id)))
	}
	stats := e.Stats()
	if stats.Pending != 2 || stats.PeakPending != 2 || stats.InFlight != 4 || stats.DroppedOverload != 3 {
		t.Fatalf("while workers are busy: %+v", stats)
	}
	checkConservation(t, stats)
	e.Close()
	stopBlocking()
	receive(t, done)
	if stats := e.Stats(); stats.Completed != 6 || stats.Batches != 3 {
		t.Fatalf("after workers drained: %+v", stats)
	}
}

func TestCancellationAccountsForPendingAndInFlightFrames(t *testing.T) {
	started := make(chan struct{}, 1)
	e := newTestEngine(t, Config{QueueSize: 2, BatchSize: 1, Workers: 1}, func(ctx context.Context, _ []*pb.Frame) (int, error) {
		started <- struct{}{}
		<-ctx.Done()
		return 0, ctx.Err()
	})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan struct{})
	go func() {
		e.Run(ctx)
		close(done)
	}()
	e.Submit(testFrame(1, float32(math.NaN())))
	receive(t, started)
	e.Submit(&pb.Frame{Id: 2})
	e.Submit(&pb.Frame{Id: 3})
	cancel()
	receive(t, done)
	stats := e.Stats()
	if stats.Failed != 1 || stats.Batches != 1 || stats.DroppedCanceled != 2 || stats.Pending != 0 || stats.InFlight != 0 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	checkConservation(t, stats)
}

func TestConcurrentSubmitAndClose(t *testing.T) {
	e := newTestEngine(t, Config{QueueSize: 32, BatchSize: 4, Workers: 2}, func(_ context.Context, batch []*pb.Frame) (int, error) {
		return len(batch), nil
	})
	done := startEngine(t, e)
	ready := make(chan struct{}, 4)
	start := make(chan struct{})
	var producers sync.WaitGroup
	for producer := 0; producer < 4; producer++ {
		producers.Add(1)
		go func() {
			defer producers.Done()
			e.Submit(testFrame(1, 1))
			ready <- struct{}{}
			<-start
			for id := uint64(2); id <= 200; id++ {
				e.Submit(testFrame(id, float32(id)))
				checkConservation(t, e.Stats())
			}
		}()
	}
	for producer := 0; producer < 4; producer++ {
		receive(t, ready)
	}
	close(start)
	e.Close()
	producers.Wait()
	receive(t, done)
	stats := e.Stats()
	if stats.Submitted != 800 || stats.Pending != 0 || stats.InFlight != 0 || stats.PeakPending > 32 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	checkConservation(t, stats)
}

func BenchmarkBatching(b *testing.B) {
	const framesPerBurst = 32
	for _, batchSize := range []int{1, 8} {
		b.Run(fmt.Sprintf("batch_%d", batchSize), func(b *testing.B) {
			inferred := make(chan int, framesPerBurst)
			e := newTestEngine(b, Config{QueueSize: framesPerBurst, BatchSize: batchSize, Workers: 2, BatchWait: 100 * time.Microsecond}, func(_ context.Context, batch []*pb.Frame) (int, error) {
				inferred <- len(batch)
				return len(batch), nil
			})
			done := startEngine(b, e)
			frames := make([]*pb.Frame, framesPerBurst)
			for i := range frames {
				frames[i] = testFrame(uint64(i), float32(i%7))
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				for _, frame := range frames {
					e.Submit(frame)
				}
				for received := 0; received < framesPerBurst; {
					received += <-inferred
				}
			}
			b.StopTimer()
			e.Close()
			receive(b, done)
			stats := e.Stats()
			b.ReportMetric(float64(stats.Completed)/float64(stats.Batches), "frames/batch")
			b.ReportMetric(stats.LatencyP95MS, "p95-ms")
		})
	}
}

func testFrame(id uint64, gyro float32) *pb.Frame {
	return &pb.Frame{Id: id, Imu: &pb.Imu{GyroZ: gyro}}
}

func newTestEngine(t testing.TB, config Config, infer InferFunc) *Engine {
	t.Helper()
	engine, err := New(config, infer)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return engine
}

func startEngine(t testing.TB, e *Engine) <-chan struct{} {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan struct{})
	go func() {
		e.Run(ctx)
		close(done)
	}()
	return done
}

func receive[T any](t testing.TB, channel <-chan T) T {
	t.Helper()
	select {
	case value := <-channel:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for scheduler")
		var zero T
		return zero
	}
}

func checkConservation(t *testing.T, stats Stats) {
	t.Helper()
	if accounted := stats.Dropped + stats.Completed + stats.Failed + stats.Pending + stats.InFlight; accounted != stats.Submitted {
		t.Errorf("submitted %d, accounted for %d: %+v", stats.Submitted, accounted, stats)
	}
	if dropped := stats.DroppedMotion + stats.DroppedOverload + stats.DroppedCanceled + stats.Rejected; dropped != stats.Dropped {
		t.Errorf("dropped %d, accounted for %d: %+v", stats.Dropped, dropped, stats)
	}
}
