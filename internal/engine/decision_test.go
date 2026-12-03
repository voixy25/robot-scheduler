package engine

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
)

type decisionLog struct {
	mu  sync.Mutex
	got map[uint64][]Decision
}

func (l *decisionLog) decide(id uint64, d Decision) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.got == nil {
		l.got = make(map[uint64][]Decision)
	}
	l.got[id] = append(l.got[id], d)
}

func (l *decisionLog) snapshot() map[uint64][]Decision {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make(map[uint64][]Decision, len(l.got))
	for id, list := range l.got {
		out[id] = append([]Decision(nil), list...)
	}
	return out
}

func TestDecisionsReportOverloadEvictionsAndAcceptedFrames(t *testing.T) {
	var log decisionLog
	e := newTestEngine(t, Config{QueueSize: 4, BatchSize: 2, Workers: 1, Decide: log.decide},
		func(_ context.Context, batch []*pb.Frame) (int, error) { return len(batch), nil })
	for i, gyro := range []float32{0.1, 1.5, 0.9, -2.6, 0.9, 0.9} {
		e.Submit(testFrame(uint64(i+1), gyro))
	}
	e.Close()
	e.Run(context.Background())

	want := map[uint64][]Decision{
		1: {DecisionAccepted, DecisionDroppedOverload},
		2: {DecisionAccepted},
		3: {DecisionAccepted},
		4: {DecisionAccepted},
		5: {DecisionAccepted},
		6: {DecisionDroppedOverload},
	}
	if got := log.snapshot(); !reflect.DeepEqual(got, want) {
		t.Fatalf("decisions = %v, want %v", got, want)
	}
}

func TestDecisionsReportMotionForcedAndCanceledFrames(t *testing.T) {
	var log decisionLog
	e := newTestEngine(t, Config{QueueSize: 8, BatchSize: 1, Workers: 1, Decide: log.decide},
		func(_ context.Context, batch []*pb.Frame) (int, error) { return len(batch), nil })
	if err := e.SetSettings(Settings{BatchSize: 1, MotionThreshold: 10, MaxDropIntervalMS: 1000}); err != nil {
		t.Fatal(err)
	}
	for _, sample := range []struct {
		id       uint64
		priority float64
		elapsed  time.Duration
	}{
		{1, 0, 0},
		{2, 0, 100 * time.Millisecond},
		{3, 50, 200 * time.Millisecond},
		{4, 0, 1300 * time.Millisecond},
	} {
		e.SubmitMotion(&pb.Frame{Id: sample.id}, sample.priority, sample.elapsed)
	}
	e.SubmitMotion(&pb.Frame{Id: 5}, -1, 0)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	e.Run(ctx)

	want := map[uint64][]Decision{
		1: {DecisionForced, DecisionDroppedCanceled},
		2: {DecisionDroppedMotion},
		3: {DecisionAccepted, DecisionDroppedCanceled},
		4: {DecisionForced, DecisionDroppedCanceled},
		5: {DecisionRejected},
	}
	if got := log.snapshot(); !reflect.DeepEqual(got, want) {
		t.Fatalf("decisions = %v, want %v", got, want)
	}
	checkConservation(t, e.Stats())
}

func TestDecisionString(t *testing.T) {
	for d, want := range map[Decision]string{
		DecisionAccepted: "accepted", DecisionForced: "forced", DecisionDroppedMotion: "dropped_motion",
		DecisionDroppedOverload: "dropped_overload", DecisionDroppedCanceled: "dropped_canceled",
		DecisionRejected: "rejected", 0: "unknown", 99: "unknown",
	} {
		if got := d.String(); got != want {
			t.Errorf("Decision(%d).String() = %q, want %q", d, got, want)
		}
	}
}

// Final verdicts must agree with the aggregate counters on every drop path,
// including the high-velocity evictions.
func TestFinalDecisionsMatchStatsCounters(t *testing.T) {
	var log decisionLog
	release := make(chan struct{})
	e := newTestEngine(t, Config{QueueSize: 3, BatchSize: 1, Workers: 1, GyroLowThreshold: 0.5, GyroHighThreshold: 1, Decide: log.decide},
		func(ctx context.Context, batch []*pb.Frame) (int, error) {
			select {
			case <-release:
			case <-ctx.Done():
			}
			return len(batch), nil
		})
	if err := e.SetSettings(Settings{BatchSize: 1, MotionThreshold: 0.3, MaxDropIntervalMS: 1000}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.Run(ctx); close(done) }()
	gyros := []float32{0.1, 0.4, 0.6, 0.2, 0.7, 0.9, 1.5, 0.4, 2.0, 1.8, 0.1, 0.05, 0.6, 0.8, 0.35, 0.2}
	for i, gyro := range gyros {
		e.SubmitMotion(testFrame(uint64(i+1), gyro), float64(gyro), time.Duration(i)*50*time.Millisecond)
	}
	e.SubmitMotion(nil, 0, 0)
	close(release)
	time.Sleep(20 * time.Millisecond)
	cancel()
	<-done

	stats := e.Stats()
	checkConservation(t, stats)
	counts := map[Decision]uint64{}
	for id, list := range log.snapshot() {
		if id == 0 {
			t.Fatal("nil frame reported a verdict")
		}
		counts[list[len(list)-1]]++
	}
	if counts[DecisionDroppedMotion] != stats.DroppedMotion || counts[DecisionDroppedOverload] != stats.DroppedOverload ||
		counts[DecisionDroppedCanceled] != stats.DroppedCanceled || counts[DecisionRejected] != stats.Rejected-1 {
		t.Fatalf("final verdicts %v disagree with stats %+v", counts, stats)
	}
	if kept := counts[DecisionAccepted] + counts[DecisionForced]; kept != stats.Completed+stats.Failed {
		t.Fatalf("accepted verdicts %d, completed+failed %d", kept, stats.Completed+stats.Failed)
	}
	if stats.DroppedOverload == 0 || stats.DroppedMotion == 0 {
		t.Fatalf("scenario must exercise overload and motion drops: %+v", stats)
	}
}
