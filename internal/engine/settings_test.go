package engine

import (
	"context"
	"math"
	"slices"
	"testing"
	"time"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
)

func TestMotionGateUsesCaptureClockAndProtectsForcedFrames(t *testing.T) {
	var seen []uint64
	e := newTestEngine(t, Config{QueueSize: 2, BatchSize: 1, Workers: 1}, func(_ context.Context, frames []*pb.Frame) (int, error) {
		seen = append(seen, frames[0].Id)
		return 0, nil
	})
	settings := Settings{BatchSize: 1, MotionThreshold: 5, MaxDropIntervalMS: 100}
	if err := e.SetSettings(settings); err != nil {
		t.Fatal(err)
	}
	for i, sample := range []struct{ offset, score int }{
		{0, 0}, {20, 1}, {40, 5}, {139, 4}, {140, 0}, {141, 80}, {240, 0},
	} {
		e.SubmitMotion(&pb.Frame{Id: uint64(i + 1)}, float64(sample.score), time.Duration(sample.offset)*time.Millisecond)
	}
	e.Close()
	e.Run(context.Background())
	if !slices.Equal(seen, []uint64{1, 5}) {
		t.Fatalf("processed %v, want protected first and periodic samples", seen)
	}
	stats := e.Stats()
	checkConservation(t, stats)
	if stats.DroppedMotion != 2 || stats.Forced != 2 || stats.DroppedOverload != 3 {
		t.Fatalf("unexpected accounting %+v", stats)
	}
}

func TestSettingsChangeWakesDispatcherAndInvalidUpdateIsAtomic(t *testing.T) {
	batches := make(chan int, 2)
	e := newTestEngine(t, Config{QueueSize: 8, BatchSize: 8, Workers: 1, BatchWait: time.Hour}, func(_ context.Context, frames []*pb.Frame) (int, error) {
		batches <- len(frames)
		return 0, nil
	})
	done := startEngine(t, e)
	e.Submit(&pb.Frame{Id: 1})
	before := e.Settings()
	for _, update := range []Settings{
		{BatchSize: 0}, {BatchSize: 33}, {BatchSize: 1, ArtificialDelayMS: -1}, {BatchSize: 1, MaxDropIntervalMS: -1}, {BatchSize: 1, MotionThreshold: -1}, {BatchSize: 1, MotionThreshold: math.NaN()}, {BatchSize: 1, MotionThreshold: math.Inf(1)},
	} {
		if err := e.SetSettings(update); err == nil || e.Settings() != before {
			t.Fatalf("accepted partial or invalid update %+v", update)
		}
	}
	before.BatchSize = 1
	before.ArtificialDelayMS = 5
	start := time.Now()
	if err := e.SetSettings(before); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, batches); got != 1 || time.Since(start) < 5*time.Millisecond {
		t.Fatal("batch size or delay ignored")
	}
	e.Close()
	receive(t, done)
}

func TestCancelArtificialDelay(t *testing.T) {
	e := newTestEngine(t, Config{QueueSize: 1, BatchSize: 1, Workers: 1}, func(context.Context, []*pb.Frame) (int, error) {
		t.Error("canceled batch reached inference")
		return 0, nil
	})
	if err := e.SetSettings(Settings{BatchSize: 1, ArtificialDelayMS: 60000}); err != nil {
		t.Fatal(err)
	}
	e.Submit(&pb.Frame{Id: 1})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); e.Run(ctx) }()
	deadline := time.After(5 * time.Second)
	for e.Stats().InFlight != 1 {
		select {
		case <-deadline:
			t.Fatal("batch never started")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	cancel()
	receive(t, done)
	stats := e.Stats()
	if stats.DroppedCanceled != 1 {
		t.Fatalf("unexpected stats %+v", stats)
	}
	checkConservation(t, stats)
}

func TestDropIntervalAllowsFreshFramePastFullPriorityQueue(t *testing.T) {
	var seen uint64
	e := newTestEngine(t, Config{QueueSize: 1, BatchSize: 1, Workers: 1}, func(_ context.Context, frames []*pb.Frame) (int, error) {
		seen = frames[0].Id
		return 0, nil
	})
	if err := e.SetSettings(Settings{BatchSize: 1, MaxDropIntervalMS: 100}); err != nil {
		t.Fatal(err)
	}
	for i, score := range []float64{10, 4, 4, 20} {
		e.SubmitMotion(&pb.Frame{Id: uint64(i + 1)}, score, time.Duration(i)*50*time.Millisecond)
	}
	e.Close()
	e.Run(context.Background())
	stats := e.Stats()
	checkConservation(t, stats)
	if seen != 3 || stats.Forced != 1 || stats.DroppedOverload != 3 {
		t.Fatalf("processed %d, stats %+v", seen, stats)
	}
}
