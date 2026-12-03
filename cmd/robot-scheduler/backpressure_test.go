package main

import (
	"context"
	"testing"
	"time"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
	"github.com/voixy25/robot-scheduler/internal/engine"
	"github.com/voixy25/robot-scheduler/internal/transport"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type feedbackClient struct {
	telemetry *transport.Telemetry
	err       error
}

func (f feedbackClient) InferObservedWithTelemetry(_ context.Context, _ []*pb.Frame, _ func(*pb.Frame, *pb.FrameResult), report func(transport.Telemetry)) (int, error) {
	if f.telemetry != nil {
		report(*f.telemetry)
	}
	return 0, f.err
}
func TestInferenceFeedbackDeadlineFallback(t *testing.T) {
	slow := &transport.Telemetry{InferenceDuration: time.Second}
	for _, tc := range []struct {
		name   string
		client feedbackClient
		want   float64
	}{
		{"timeout", feedbackClient{err: status.Error(codes.DeadlineExceeded, "timeout")}, 1},
		{"slow telemetry", feedbackClient{telemetry: slow}, 1},
		{"no duplicate", feedbackClient{telemetry: slow, err: status.Error(codes.DeadlineExceeded, "timeout")}, 1},
		{"other error", feedbackClient{err: status.Error(codes.Unavailable, "unavailable")}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, err := engine.New(engine.Config{QueueSize: 1, BatchSize: 1, Workers: 1}, func(context.Context, []*pb.Frame) (int, error) { return 0, nil })
			if err != nil {
				t.Fatal(err)
			}
			_, _ = inferWithFeedback(context.Background(), tc.client, nil, nil, nil, e, options{inferenceLimit: time.Nanosecond, thresholdIncrement: 1, thresholdMax: 255})
			if got := e.Settings().MotionThreshold; got != tc.want {
				t.Fatalf("threshold = %v, want %v", got, tc.want)
			}
		})
	}
}
