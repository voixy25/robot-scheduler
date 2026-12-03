// robot-eval compares actual scheduler replay against FIFO using a detector sidecar.
package main

import (
	"context"
	"encoding/csv"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
	"github.com/voixy25/robot-scheduler/internal/engine"
	"github.com/voixy25/robot-scheduler/internal/metrics"
	"github.com/voixy25/robot-scheduler/internal/source"
	"github.com/voixy25/robot-scheduler/internal/transport"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type options struct {
	input, addr, output, metrics     string
	queue, delay                     int
	threshold, gyroLow, gyroHigh     float64
	inferenceLimit                   time.Duration
	thresholdIncrement, thresholdMax float64
}

func main() {
	var o options
	flag.StringVar(&o.input, "input", "", "recorded .rsf file")
	flag.StringVar(&o.addr, "detector", "localhost:50051", "YOLOv8n gRPC sidecar address")
	flag.StringVar(&o.output, "output", "evaluation", "output path prefix")
	flag.StringVar(&o.metrics, "metrics", "", "Prometheus listen address for GET /metrics, such as 0.0.0.0:9100 (empty disables)")
	flag.IntVar(&o.queue, "queue", 32, "pending frame capacity for each policy")
	flag.IntVar(&o.delay, "artificial-delay-ms", 150, "delay per inference batch")
	flag.Float64Var(&o.threshold, "motion-threshold", 0, "adaptive motion threshold")
	flag.Float64Var(&o.gyroLow, "gyro-low-threshold", 0.5, "low angular velocity threshold (rad/s)")
	flag.Float64Var(&o.gyroHigh, "gyro-high-threshold", 2.0, "high angular velocity threshold (rad/s)")
	flag.DurationVar(&o.inferenceLimit, "inference-limit", 0, "raise motion threshold when detector inference exceeds this duration (0 disables)")
	flag.Float64Var(&o.thresholdIncrement, "motion-threshold-step", 1, "motion threshold increase per slow inference")
	flag.Float64Var(&o.thresholdMax, "motion-threshold-max", 255, "maximum automatic motion threshold")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, o); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func invalidFloat(v float64) bool {
	return math.IsNaN(v) || math.IsInf(v, 0) || v < 0
}

func newMetricsMux(handler http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", handler)
	return mux
}

func startMetricsServer(addr string, handler http.Handler) (string, func(), error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return "", nil, err
	}
	srv := &http.Server{
		Handler:           newMetricsMux(handler),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintf(os.Stderr, "metrics server: %v\n", err)
		}
	}()
	return ln.Addr().String(), func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}, nil
}

func run(ctx context.Context, o options) error {
	if o.input == "" || o.output == "" || o.queue < 1 || o.queue > 65536 || o.delay < 0 {
		return errors.New("input, output, queue in [1,65536], and nonnegative delay required")
	}
	if o.inferenceLimit < 0 || invalidFloat(o.threshold) || invalidFloat(o.gyroLow) || invalidFloat(o.gyroHigh) || invalidFloat(o.thresholdIncrement) || invalidFloat(o.thresholdMax) {
		return errors.New("thresholds, inference-limit, motion-threshold-step, and motion-threshold-max must be finite and nonnegative")
	}
	if o.gyroHigh > 0 && o.gyroLow >= o.gyroHigh {
		return errors.New("gyro-low-threshold must be less than gyro-high-threshold")
	}
	var observer *metrics.Metrics
	if o.metrics != "" {
		observer = metrics.New()
		bound, stopMetrics, err := startMetricsServer(o.metrics, observer.Handler())
		if err != nil {
			return err
		}
		defer stopMetrics()
		fmt.Fprintf(os.Stderr, "Metrics listening on %s\n", bound)
	}
	client, err := transport.New(o.addr, 30*time.Second, 1)
	if err != nil {
		return err
	}
	defer client.Close()
	fmt.Fprintln(os.Stderr, "Generating per-frame baseline; ensure the sidecar runs YOLOv8n.")
	truth, err := baseline(ctx, o.input, client)
	if err != nil {
		return err
	}
	if len(truth) == 0 {
		return errors.New("recording contains no frames")
	}
	fmt.Fprintln(os.Stderr, "Replaying FIFO.")
	fifo, err := replay(ctx, o, client, false, nil)
	if err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "Replaying adaptive scheduler.")
	adaptive, err := replay(ctx, o, client, true, observer)
	if err != nil {
		return err
	}
	timeline := scoreTimeline(truth, fifo, adaptive)
	if dir := filepath.Dir(o.output); dir != "." && dir != "" {
		if err = os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	if err = writeCSV(o.output+".csv", timeline); err != nil {
		return err
	}
	if err = writeSVG(o.output+".svg", timeline); err != nil {
		return err
	}
	fmt.Printf("Wrote %s.csv and %s.svg (%d frames). Time-weighted IoU: FIFO %.2f%%, adaptive %.2f%%.\n", o.output, o.output, len(truth), 100*timelineMean(timeline, false), 100*timelineMean(timeline, true))
	return nil
}

func baseline(ctx context.Context, path string, client *transport.Client) ([]truthFrame, error) {
	src, err := source.NewReplay(path)
	if err != nil {
		return nil, err
	}
	defer src.Close()
	var result []truthFrame
	var first int64
	for {
		s, err := src.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if len(result) == 0 {
			first = s.MonoNS
		}
		var boxes []*pb.Detection
		_, err = client.InferObserved(ctx, []*pb.Frame{s.Frame}, func(_ *pb.Frame, r *pb.FrameResult) { boxes = r.Detections })
		if err != nil {
			return nil, err
		}
		result = append(result, truthFrame{offset: time.Duration(s.MonoNS - first), boxes: boxes})
	}
	return result, nil
}

