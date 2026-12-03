// Command robot-scheduler runs a camera source, perception scheduler and gRPC client.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/signal"
	"runtime"
	"sync"
	"syscall"
	"time"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
	"github.com/voixy25/robot-scheduler/internal/dashboard"
	"github.com/voixy25/robot-scheduler/internal/engine"
	"github.com/voixy25/robot-scheduler/internal/metrics"
	"github.com/voixy25/robot-scheduler/internal/sim"
	"github.com/voixy25/robot-scheduler/internal/transport"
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

func completedFPS(completed uint64, elapsed float64) float64 {
	if elapsed > 0 {
		return float64(completed) / elapsed
	}
	return 0
}

type options struct {
	target, mode, camera, imu, replay, record, web string
	uploads, metrics, evaluation, sessions         string
	keepDashboard, webLAN, webTLS, serve           bool
	settings                                       engine.Settings
	frames, rate                                   int
	timeout                                        time.Duration
	inferenceLimit                                 time.Duration
	thresholdIncrement, thresholdMax               float64
	attempts                                       int
	engine                                         engine.Config
}

func parse(args []string, stderr io.Writer) (options, error) {
	var o options
	f := flag.NewFlagSet("robot-scheduler", flag.ContinueOnError)
	f.SetOutput(stderr)
	f.StringVar(&o.target, "addr", "127.0.0.1:50051", "Python Detector gRPC address")
	f.StringVar(&o.mode, "source", "synthetic", "input: synthetic, live or replay")
	f.StringVar(&o.camera, "camera", "", "live HTTP MJPEG URL or webcam:DEVICE")
	f.StringVar(&o.imu, "imu", "", "live IMU: udp://listen-address or ws(s)://server/path")
	f.StringVar(&o.replay, "replay", "", "recorded session folder or file")
	f.StringVar(&o.record, "record", "", "record input samples to a new session")
	f.StringVar(&o.web, "web", "127.0.0.1:0", "dashboard loopback address (explicit address stays open until Ctrl-C, empty disables)")
	f.BoolVar(&o.webLAN, "web-lan", false, "allow non-loopback --web addresses such as 0.0.0.0:8080 so phones on the LAN can record and upload")
	f.BoolVar(&o.serve, "serve", false, "keep one dashboard running and start runs on uploaded recordings from it (ignores --source)")
	f.BoolVar(&o.webTLS, "web-tls", false, "serve the dashboard over HTTPS with a self-signed certificate (needed for live phone camera preview)")
	f.StringVar(&o.uploads, "uploads", "uploads", "folder for phone recordings uploaded via /record (empty disables)")
	f.StringVar(&o.evaluation, "evaluation", "evaluation", "folder with robot-eval results.csv and results.svg shown in the dashboard (empty disables)")
	f.StringVar(&o.sessions, "sessions", "", "extra folder of --record sessions to list and replay in the dashboard (the uploads folder is always scanned)")
	f.StringVar(&o.metrics, "metrics", "", "Prometheus listen address for GET /metrics, such as 127.0.0.1:9100 (empty disables)")
	exitOnFinish := f.Bool("web-exit-on-finish", false, "close the dashboard when the run finishes")
	f.IntVar(&o.frames, "frames", 0, "frame limit (default: synthetic 60, live unlimited, replay to end)")
	f.IntVar(&o.rate, "rate", 30, "offered frames per second (1..10000)")
	f.IntVar(&o.engine.QueueSize, "queue", 32, "maximum pending frames")
	f.IntVar(&o.settings.ArtificialDelayMS, "artificial-delay-ms", 0, "additional worker delay per batch (milliseconds)")
	f.Float64Var(&o.settings.MotionThreshold, "motion-threshold", 0, "drop motion scores below this value")
	f.Float64Var(&o.engine.GyroLowThreshold, "gyro-low-threshold", 0.5, "low angular velocity threshold in rad/s for batches of four")
	f.Float64Var(&o.engine.GyroHighThreshold, "gyro-high-threshold", 2.0, "high angular velocity threshold in rad/s for single frames (0 disables)")
	f.DurationVar(&o.inferenceLimit, "inference-limit", 0, "raise motion threshold when detector inference exceeds this duration (0 disables)")
	f.Float64Var(&o.thresholdIncrement, "motion-threshold-step", 1, "motion threshold increase per slow inference")
	f.Float64Var(&o.thresholdMax, "motion-threshold-max", 255, "maximum automatic motion threshold")
	f.IntVar(&o.settings.MaxDropIntervalMS, "max-drop-interval-ms", 1000, "maximum motion-gate gap in milliseconds (0 disables)")
	f.IntVar(&o.engine.BatchSize, "batch-size", 1, "maximum frames per RPC (1..32)")
	f.IntVar(&o.engine.BatchSize, "batch", 1, "maximum frames per RPC (1..32)")
	f.IntVar(&o.engine.Workers, "workers", 2, "concurrent inference workers")
	f.DurationVar(&o.engine.BatchWait, "batch-wait", 12*time.Millisecond, "maximum coalescing delay with a worker available")
	f.DurationVar(&o.timeout, "timeout", 250*time.Millisecond, "deadline per RPC attempt")
	f.IntVar(&o.attempts, "attempts", 3, "maximum attempts per batch")
	if err := f.Parse(args); err != nil {
		return o, err
	}
	framesSet := false
	f.Visit(func(option *flag.Flag) {
		switch option.Name {
		case "frames":
			framesSet = true
		case "web":
			o.keepDashboard = o.web != "" && !*exitOnFinish
		}
	})
	if f.NArg() != 0 || (framesSet && o.frames < 1) || o.rate < 1 || o.rate > sim.MaxRate {
		return o, fmt.Errorf("expected flags only, positive frame count and rate in 1..%d", sim.MaxRate)
	}
	if o.inferenceLimit < 0 || o.thresholdIncrement < 0 || o.thresholdMax < 0 || math.IsNaN(o.thresholdIncrement) || math.IsInf(o.thresholdIncrement, 0) || math.IsNaN(o.thresholdMax) || math.IsInf(o.thresholdMax, 0) {
		return o, errors.New("inference limit and motion threshold feedback settings must be finite and nonnegative")
	}
	switch o.mode {
	case "synthetic":
		if !framesSet {
			o.frames = 60
		}
	case "live":
		if o.camera == "" {
			return o, errors.New("--source live requires --camera")
		}
	case "replay":
		if o.replay == "" {
			return o, errors.New("--source replay requires --replay")
		}
	default:
		return o, fmt.Errorf("unknown source %q", o.mode)
	}
	if o.mode != "live" && (o.camera != "" || o.imu != "") {
		return o, errors.New("--camera and --imu require --source live")
	}
	if o.mode != "replay" && o.replay != "" {
		return o, errors.New("--replay requires --source replay")
	}
	o.settings.BatchSize = o.engine.BatchSize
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
	logger := slog.New(slog.NewTextHandler(stderr, nil))
	var observer *metrics.Metrics
	if o.metrics != "" {
		observer = metrics.New()
		_, stopMetrics, err := startMetricsServer(o.metrics, o.webLAN, observer.Handler(), logger)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		defer stopMetrics()
	}
	if o.serve {
		return serve(ctx, o, client, stderr, logger, observer)
	}
	rec, err := newRunRecorder(o, client)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	o.engine.Observer = runObserver(observer, rec)
	var panel *dashboard.Dashboard
	var e *engine.Engine
	var lastError string
	var mu sync.Mutex
	onTelemetry := telemetrySink(observer, rec)
	infer := func(ctx context.Context, frames []*pb.Frame) (int, error) {
		var view func(*pb.Frame, *pb.FrameResult)
		if panel != nil {
			view = panel.Observe
		}
		n, err := inferWithFeedback(ctx, client, frames, resultSink(rec, view), onTelemetry, e, o)
		if err != nil {
			rec.SetLastError(err)
			mu.Lock()
			lastError = err.Error()
			mu.Unlock()
		}
		return n, err
	}
	// panel is set before capture and the engine start, so both goroutines see it.
	o.engine.Decide = func(id uint64, d engine.Decision) {
		if panel != nil {
			panel.Decide(id, d)
		}
	}
	e, err = engine.New(o.engine, infer)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if err := e.SetSettings(o.settings); err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if observer != nil {
		observer.SetSource(e.Stats)
		observer.SetSettingsSource(e.Settings)
		observer.SetRunSource(rec.Snapshot)
	}
	runCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	if o.web != "" {
		listener, scheme, err := openDashboardListener(o)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		panel = dashboard.New(e.Stats, e.Settings, settingsUpdater(e, rec, nil))
		panel.SetRecorder(rec)
		if o.webLAN {
			panel.AllowLAN()
		}
		if err := configureLibrary(panel, o); err != nil {
			listener.Close()
			fmt.Fprintln(stderr, err)
			return 1
		}
		if o.uploads != "" {
			if err := panel.EnableUploads(o.uploads, os.Args[0]); err != nil {
				listener.Close()
				fmt.Fprintln(stderr, err)
				return 1
			}
		}
		// Only retain a session for playback when the source has a frame limit or replay EOF.
		if o.keepDashboard && (o.mode == "replay" || o.frames > 0) {
			if err := panel.EnablePlayback(); err != nil {
				listener.Close()
				fmt.Fprintln(stderr, err)
				return 1
			}
		}
		stop := serveDashboard(listener, panel, cancel)
		defer stop()
		printDashboardURLs(stderr, o, listener, scheme)
	}
	input, err := o.openSource()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	start := time.Now()
	done := make(chan struct{})
	stopSampler := startSampler(rec, e.Stats)
	go func() { defer close(done); e.Run(runCtx) }()
	streamErr := capture(runCtx, input, o, e, panel, rec)
	streamErr = errors.Join(streamErr, input.Close())
	e.Close()
	<-done
	stopSampler()
	interrupted := ctx.Err() != nil
	elapsed := time.Since(start).Seconds()
	if panel != nil {
		panel.Finish(elapsed)
		streamErr = errors.Join(streamErr, panel.PlaybackError())
	}
	stats := e.Stats()
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	out := report{Stats: stats, Retries: client.Retries(), Elapsed: elapsed,
		CompletedFPS: completedFPS(stats.Completed, elapsed), HeapBytes: mem.HeapAlloc,
		Example: sample(client.Example()), LastError: lastError}
	if err := json.NewEncoder(stdout).Encode(out); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if cause := context.Cause(runCtx); ctx.Err() == nil && cause != nil {
		streamErr = errors.Join(streamErr, cause)
	}
	if streamErr != nil {
		fmt.Fprintln(stderr, streamErr)
	}
	if interrupted {
		return exitInterrupted
	}
	if streamErr != nil || stats.Failed > 0 {
		return 1
	}
	if o.keepDashboard {
		fmt.Fprintln(stderr, "Run complete. Dashboard remains open. Press Ctrl-C to close.")
		<-runCtx.Done()
		if ctx.Err() == nil {
			fmt.Fprintln(stderr, context.Cause(runCtx))
			return 1
		}
	}
	return 0
}

func main() {
	// The first SIGINT/SIGTERM cancels ctx: capture stops, queued frames drain or
	// are dropped, servers drain, and the final report is still printed.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	// A second registration sees the same signals, so watchShutdown can count them.
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	finished := make(chan struct{})
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	go watchShutdown(ctx, finished, signals, shutdownGrace, logger, os.Exit)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	close(finished)
	stop()
	os.Exit(code)
}
