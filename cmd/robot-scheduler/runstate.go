package main

import (
	"context"
	"net/url"
	"time"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
	"github.com/voixy25/robot-scheduler/internal/engine"
	"github.com/voixy25/robot-scheduler/internal/metrics"
	"github.com/voixy25/robot-scheduler/internal/runstate"
	"github.com/voixy25/robot-scheduler/internal/transport"
)

// samplePeriod is the resolution of the dashboard time series.
const samplePeriod = time.Second

// runInfo describes the launch settings shown read-only in the dashboard.
func runInfo(o options) runstate.Info {
	info := runstate.Info{
		Mode: o.mode, IMU: redactURL(o.imu), Record: o.record, Detector: o.target,
		RateFPS: o.rate, FrameLimit: o.frames, QueueSize: o.engine.QueueSize, Workers: o.engine.Workers,
		BatchWaitMS: durationMS(o.engine.BatchWait), TimeoutMS: durationMS(o.timeout), Attempts: o.attempts,
		GyroLowThreshold: o.engine.GyroLowThreshold, GyroHighThreshold: o.engine.GyroHighThreshold,
		InferenceLimitMS: durationMS(o.inferenceLimit), ThresholdStep: o.thresholdIncrement, ThresholdMax: o.thresholdMax,
	}
	switch o.mode {
	case "live":
		info.Source = redactURL(o.camera)
	case "replay":
		info.Source = o.replay
	default:
		info.Source = o.mode
	}
	return info
}

// redactURL keeps credentials out of the dashboard: user info such as
// http://user:pass@camera/ and query strings, which IP cameras often use for
// passwords (?user=admin&pwd=...), are dropped. Opaque values such as
// webcam:0 and file:PATH pass through unchanged.
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "(unparseable address)"
	}
	if u.Opaque != "" {
		return raw
	}
	if u.User == nil && u.RawQuery == "" && u.Fragment == "" {
		return raw
	}
	redacted := ""
	if u.RawQuery != "" {
		redacted = "?…"
	}
	u.User, u.RawQuery, u.Fragment, u.ForceQuery = nil, "", "", false
	return u.String() + redacted
}

func durationMS(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

// newRunRecorder creates one run's state and seeds the user's motion threshold.
func newRunRecorder(o options, client *transport.Client) (*runstate.Recorder, error) {
	rec, err := runstate.New(runInfo(o), runstate.DefaultCapacity)
	if err != nil {
		return nil, err
	}
	rec.SetRetries(client.Retries)
	rec.SetConfiguredThreshold(o.settings.MotionThreshold)
	return rec, nil
}

// startSampler fills the recorder's time series until the returned stop runs.
// stop waits for the final sample, so it never leaks the goroutine.
func startSampler(rec *runstate.Recorder, stats func() engine.Stats) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); rec.Run(ctx, stats, samplePeriod) }()
	return func() { cancel(); <-done }
}

// fanout forwards engine events to several observers.
type fanout []engine.Observer

func (f fanout) Dispatched(frames int) {
	for _, o := range f {
		o.Dispatched(frames)
	}
}

func (f fanout) Finished(latency time.Duration, failed bool) {
	for _, o := range f {
		o.Finished(latency, failed)
	}
}

// runObserver feeds the recorder and, when --metrics is set, Prometheus.
// A nil *metrics.Metrics is skipped, not wrapped, so no typed-nil reaches the engine.
func runObserver(m *metrics.Metrics, rec *runstate.Recorder) engine.Observer {
	if m == nil {
		return rec
	}
	return fanout{m, rec}
}

// telemetrySink stores detector telemetry for the dashboard and Prometheus.
func telemetrySink(m *metrics.Metrics, rec *runstate.Recorder) func(transport.Telemetry) {
	return func(t transport.Telemetry) {
		rec.ObserveTelemetry(t)
		if m != nil {
			m.ObserveTelemetry(t)
		}
	}
}

// resultSink counts detections per label and forwards results to view, if any.
func resultSink(rec *runstate.Recorder, view func(*pb.Frame, *pb.FrameResult)) func(*pb.Frame, *pb.FrameResult) {
	return func(f *pb.Frame, result *pb.FrameResult) {
		rec.ObserveResult(result)
		if view != nil {
			view(f, result)
		}
	}
}

// settingsUpdater applies dashboard settings and remembers the user's
// threshold, which backpressure may later raise in the engine only.
func settingsUpdater(e *engine.Engine, rec *runstate.Recorder, after func(engine.Settings)) func(engine.Settings) error {
	return func(s engine.Settings) error {
		if err := e.SetSettings(s); err != nil {
			return err
		}
		rec.SetConfiguredThreshold(s.MotionThreshold)
		if after != nil {
			after(s)
		}
		return nil
	}
}
