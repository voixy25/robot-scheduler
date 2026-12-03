// Package transport sends batches to a perception detector over gRPC.
package transport

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sync/atomic"
	"time"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const (
	initialBackoff = 20 * time.Millisecond
	maxBackoff     = 200 * time.Millisecond
)

// Client reuses a gRPC channel across batches and supports concurrent inference.
type Client struct {
	conn     *grpc.ClientConn
	detector pb.DetectorClient
	timeout  time.Duration
	attempts int
	retries  atomic.Uint64
	example  atomic.Pointer[pb.FrameResult]
}

// New creates a plaintext client with a timeout per attempt and a total attempt limit.
func New(addr string, timeout time.Duration, attempts int) (*Client, error) {
	if addr == "" || timeout <= 0 || attempts <= 0 {
		return nil, errors.New("detector address, positive attempt timeout, and positive attempt limit required")
	}
	conn, err := grpc.NewClient(addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDisableRetry(),
		grpc.WithConnectParams(grpc.ConnectParams{
			Backoff: backoff.Config{
				BaseDelay:  initialBackoff,
				Multiplier: 1.6,
				Jitter:     0.2,
				MaxDelay:   maxBackoff,
			},
			MinConnectTimeout: timeout,
		}),
	)
	if err != nil {
		return nil, fmt.Errorf("create detector channel: %w", err)
	}
	return &Client{
		conn:     conn,
		detector: pb.NewDetectorClient(conn),
		timeout:  timeout,
		attempts: attempts,
	}, nil
}

// Close releases the gRPC channel and cancels outstanding RPCs.
func (c *Client) Close() error {
	return c.conn.Close()
}

// Retries returns the number of additional attempts started across all batches.
func (c *Client) Retries() uint64 {
	return c.retries.Load()
}

// Example returns a copy of the first detection saved from a validated reply.
// It returns nil until the client receives a nonempty result.
func (c *Client) Example() *pb.FrameResult {
	return proto.CloneOf(c.example.Load())
}

// Infer returns the total detection count from a complete, validated batch.
func (c *Client) Infer(ctx context.Context, frames []*pb.Frame) (int, error) {
	return c.InferObserved(ctx, frames, nil)
}

// InferObserved pairs each validated result with its original, immutable frame.
// A failed or partial reply never reaches the observer.
func (c *Client) InferObserved(ctx context.Context, frames []*pb.Frame, observe func(*pb.Frame, *pb.FrameResult)) (int, error) {
	return c.InferObservedWithTelemetry(ctx, frames, observe, nil)
}

// InferObservedWithTelemetry also reports valid detector trailers from successful RPCs.
// Callbacks may run concurrently and must be safe for concurrent use.
func (c *Client) InferObservedWithTelemetry(ctx context.Context, frames []*pb.Frame, observe func(*pb.Frame, *pb.FrameResult), telemetry func(Telemetry)) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	pending := make(map[uint64]*pb.Frame, len(frames))
	for _, frame := range frames {
		if frame == nil {
			return 0, errors.New("infer batch contains a nil frame")
		}
		if _, exists := pending[frame.Id]; exists {
			return 0, fmt.Errorf("infer batch contains duplicate frame ID %d", frame.Id)
		}
		pending[frame.Id] = frame
	}

	req := &pb.BatchRequest{Frames: frames}
	delay := initialBackoff
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if attempt > 1 {
			c.retries.Add(1)
		}
		attemptCtx, cancel := context.WithTimeout(ctx, c.timeout)
		var trailers metadata.MD
		reply, err := c.detector.Infer(attemptCtx, req, grpc.WaitForReady(true), grpc.Trailer(&trailers))
		cancel()
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if err == nil {
			count, err := countDetections(reply, pending)
			if err != nil {
				return 0, err
			}
			if telemetry != nil {
				if sample, ok := parseTelemetry(trailers); ok {
					telemetry(sample)
				}
			}
			if count > 0 {
				c.saveExample(reply)
			}
			if observe != nil {
				for _, result := range reply.Results {
					observe(pending[result.FrameId], result)
				}
			}
			return count, nil
		}
		if attempt == c.attempts || !retryable(err) {
			return 0, fmt.Errorf("detector inference failed after %d attempt(s): %w", attempt, err)
		}
		if err := waitBackoff(ctx, delay); err != nil {
			return 0, err
		}
		delay = min(2*delay, maxBackoff)
	}
}

func (c *Client) saveExample(reply *pb.BatchReply) {
	if c.example.Load() != nil {
		return
	}
	for _, result := range reply.Results {
		if len(result.Detections) == 0 {
			continue
		}
		d := result.Detections[0]
		c.example.CompareAndSwap(nil, &pb.FrameResult{
			FrameId: result.FrameId,
			Detections: []*pb.Detection{{
				Label: d.Label,
				Score: d.Score,
				XMin:  d.XMin,
				YMin:  d.YMin,
				XMax:  d.XMax,
				YMax:  d.YMax,
			}},
		})
		return
	}
}

func retryable(err error) bool {
	switch status.Code(err) {
	case codes.Unavailable, codes.ResourceExhausted, codes.DeadlineExceeded:
		return true
	default:
		return false
	}
}

func waitBackoff(ctx context.Context, delay time.Duration) error {
	half := delay / 2
	timer := time.NewTimer(half + time.Duration(rand.Int63n(int64(half))))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func countDetections(reply *pb.BatchReply, pending map[uint64]*pb.Frame) (int, error) {
	if reply == nil {
		return 0, errors.New("invalid detector reply: missing batch")
	}
	count := 0
	seen := make(map[uint64]bool, len(pending))
	for _, result := range reply.Results {
		if result == nil {
			return 0, errors.New("invalid detector reply: missing frame result")
		}
		frame, exists := pending[result.FrameId]
		if !exists || seen[result.FrameId] {
			return 0, fmt.Errorf("invalid detector reply: unexpected or duplicate frame ID %d", result.FrameId)
		}
		seen[result.FrameId] = true
		for _, detection := range result.Detections {
			if !validDetectionForFrame(detection, frame) {
				return 0, fmt.Errorf("invalid detector reply: invalid detection for frame %d", result.FrameId)
			}
		}
		count += len(result.Detections)
	}
	if missing := len(pending) - len(seen); missing > 0 {
		return 0, fmt.Errorf("invalid detector reply: missing results for %d frame(s)", missing)
	}
	return count, nil
}

func validDetectionForFrame(detection *pb.Detection, frame *pb.Frame) bool {
	return detection != nil && detection.Label != "" &&
		detection.Score >= 0 && detection.Score <= 1 &&
		detection.XMin < detection.XMax && detection.XMax <= frame.Width &&
		detection.YMin < detection.YMax && detection.YMax <= frame.Height
}
