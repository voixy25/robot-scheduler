// Package metrics exports scheduler state in the Prometheus text format.
//
// Process-lifetime counters and the latency histogram are fed by the engine's
// Observer hook, so they keep growing when --serve replaces the engine for a
// new run. Queue depth and per-run accounting are read from the current
// engine's Stats at scrape time.
//
// Dispatch rate: rate(robot_scheduler_frames_dispatched_total[1m]).
// Latency:       histogram_quantile(0.95, rate(robot_scheduler_frame_latency_seconds_bucket[5m])).
package metrics

import (
	"net/http"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/voixy25/robot-scheduler/internal/engine"
	"github.com/voixy25/robot-scheduler/internal/runstate"
	"github.com/voixy25/robot-scheduler/internal/transport"
)

const namespace = "robot_scheduler"

// latencyBuckets span 1 ms to ~16 s, covering both the simulated detector and CPU YOLO.
var latencyBuckets = prometheus.ExponentialBuckets(0.001, 2, 15)

// Metrics implements engine.Observer and serves a private Prometheus registry.
type Metrics struct {
	registry   *prometheus.Registry
	dispatched prometheus.Counter
	batches    prometheus.Counter
	completed  prometheus.Counter
	failed     prometheus.Counter
	latency    prometheus.Histogram
	batchSizes prometheus.Histogram
	inference  prometheus.Histogram

	mu             sync.Mutex
	source         func() engine.Stats
	settingsSource func() engine.Settings
	runSource      func() runstate.Snapshot
}

// New registers the scheduler, Go runtime and process collectors.
func New() *Metrics {
	finished := prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace, Name: "frames_finished_total",
		Help: "Frames whose inference call returned, by result.",
	}, []string{"result"})
	m := &Metrics{
		registry: prometheus.NewRegistry(),
		dispatched: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace, Name: "frames_dispatched_total",
			Help: "Frames handed to inference workers. Use rate() for the dispatch rate.",
		}),
		batches: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace, Name: "batches_dispatched_total",
			Help: "Batches handed to inference workers.",
		}),
		completed: finished.WithLabelValues("completed"),
		failed:    finished.WithLabelValues("failed"),
		batchSizes: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: namespace, Name: "batch_size_frames",
			Help:    "Distribution of frames per dispatched batch.",
			Buckets: prometheus.LinearBuckets(1, 1, 32),
		}),
		latency: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: namespace, Name: "frame_latency_seconds",
			Help:    "Submit-to-reply latency per frame, including failed calls.",
			Buckets: latencyBuckets,
		}),
		inference: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: namespace, Name: "inference_duration_seconds",
			Help:    "Detector-reported inference time per successful RPC.",
			Buckets: latencyBuckets,
		}),
	}
	m.registry.MustRegister(m.dispatched, m.batches, finished, m.latency, m.batchSizes, m.inference, statsCollector{m},
		collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	return m
}

// SetSource selects the engine whose queue depth and run accounting are exported.
func (m *Metrics) SetSource(stats func() engine.Stats) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.source = stats
}

func (m *Metrics) snapshot() engine.Stats {
	m.mu.Lock()
	source := m.source
	m.mu.Unlock()
	if source == nil {
		return engine.Stats{}
	}
	return source()
}

// SetSettingsSource selects the current engine's runtime controls for scrapes.
func (m *Metrics) SetSettingsSource(settings func() engine.Settings) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.settingsSource = settings
}

func (m *Metrics) settings() engine.Settings {
	m.mu.Lock()
	source := m.settingsSource
	m.mu.Unlock()
	if source == nil {
		return engine.Settings{}
	}
	return source()
}

// SetRunSource selects the current run's telemetry, IMU and threshold state.
func (m *Metrics) SetRunSource(run func() runstate.Snapshot) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.runSource = run
}

func (m *Metrics) run() (runstate.Snapshot, bool) {
	m.mu.Lock()
	source := m.runSource
	m.mu.Unlock()
	if source == nil {
		return runstate.Snapshot{}, false
	}
	return source(), true
}

// ObserveTelemetry records one detector telemetry sample.
func (m *Metrics) ObserveTelemetry(t transport.Telemetry) {
	m.inference.Observe(t.InferenceDuration.Seconds())
}

// Dispatched implements engine.Observer.
func (m *Metrics) Dispatched(frames int) {
	m.dispatched.Add(float64(frames))
	m.batches.Inc()
	m.batchSizes.Observe(float64(frames))
}

// Finished implements engine.Observer.
func (m *Metrics) Finished(latency time.Duration, failed bool) {
	m.latency.Observe(latency.Seconds())
	if failed {
		m.failed.Inc()
	} else {
		m.completed.Inc()
	}
}

// Handler serves the registry in the Prometheus exposition format.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{Registry: m.registry})
}

