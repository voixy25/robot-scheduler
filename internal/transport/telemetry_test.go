package transport

import (
	"context"
	"testing"
	"time"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

func TestTelemetryTrailersReachCallback(t *testing.T) {
	addr, _ := startDetector(t, "127.0.0.1:0", testDetector{infer: func(ctx context.Context, req *pb.BatchRequest) (*pb.BatchReply, error) {
		grpc.SetTrailer(ctx, metadata.Pairs("inference-duration-seconds", "0.15", "cpu-load", "0.4", "gpu-load", "NaN"))
		return resultsFor(req), nil
	}})
	c := newTestClient(t, addr, time.Second, 1)
	var got *Telemetry
	_, err := c.InferObservedWithTelemetry(context.Background(), []*pb.Frame{testFrame(1)}, nil, func(sample Telemetry) { got = &sample })
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.InferenceDuration != 150*time.Millisecond || got.CPULoad == nil || *got.CPULoad != 0.4 || got.GPULoad != nil || got.CPUTemperatureC != nil {
		t.Fatalf("unexpected telemetry: %+v", got)
	}
}

func TestTelemetryRejectsInvalidDuration(t *testing.T) {
	for _, value := range []string{"-1", "NaN", "+Inf", "1e100", "invalid"} {
		if _, ok := parseTelemetry(metadata.Pairs("inference-duration-seconds", value)); ok {
			t.Fatalf("accepted %q", value)
		}
	}
}
