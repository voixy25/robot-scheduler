package runstate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
	"github.com/voixy25/robot-scheduler/internal/engine"
	"github.com/voixy25/robot-scheduler/internal/transport"
)

func newRecorder(t *testing.T, capacity int) *Recorder {
	t.Helper()
	r, err := New(Info{Mode: "synthetic"}, capacity)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func result(labels ...string) *pb.FrameResult {
	out := &pb.FrameResult{}
	for _, l := range labels {
		out.Detections = append(out.Detections, &pb.Detection{Label: l})
	}
	return out
}

func TestNewRejectsNonPositiveCapacity(t *testing.T) {
	if _, err := New(Info{}, 0); err == nil {
		t.Fatal("want error for zero capacity")
	}
}

func TestTelemetryKeepsLatestAndCopiesSensors(t *testing.T) {
	r := newRecorder(t, 4)
	temp, load := 61.5, 0.25
	r.ObserveTelemetry(transport.Telemetry{InferenceDuration: 40 * time.Millisecond})
	r.ObserveTelemetry(transport.Telemetry{InferenceDuration: 20 * time.Millisecond, CPUTemperatureC: &temp, GPULoad: &load})
	temp = 99 // the recorder must hold its own copy

	got := r.Snapshot().Telemetry
	if got.Samples != 2 || got.InferenceMS != 20 {
		t.Fatalf("telemetry = %+v, want 2 samples at 20 ms", got)
	}
	if got.CPUTemperatureC == nil || *got.CPUTemperatureC != 61.5 || got.GPULoad == nil || *got.GPULoad != 0.25 {
		t.Fatalf("sensors = %+v", got)
	}
	if got.GPUTemperatureC != nil || got.CPULoad != nil {
		t.Fatal("unavailable sensors must stay nil")
	}
}

func TestObserveFrameMotionSource(t *testing.T) {
	for _, tc := range []struct {
		name, source string
		window       bool
		imu          *pb.Imu
		want         string
		wantIMU      bool
	}{
		{"synthetic imu", "imu", true, &pb.Imu{GyroZ: 1.5, AccelZ: 9.8}, "imu", true},
		{"camera only", "visual", false, nil, "visual", false},
		{"camera with imu", "visual", true, &pb.Imu{GyroZ: 0.2}, "imu+visual", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRecorder(t, 1)
			r.ObserveFrame(tc.source, 3, tc.imu, tc.window)
			m := r.Snapshot().Motion
			if m.Source != tc.want || m.HasIMU != tc.wantIMU || m.Frames != 1 || m.MotionScore != 3 {
				t.Fatalf("motion = %+v", m)
			}
			if tc.imu != nil && (m.GyroRadPS[2] != float64(tc.imu.GyroZ) || m.AccelMPS2[2] != float64(tc.imu.AccelZ)) {
				t.Fatalf("imu values = %+v", m)
			}
		})
	}
}

func TestLabelTotalsAreCumulativeAndBounded(t *testing.T) {
	r := newRecorder(t, 1)
	// More than the 10 labels per frame the playback header shows.
	many := make([]string, 25)
	for i := range many {
		many[i] = "person"
	}
	r.ObserveResult(result(many...))
	r.ObserveResult(result("car", "", "person"))
	r.ObserveResult(nil)

	// Ties sort by label: "(unlabeled)" < "car".
	want := []LabelCount{{"person", 26}, {UnlabeledLabel, 1}, {"car", 1}}
	if got := r.Snapshot().Labels; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("labels = %v, want %v", got, want)
	}

	for i := 0; i < maxLabels+10; i++ {
		r.ObserveResult(result(fmt.Sprintf("label-%d", i)))
	}
	if got := len(r.Snapshot().Labels); got != maxLabels+1 {
		t.Fatalf("distinct labels = %d, want %d plus %q", got, maxLabels, OtherLabel)
	}
}

func TestLongLabelTruncatedOnRuneBoundary(t *testing.T) {
	r := newRecorder(t, 1)
	r.ObserveResult(result(strings.Repeat("é", 100)))
	label := r.Snapshot().Labels[0].Label
	if len(label) > maxLabelBytes || !strings.HasPrefix(label, "é") || strings.ContainsRune(label, '�') {
		t.Fatalf("label = %q (%d bytes)", label, len(label))
	}
}

