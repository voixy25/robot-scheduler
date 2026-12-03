package transport

import (
	"context"
	"errors"
	"math"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type testDetector struct {
	pb.UnimplementedDetectorServer
	infer func(context.Context, *pb.BatchRequest) (*pb.BatchReply, error)
}

func (s testDetector) Infer(ctx context.Context, req *pb.BatchRequest) (*pb.BatchReply, error) {
	return s.infer(ctx, req)
}

func startDetector(t *testing.T, address string, handler testDetector) (string, func()) {
	t.Helper()
	listener, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	pb.RegisterDetectorServer(server, handler)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = server.Serve(listener)
	}()
	stop := func() {
		server.Stop()
		<-done
	}
	t.Cleanup(stop)
	return listener.Addr().String(), stop
}

func newTestClient(t *testing.T, addr string, timeout time.Duration, attempts int) *Client {
	t.Helper()
	client, err := New(addr, timeout, attempts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func testFrame(id uint64) *pb.Frame {
	return &pb.Frame{Id: id, Width: 4, Height: 3}
}

func validDetection() *pb.Detection {
	return &pb.Detection{Label: "foreground", Score: 0.75, XMin: 1, YMin: 1, XMax: 4, YMax: 3}
}

func resultsFor(req *pb.BatchRequest) *pb.BatchReply {
	results := make([]*pb.FrameResult, 0, len(req.Frames))
	for _, frame := range req.Frames {
		results = append(results, &pb.FrameResult{FrameId: frame.Id})
	}
	return &pb.BatchReply{Results: results}
}

func TestInferRetriesTransientStatusesAndCountsReorderedResults(t *testing.T) {
	var calls atomic.Int32
	addr, _ := startDetector(t, "127.0.0.1:0", testDetector{infer: func(
		_ context.Context, req *pb.BatchRequest,
	) (*pb.BatchReply, error) {
		switch calls.Add(1) {
		case 1:
			return nil, status.Error(codes.ResourceExhausted, "at capacity")
		case 2:
			return nil, status.Error(codes.Unavailable, "temporarily unavailable")
		default:
			return &pb.BatchReply{Results: []*pb.FrameResult{
				{FrameId: req.Frames[1].Id, Detections: []*pb.Detection{validDetection(), validDetection()}},
				{FrameId: req.Frames[0].Id},
			}}, nil
		}
	}})
	client := newTestClient(t, addr, time.Second, 3)
	var observed []uint64
	count, err := client.InferObserved(context.Background(), []*pb.Frame{testFrame(1), testFrame(2)}, func(frame *pb.Frame, result *pb.FrameResult) {
		if frame.Id != result.FrameId {
			t.Fatalf("frame %d paired with result %d", frame.Id, result.FrameId)
		}
		observed = append(observed, result.FrameId)
	})
	if len(observed) != 2 || observed[0] != 2 || observed[1] != 1 {
		t.Fatalf("observed %v", observed)
	}
	if err != nil || count != 2 || client.Retries() != 2 || calls.Load() != 3 {
		t.Fatalf("got count %d, error %v, retries %d, RPCs %d", count, err, client.Retries(), calls.Load())
	}
	example := client.Example()
	if example == nil || example.FrameId != 2 || len(example.Detections) != 1 || example.Detections[0].Label != "foreground" {
		t.Fatalf("got incorrect example: %v", example)
	}
	example.Detections[0].Label = "modified"
	if got := client.Example().Detections[0].Label; got != "foreground" {
		t.Fatalf("example label changed to %q", got)
	}
}

func TestInferTimesOutAnAttemptAndRetries(t *testing.T) {
	var calls atomic.Int32
	addr, _ := startDetector(t, "127.0.0.1:0", testDetector{infer: func(
		ctx context.Context, req *pb.BatchRequest,
	) (*pb.BatchReply, error) {
		if calls.Add(1) == 1 {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return resultsFor(req), nil
	}})
	client := newTestClient(t, addr, 150*time.Millisecond, 2)
	_, err := client.Infer(context.Background(), []*pb.Frame{testFrame(1)})
	if err != nil || client.Retries() != 1 || calls.Load() != 2 {
		t.Fatalf("got error %v, retries %d, RPCs %d", err, client.Retries(), calls.Load())
	}
}

func TestInferRecoversOnSameClientAfterServerRestart(t *testing.T) {
	handler := testDetector{infer: func(_ context.Context, req *pb.BatchRequest) (*pb.BatchReply, error) {
		return resultsFor(req), nil
	}}
	addr, stop := startDetector(t, "127.0.0.1:0", handler)
	client := newTestClient(t, addr, 100*time.Millisecond, 8)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	frames := []*pb.Frame{testFrame(1)}
	if _, err := client.Infer(ctx, frames); err != nil {
		t.Fatal(err)
	}
	stop()

	done := make(chan error, 1)
	go func() {
		_, err := client.Infer(ctx, frames)
		done <- err
	}()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for client.Retries() == 0 {
		select {
		case err := <-done:
			t.Fatalf("inference finished before the server restarted: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
		}
	}
	startDetector(t, addr, handler)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestInferStopsOnNontransientStatus(t *testing.T) {
	var calls atomic.Int32
	addr, _ := startDetector(t, "127.0.0.1:0", testDetector{infer: func(
		_ context.Context, _ *pb.BatchRequest,
	) (*pb.BatchReply, error) {
		calls.Add(1)
		return nil, status.Error(codes.InvalidArgument, "bad frame")
	}})
	client := newTestClient(t, addr, time.Second, 3)
	_, err := client.Infer(context.Background(), []*pb.Frame{testFrame(1)})
	if status.Code(err) != codes.InvalidArgument || calls.Load() != 1 || client.Retries() != 0 {
		t.Fatalf("got error %v, RPCs %d, retries %d", err, calls.Load(), client.Retries())
	}
}

func TestInferStopsWhenAttemptsAreExhausted(t *testing.T) {
	var calls atomic.Int32
	addr, _ := startDetector(t, "127.0.0.1:0", testDetector{infer: func(
		_ context.Context, _ *pb.BatchRequest,
	) (*pb.BatchReply, error) {
		calls.Add(1)
		return nil, status.Error(codes.ResourceExhausted, "at capacity")
	}})
	client := newTestClient(t, addr, time.Second, 2)
	_, err := client.Infer(context.Background(), []*pb.Frame{testFrame(1)})
	if status.Code(err) != codes.ResourceExhausted || calls.Load() != 2 || client.Retries() != 1 {
		t.Fatalf("got error %v, RPCs %d, retries %d", err, calls.Load(), client.Retries())
	}
}

func TestInferCancellationStopsAnActiveAttempt(t *testing.T) {
	started := make(chan struct{}, 1)
	addr, _ := startDetector(t, "127.0.0.1:0", testDetector{infer: func(
		ctx context.Context, _ *pb.BatchRequest,
	) (*pb.BatchReply, error) {
		started <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}})
	client := newTestClient(t, addr, time.Second, 3)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := client.Infer(ctx, []*pb.Frame{testFrame(1)})
		done <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) || client.Retries() != 0 {
		t.Fatalf("got error %v, retries %d", err, client.Retries())
	}
}

func TestInferRejectsInvalidRepliesWithoutRetry(t *testing.T) {
	tests := map[string][]*pb.FrameResult{
		"missing result":  {{FrameId: 1, Detections: []*pb.Detection{validDetection()}}},
		"duplicate ID":    {{FrameId: 1}, {FrameId: 1}},
		"unexpected ID":   {{FrameId: 1}, {FrameId: 3}},
		"out of bounds":   {{FrameId: 1, Detections: []*pb.Detection{{Label: "foreground", Score: 1, XMax: 5, YMax: 3}}}, {FrameId: 2}},
		"zero-width box":  {{FrameId: 1, Detections: []*pb.Detection{{Label: "foreground", Score: 1, XMin: 2, XMax: 2, YMax: 3}}}, {FrameId: 2}},
		"nonfinite score": {{FrameId: 1, Detections: []*pb.Detection{{Label: "foreground", Score: float32(math.NaN()), XMax: 4, YMax: 3}}}, {FrameId: 2}},
		"out of range":    {{FrameId: 1, Detections: []*pb.Detection{{Label: "foreground", Score: 1.1, XMax: 4, YMax: 3}}}, {FrameId: 2}},
	}
	for name, results := range tests {
		t.Run(name, func(t *testing.T) {
			addr, _ := startDetector(t, "127.0.0.1:0", testDetector{infer: func(
				_ context.Context, _ *pb.BatchRequest,
			) (*pb.BatchReply, error) {
				return &pb.BatchReply{Results: results}, nil
			}})
			client := newTestClient(t, addr, time.Second, 3)
			count, err := client.InferObserved(context.Background(), []*pb.Frame{testFrame(1), testFrame(2)}, func(*pb.Frame, *pb.FrameResult) {
				t.Fatal("observed invalid or partial result")
			})
			if err == nil || !strings.Contains(err.Error(), "invalid detector reply") || count != 0 || client.Retries() != 0 {
				t.Fatalf("got count %d, error %v, retries %d", count, err, client.Retries())
			}
			if example := client.Example(); example != nil {
				t.Fatalf("recorded an example from an invalid reply: %v", example)
			}
		})
	}
}
