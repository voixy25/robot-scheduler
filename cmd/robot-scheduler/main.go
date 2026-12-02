// Command robot-scheduler runs the synthetic camera, scheduler and gRPC client.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"sync"
	"syscall"
	"time"

	pb "example.com/robot-scheduler/gen/perception/v1"
	"example.com/robot-scheduler/internal/engine"
	"example.com/robot-scheduler/internal/sim"
	"example.com/robot-scheduler/internal/transport"
)

// A sample in the CLI report includes every pixel coordinate, including zero.
type box struct {
	Label string  `json:"label"`
	Score float32 `json:"score"`
	XMin  uint32  `json:"x_min"`
	YMin  uint32  `json:"y_min"`
	XMax  uint32  `json:"x_max"`
	YMax  uint32  `json:"y_max"`
}

type frameExample struct {
	FrameID    uint64 `json:"frame_id"`
	Detections []box  `json:"detections"`
}

func sample(result *pb.FrameResult) *frameExample {
	if len(result.GetDetections()) == 0 {
		return nil
	}
	d := result.Detections[0]
	return &frameExample{FrameID: result.FrameId, Detections: []box{{
		Label: d.Label, Score: d.Score, XMin: d.XMin, YMin: d.YMin, XMax: d.XMax, YMax: d.YMax,
	}}}
}

type report struct {
	engine.Stats
	Retries      uint64        `json:"retries"`
	Elapsed      float64       `json:"elapsed_seconds"`
	CompletedFPS float64       `json:"completed_fps"`
	HeapBytes    uint64        `json:"go_heap_bytes_at_end"`
	Example      *frameExample `json:"example,omitempty"`
	LastError    string        `json:"last_error,omitempty"`
}

type options struct {
	target       string
	frames, rate int
	timeout      time.Duration
	attempts     int
	engine       engine.Config
}

func parse(args []string, stderr io.Writer) (options, error) {
	var o options
	f := flag.NewFlagSet("robot-scheduler", flag.ContinueOnError)
	f.SetOutput(stderr)
	f.StringVar(&o.target, "addr", "127.0.0.1:50051", "Python Detector gRPC address")
	f.IntVar(&o.frames, "frames", 60, "number of camera frames")
	f.IntVar(&o.rate, "rate", 30, "offered frames per second (1..10000)")
	f.IntVar(&o.engine.QueueSize, "queue", 32, "maximum pending frames")
	f.IntVar(&o.engine.BatchSize, "batch", 8, "maximum frames per RPC (1..32)")
	f.IntVar(&o.engine.Workers, "workers", 2, "concurrent inference workers")
	f.DurationVar(&o.engine.BatchWait, "batch-wait", 12*time.Millisecond, "maximum coalescing delay with a worker available")
	f.DurationVar(&o.timeout, "timeout", 250*time.Millisecond, "deadline per RPC attempt")
	f.IntVar(&o.attempts, "attempts", 3, "maximum attempts per batch")
	if err := f.Parse(args); err != nil {
		return o, err
	}
	if f.NArg() != 0 || o.frames < 1 || o.rate < 1 || o.rate > sim.MaxRate {
		return o, fmt.Errorf("expected flags only, positive frame count and rate in 1..%d", sim.MaxRate)
	}
	return o, nil
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	o, err := parse(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	client, err := transport.New(o.target, o.timeout, o.attempts)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	defer client.Close()
	var lastError string
	var mu sync.Mutex
	infer := func(ctx context.Context, frames []*pb.Frame) (int, error) {
		n, err := client.Infer(ctx, frames)
		if err != nil {
			mu.Lock()
			lastError = err.Error()
			mu.Unlock()
		}
		return n, err
	}
	e, err := engine.New(o.engine, infer)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	start := time.Now()
	done := make(chan struct{})
	go func() { defer close(done); e.Run(ctx) }()
	streamErr := sim.Stream(ctx, o.frames, o.rate, e.Submit)
	e.Close()
	<-done
	elapsed := time.Since(start).Seconds()
	stats := e.Stats()
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	out := report{Stats: stats, Retries: client.Retries(), Elapsed: elapsed,
		CompletedFPS: float64(stats.Completed) / elapsed, HeapBytes: mem.HeapAlloc,
		Example: sample(client.Example()), LastError: lastError}
	if err := json.NewEncoder(stdout).Encode(out); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if ctx.Err() != nil {
		return 130
	}
	if streamErr != nil || stats.Failed > 0 {
		return 1
	}
	return 0
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}