func TestCountersAndThreshold(t *testing.T) {
	r := newRecorder(t, 1)
	r.SetRetries(func() uint64 { return 7 })
	r.SetConfiguredThreshold(24)
	r.SetLastError(nil)
	r.SetLastError(errors.New("rpc error: deadline exceeded"))
	s := r.Snapshot()
	if s.Retries != 7 || s.ConfiguredThreshold != 24 || s.LastError != "rpc error: deadline exceeded" {
		t.Fatalf("snapshot = %+v", s)
	}
}

func TestTickBuildsIntervalSamples(t *testing.T) {
	r := newRecorder(t, 3)
	r.Dispatched(4)
	r.Dispatched(2)
	r.Dispatched(0) // ignored
	r.ObserveTelemetry(transport.Telemetry{InferenceDuration: 10 * time.Millisecond})
	r.ObserveTelemetry(transport.Telemetry{InferenceDuration: 30 * time.Millisecond})
	now := time.UnixMilli(1_000)
	first := r.Tick(now, engine.Stats{Pending: 5, InFlight: 2, LatencyP50MS: 8, LatencyP95MS: 12}, 1024)
	if first.BatchSize != 3 || first.InferenceMS == nil || *first.InferenceMS != 20 || first.QueueDepth != 5 || first.InFlight != 2 {
		t.Fatalf("first sample = %+v", first)
	}
	second := r.Tick(now.Add(time.Second), engine.Stats{}, 2048)
	if second.BatchSize != 0 || second.InferenceMS != nil {
		t.Fatalf("empty interval sample = %+v, want zero batch and null inference", second)
	}
	if got := r.Snapshot().HeapBytes; got != 2048 {
		t.Fatalf("heap = %d", got)
	}
}

func TestSeriesRingKeepsNewestInOrder(t *testing.T) {
	r := newRecorder(t, 3)
	if _, ok := r.Latest(); ok {
		t.Fatal("empty recorder has no latest sample")
	}
	for i := int64(1); i <= 5; i++ {
		r.Tick(time.UnixMilli(i), engine.Stats{Pending: uint64(i)}, 0)
	}
	series := r.Series()
	if len(series) != 3 || series[0].UnixMS != 3 || series[2].UnixMS != 5 {
		t.Fatalf("series = %+v, want samples 3..5", series)
	}
	if latest, ok := r.Latest(); !ok || latest.UnixMS != 5 {
		t.Fatalf("latest = %+v", latest)
	}
}

func TestRunTakesFinalSampleOnCancel(t *testing.T) {
	r := newRecorder(t, 10)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Run(ctx, func() engine.Stats { return engine.Stats{Pending: 1} }, time.Hour)
	}()
	cancel()
	<-done
	if got := r.Series(); len(got) != 1 || got[0].QueueDepth != 1 {
		t.Fatalf("series = %+v, want one final sample", got)
	}
	if r.Snapshot().HeapBytes == 0 {
		t.Fatal("final sample must record heap size")
	}
}

func TestConcurrentUse(t *testing.T) {
	r := newRecorder(t, 8)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				r.Dispatched(1)
				r.ObserveResult(result("person"))
				r.ObserveTelemetry(transport.Telemetry{InferenceDuration: time.Millisecond})
				r.ObserveFrame("imu", 1, &pb.Imu{GyroZ: 1}, true)
				r.SetConfiguredThreshold(float64(i))
				if j%20 == 0 {
					r.Tick(time.Now(), engine.Stats{}, 1)
				}
				_ = r.Snapshot()
				_ = r.Series()
			}
		}(i)
	}
	wg.Wait()
	if got := r.Snapshot().Labels[0].Count; got != 8*200 {
		t.Fatalf("person = %d, want %d", got, 8*200)
	}
}

func TestNonFiniteIMUIsIgnored(t *testing.T) {
	r := newRecorder(t, 1)
	nan := float32(math.NaN())
	r.ObserveFrame("imu", math.Inf(1), &pb.Imu{GyroZ: nan}, true)
	m := r.Snapshot().Motion
	if m.HasIMU || m.IMUFrames != 0 || m.MotionScore != 0 || m.Frames != 1 {
		t.Fatalf("motion = %+v", m)
	}
	if _, err := json.Marshal(r.Snapshot()); err != nil {
		t.Fatalf("snapshot must stay encodable: %v", err)
	}
}