var (
	motionThresholdDesc = prometheus.NewDesc(namespace+"_motion_threshold", "Current runtime motion threshold.", nil, nil)
	framesDroppedDesc   = prometheus.NewDesc(namespace+"_frames_dropped", "Frames dropped in the current run, by reason.", []string{"reason"}, nil)
	queueDepthDesc      = prometheus.NewDesc(namespace+"_queue_depth",
		"Frames waiting in the priority queue.", nil, nil)
	queuePeakDesc = prometheus.NewDesc(namespace+"_queue_peak_depth",
		"Highest queue depth in the current run.", nil, nil)
	inFlightDesc = prometheus.NewDesc(namespace+"_in_flight_frames",
		"Frames inside running inference calls.", nil, nil)
	runFramesDesc = prometheus.NewDesc(namespace+"_run_frames",
		"Frame accounting for the current run (resets when --serve starts a new run).", []string{"outcome"}, nil)
	runLatencyDesc = prometheus.NewDesc(namespace+"_run_latency_seconds",
		"Latency percentiles over the last 4096 finished frames of the current run.", []string{"quantile"}, nil)
	configuredThresholdDesc = prometheus.NewDesc(namespace+"_motion_threshold_configured",
		"Motion threshold set by flag or dashboard; robot_scheduler_motion_threshold is the effective value after backpressure.", nil, nil)
	lastInferenceDesc = prometheus.NewDesc(namespace+"_inference_duration_last_seconds",
		"Most recent detector-reported inference time.", nil, nil)
	cpuTempDesc = prometheus.NewDesc(namespace+"_detector_cpu_temperature_celsius",
		"Detector host CPU temperature (absent when the sensor is unavailable).", nil, nil)
	gpuTempDesc = prometheus.NewDesc(namespace+"_detector_gpu_temperature_celsius",
		"Detector host GPU temperature (absent when the sensor is unavailable).", nil, nil)
	cpuLoadDesc = prometheus.NewDesc(namespace+"_detector_cpu_load_ratio",
		"Detector host 1-minute load average divided by CPU count (absent when unavailable).", nil, nil)
	gpuLoadDesc = prometheus.NewDesc(namespace+"_detector_gpu_load_ratio",
		"Detector host GPU utilisation 0..1 (absent when unavailable).", nil, nil)
	imuGyroDesc = prometheus.NewDesc(namespace+"_imu_gyro_radians_per_second",
		"Latest averaged IMU angular velocity, by axis.", []string{"axis"}, nil)
	imuAccelDesc = prometheus.NewDesc(namespace+"_imu_accel_meters_per_second_squared",
		"Latest averaged IMU acceleration, by axis.", []string{"axis"}, nil)
	runDescs = []*prometheus.Desc{configuredThresholdDesc, lastInferenceDesc, cpuTempDesc, gpuTempDesc,
		cpuLoadDesc, gpuLoadDesc, imuGyroDesc, imuAccelDesc}
)

// statsCollector reads engine.Stats once per scrape so every series in a scrape is consistent.
type statsCollector struct{ m *Metrics }

func (c statsCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{queueDepthDesc, queuePeakDesc, inFlightDesc, runFramesDesc, runLatencyDesc, motionThresholdDesc, framesDroppedDesc} {
		ch <- d
	}
	for _, d := range runDescs {
		ch <- d
	}
}

func (c statsCollector) Collect(ch chan<- prometheus.Metric) {
	s := c.m.snapshot()
	gauge := func(desc *prometheus.Desc, value float64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, value, labels...)
	}
	gauge(motionThresholdDesc, c.m.settings().MotionThreshold)
	gauge(framesDroppedDesc, float64(s.DroppedMotion), "motion")
	gauge(framesDroppedDesc, float64(s.DroppedOverload), "overload")
	gauge(framesDroppedDesc, float64(s.DroppedCanceled), "canceled")
	gauge(queueDepthDesc, float64(s.Pending))
	gauge(queuePeakDesc, float64(s.PeakPending))
	gauge(inFlightDesc, float64(s.InFlight))
	for _, outcome := range []struct {
		name  string
		value uint64
	}{
		{"submitted", s.Submitted}, {"completed", s.Completed}, {"failed", s.Failed},
		{"dropped_motion", s.DroppedMotion}, {"dropped_overload", s.DroppedOverload},
		{"dropped_canceled", s.DroppedCanceled}, {"rejected", s.Rejected}, {"forced", s.Forced},
		{"detections", s.Detections},
	} {
		gauge(runFramesDesc, float64(outcome.value), outcome.name)
	}
	gauge(runLatencyDesc, s.LatencyP50MS/1000, "0.5")
	gauge(runLatencyDesc, s.LatencyP95MS/1000, "0.95")
	gauge(runLatencyDesc, s.LatencyP99MS/1000, "0.99")
	if run, ok := c.m.run(); ok {
		collectRun(run, gauge)
	}
}

// collectRun exports run-state gauges. Unavailable sensors are omitted rather
// than reported as zero, so alerts never fire on a missing reading.
func collectRun(run runstate.Snapshot, gauge func(*prometheus.Desc, float64, ...string)) {
	gauge(configuredThresholdDesc, run.ConfiguredThreshold)
	t := run.Telemetry
	if t.Samples > 0 {
		gauge(lastInferenceDesc, t.InferenceMS/1000)
	}
	for _, sensor := range []struct {
		desc  *prometheus.Desc
		value *float64
	}{{cpuTempDesc, t.CPUTemperatureC}, {gpuTempDesc, t.GPUTemperatureC}, {cpuLoadDesc, t.CPULoad}, {gpuLoadDesc, t.GPULoad}} {
		if sensor.value != nil {
			gauge(sensor.desc, *sensor.value)
		}
	}
	if !run.Motion.HasIMU {
		return
	}
	for i, axis := range []string{"x", "y", "z"} {
		gauge(imuGyroDesc, run.Motion.GyroRadPS[i], axis)
		gauge(imuAccelDesc, run.Motion.AccelMPS2[i], axis)
	}
}
