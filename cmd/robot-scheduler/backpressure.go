package main

import (
	"context"
	"errors"
	"time"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
	"github.com/voixy25/robot-scheduler/internal/engine"
	"github.com/voixy25/robot-scheduler/internal/transport"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type telemetryClient interface {
	InferObservedWithTelemetry(context.Context, []*pb.Frame, func(*pb.Frame, *pb.FrameResult), func(transport.Telemetry)) (int, error)
}

// inferWithFeedback falls back to elapsed wall time when a deadline prevents
// detector trailers from arriving. It never credits both observations.
// report, if not nil, receives every telemetry sample for display and metrics.
func inferWithFeedback(ctx context.Context, client telemetryClient, frames []*pb.Frame, observe func(*pb.Frame, *pb.FrameResult),
	report func(transport.Telemetry), e *engine.Engine, o options) (int, error) {
	start := time.Now()
	observed := false
	n, err := client.InferObservedWithTelemetry(ctx, frames, observe, func(t transport.Telemetry) {
		observed = true
		if report != nil {
			report(t)
		}
		if o.inferenceLimit > 0 && t.InferenceDuration > o.inferenceLimit {
			e.RaiseMotionThreshold(o.thresholdIncrement, o.thresholdMax)
		}
	})
	if !observed && o.inferenceLimit > 0 && (errors.Is(err, context.DeadlineExceeded) || status.Code(err) == codes.DeadlineExceeded) && time.Since(start) > o.inferenceLimit {
		e.RaiseMotionThreshold(o.thresholdIncrement, o.thresholdMax)
	}
	return n, err
}
