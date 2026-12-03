package main

import (
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
	"github.com/voixy25/robot-scheduler/internal/engine"
	"github.com/voixy25/robot-scheduler/internal/metrics"
	"github.com/voixy25/robot-scheduler/internal/source"
	"github.com/voixy25/robot-scheduler/internal/transport"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestRecordedHasIMU(t *testing.T) {
	tests := []struct {
		name   string
		sample source.Sample
		want   bool
	}{
		{"live visual with imu", source.Sample{MotionSource: "visual", IMUWindow: []source.IMUReading{{}}}, true},
		{"legacy imu", source.Sample{MotionSource: "imu"}, true},
		{"visual without imu", source.Sample{MotionSource: "visual"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := recordedHasIMU(&tt.sample); got != tt.want {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

type fakeTelemetryClient struct {
	telemetry transport.Telemetry
	err       error
	delay     time.Duration
}

func (f fakeTelemetryClient) InferObservedWithTelemetry(
	ctx context.Context,
	frames []*pb.Frame,
	observe func(*pb.Frame, *pb.FrameResult),
	telemetry func(transport.Telemetry),
) (int, error) {
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	if f.err != nil {
		return 0, f.err
	}
	for _, frame := range frames {
		if observe != nil {
			observe(frame, &pb.FrameResult{FrameId: frame.Id})
		}
	}
	if telemetry != nil {
		telemetry(f.telemetry)
	}
	return len(frames), nil
}

func TestEventRecorderInferBackpressure(t *testing.T) {
	newEngine := func() *engine.Engine {
		e, err := engine.New(engine.Config{QueueSize: 4, BatchSize: 1, Workers: 1}, func(context.Context, []*pb.Frame) (int, error) {
			return 0, nil
		})
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		if err := e.SetSettings(engine.Settings{MotionThreshold: 2, BatchSize: 1}); err != nil {
			t.Fatalf("SetSettings: %v", err)
		}
		return e
	}

	opts := options{
		inferenceLimit:     10 * time.Millisecond,
		thresholdIncrement: 1.5,
		thresholdMax:       5,
	}
	frames := []*pb.Frame{{Id: 1}}

	t.Run("raises threshold when telemetry exceeds inference limit", func(t *testing.T) {
		e := newEngine()
		rec := &eventRecorder{epoch: time.Now()}
		client := fakeTelemetryClient{telemetry: transport.Telemetry{InferenceDuration: 25 * time.Millisecond}}
		if _, err := rec.infer(context.Background(), client, frames, e, opts); err != nil {
			t.Fatalf("infer: %v", err)
		}
		if got := e.Settings().MotionThreshold; got != 3.5 {
			t.Fatalf("MotionThreshold = %v, want 3.5", got)
		}
		if len(rec.events) != 1 || rec.events[0].frameID != 1 {
			t.Fatalf("unexpected events: %+v", rec.events)
		}
	})

	t.Run("does not raise threshold within inference limit", func(t *testing.T) {
		e := newEngine()
		rec := &eventRecorder{epoch: time.Now()}
		client := fakeTelemetryClient{telemetry: transport.Telemetry{InferenceDuration: 5 * time.Millisecond}}
		if _, err := rec.infer(context.Background(), client, frames, e, opts); err != nil {
			t.Fatalf("infer: %v", err)
		}
		if got := e.Settings().MotionThreshold; got != 2 {
			t.Fatalf("MotionThreshold = %v, want 2", got)
		}
	})

	t.Run("raises threshold on deadline exceeded fallback", func(t *testing.T) {
		e := newEngine()
		rec := &eventRecorder{epoch: time.Now()}
		client := fakeTelemetryClient{
			delay: 20 * time.Millisecond,
			err:   status.Error(codes.DeadlineExceeded, "deadline"),
		}
		if _, err := rec.infer(context.Background(), client, frames, e, opts); err == nil {
			t.Fatal("expected error")
		}
		if got := e.Settings().MotionThreshold; got != 3.5 {
			t.Fatalf("MotionThreshold = %v, want 3.5", got)
		}
	})

	t.Run("raises threshold on context deadline exceeded and clamps to max", func(t *testing.T) {
		e := newEngine()
		rec := &eventRecorder{epoch: time.Now()}
		client := fakeTelemetryClient{
			delay: 20 * time.Millisecond,
			err:   context.DeadlineExceeded,
		}
		clamped := options{
			inferenceLimit:     10 * time.Millisecond,
			thresholdIncrement: 10,
			thresholdMax:       5,
		}
		if _, err := rec.infer(context.Background(), client, frames, e, clamped); err == nil {
			t.Fatal("expected error")
		}
		if got := e.Settings().MotionThreshold; got != 5 {
			t.Fatalf("MotionThreshold = %v, want 5", got)
		}
	})
}

func TestMetricsHandler(t *testing.T) {
	m := metrics.New()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	newMetricsMux(m.Handler()).ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body, err := io.ReadAll(rec.Body)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !strings.Contains(string(body), "robot_scheduler_motion_threshold") {
		t.Fatalf("missing expected metric in response")
	}
}

func TestRunValidation(t *testing.T) {
	base := options{input: "in.rsf", output: "out", queue: 8, delay: 0, thresholdIncrement: 1, thresholdMax: 255}
	cases := []options{
		func() options { o := base; o.output = ""; return o }(),
		func() options { o := base; o.inferenceLimit = -time.Millisecond; return o }(),
		func() options { o := base; o.threshold = -1; return o }(),
		func() options { o := base; o.gyroLow = 2; o.gyroHigh = 1; return o }(),
		func() options { o := base; o.thresholdIncrement = -1; return o }(),
		func() options { o := base; o.thresholdMax = math.NaN(); return o }(),
	}
	for i, tc := range cases {
		if err := run(context.Background(), tc); err == nil {
			t.Fatalf("case %d: expected validation error", i)
		}
	}
}