type telemetryClient interface {
	InferObservedWithTelemetry(context.Context, []*pb.Frame, func(*pb.Frame, *pb.FrameResult), func(transport.Telemetry)) (int, error)
}

type eventRecorder struct {
	mu     sync.Mutex
	epoch  time.Time
	events []event
}

func (r *eventRecorder) infer(ctx context.Context, c telemetryClient, frames []*pb.Frame, e *engine.Engine, o options) (int, error) {
	var latest *pb.Frame
	var boxes []*pb.Detection
	start := time.Now()
	observed := false
	count, err := c.InferObservedWithTelemetry(ctx, frames, func(f *pb.Frame, result *pb.FrameResult) {
		if latest == nil || f.Id > latest.Id {
			latest = f
			boxes = result.Detections
		}
	}, func(t transport.Telemetry) {
		observed = true
		if e != nil && o.inferenceLimit > 0 && t.InferenceDuration > o.inferenceLimit {
			e.RaiseMotionThreshold(o.thresholdIncrement, o.thresholdMax)
		}
	})
	if !observed && e != nil && o.inferenceLimit > 0 && (errors.Is(err, context.DeadlineExceeded) || status.Code(err) == codes.DeadlineExceeded) && time.Since(start) > o.inferenceLimit {
		e.RaiseMotionThreshold(o.thresholdIncrement, o.thresholdMax)
	}
	if err == nil && latest != nil {
		r.mu.Lock()
		r.events = append(r.events, event{offset: time.Since(r.epoch), boxes: boxes, frameID: latest.Id})
		r.mu.Unlock()
	}
	return count, err
}

func replay(ctx context.Context, o options, c *transport.Client, adaptive bool, observer *metrics.Metrics) ([]event, error) {
	src, err := source.NewReplay(o.input)
	if err != nil {
		return nil, err
	}
	defer src.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	recorder := &eventRecorder{}
	var wg sync.WaitGroup
	var failed error
	var failureMu sync.Mutex
	fail := func(err error) {
		failureMu.Lock()
		if failed == nil {
			failed = err
		}
		failureMu.Unlock()
		cancel()
	}
	var submit func(*source.Sample)
	var closeQueue func()
	if adaptive {
		var e *engine.Engine
		e, err = engine.New(engine.Config{
			QueueSize:         o.queue,
			BatchSize:         4,
			Workers:           1,
			BatchWait:         12 * time.Millisecond,
			GyroLowThreshold:  o.gyroLow,
			GyroHighThreshold: o.gyroHigh,
			Observer:          observer,
		}, func(ctx context.Context, frames []*pb.Frame) (int, error) {
			n, err := recorder.infer(ctx, c, frames, e, o)
			if err != nil {
				fail(err)
			}
			return n, err
		})
		if err != nil {
			return nil, err
		}
		if err = e.SetSettings(engine.Settings{ArtificialDelayMS: o.delay, MotionThreshold: o.threshold, MaxDropIntervalMS: 1000, BatchSize: 4}); err != nil {
			return nil, err
		}
		if observer != nil {
			observer.SetSource(e.Stats)
			observer.SetSettingsSource(e.Settings)
		}
		wg.Add(1)
		go func() { defer wg.Done(); e.Run(ctx) }()
		var first int64
		initialized := false
		submit = func(s *source.Sample) {
			if !initialized {
				first = s.MonoNS
				initialized = true
			}
			e.SubmitMotionWithIMU(s.Frame, s.Motion, time.Duration(s.MonoNS-first), recordedHasIMU(s))
		}
		closeQueue = e.Close
	} else {
		q := make(chan *pb.Frame, o.queue)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for f := range q {
				timer := time.NewTimer(time.Duration(o.delay) * time.Millisecond)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
				if _, err := recorder.infer(ctx, c, []*pb.Frame{f}, nil, o); err != nil {
					fail(err)
					return
				}
			}
		}()
		submit = func(s *source.Sample) {
			select {
			case q <- s.Frame:
			default:
			}
		}
		closeQueue = func() { close(q) }
	}
	started := false
	for {
		s, readErr := src.Next(ctx)
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			failureMu.Lock()
			prior := failed
			failureMu.Unlock()
			if prior == nil {
				fail(readErr)
			}
			break
		}
		if !started {
			recorder.epoch = time.Now()
			started = true
		}
		submit(s)
	}
	closeQueue()
	wg.Wait()
	failureMu.Lock()
	err = failed
	failureMu.Unlock()
	if err != nil {
		return nil, err
	}
	return recorder.events, nil
}

func writeCSV(path string, timeline []scoreFrame) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	w := csv.NewWriter(f)
	if err = w.Write([]string{"time_seconds", "fifo_iou", "adaptive_iou"}); err != nil {
		return err
	}
	for _, point := range timeline {
		row := []string{strconv.FormatFloat(point.offset.Seconds(), 'f', 9, 64), strconv.FormatFloat(point.fifo, 'f', 6, 64), strconv.FormatFloat(point.adaptive, 'f', 6, 64)}
		if err = w.Write(row); err != nil {
			return err
		}
	}
	w.Flush()
	return w.Error()
}

func recordedHasIMU(s *source.Sample) bool {
	return len(s.IMUWindow) > 0 || s.MotionSource == "imu"
}
