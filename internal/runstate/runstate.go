// Package runstate keeps the per-run state that engine.Stats does not carry:
// launch settings, detector telemetry, IMU readings, per-label detection
// totals, client error counters and a short time series for charts.
//
// A Recorder is safe for concurrent use. Workers report telemetry and
// results, the capture loop reports IMU samples, and the dashboard and
// Prometheus collector read snapshots.
package runstate

import (
	"errors"
	"math"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
	"github.com/voixy25/robot-scheduler/internal/transport"
)

const (
	// maxLabels bounds the label map: labels come from the detector, so a
	// misbehaving model must not grow memory without limit.
	maxLabels = 64
	// maxLabelBytes truncates long labels on a UTF-8 rune boundary.
	maxLabelBytes = 64
	// OtherLabel collects detections once maxLabels distinct labels are known.
	OtherLabel = "(other)"
	// UnlabeledLabel names detections whose label is empty.
	UnlabeledLabel = "(unlabeled)"
	// maxErrorBytes truncates the retained last error message.
	maxErrorBytes = 512
)

// Info describes how the run was launched. It never changes during a run.
// Every field is a command-line setting; none can be changed from the dashboard.
type Info struct {
	Mode              string  `json:"mode"`   // synthetic, live or replay
	Source            string  `json:"source"` // camera address, replay path or "synthetic"
	IMU               string  `json:"imu,omitempty"`
	Record            string  `json:"record,omitempty"`
	Detector          string  `json:"detector"`
	RateFPS           int     `json:"rate_fps"`
	FrameLimit        int     `json:"frame_limit"` // 0 means unlimited
	QueueSize         int     `json:"queue_size"`
	Workers           int     `json:"workers"`
	BatchWaitMS       float64 `json:"batch_wait_ms"`
	TimeoutMS         float64 `json:"rpc_timeout_ms"`
	Attempts          int     `json:"rpc_attempts"`
	GyroLowThreshold  float64 `json:"gyro_low_threshold"`
	GyroHighThreshold float64 `json:"gyro_high_threshold"`
	InferenceLimitMS  float64 `json:"inference_limit_ms"` // 0 disables backpressure
	ThresholdStep     float64 `json:"motion_threshold_step"`
	ThresholdMax      float64 `json:"motion_threshold_max"`
}

// Telemetry is the latest detector report. Nil sensor fields are unavailable.
type Telemetry struct {
	Samples         uint64    `json:"samples"`
	InferenceMS     float64   `json:"inference_ms"`
	CPUTemperatureC *float64  `json:"cpu_temperature_c"`
	GPUTemperatureC *float64  `json:"gpu_temperature_c"`
	CPULoad         *float64  `json:"cpu_load"`
	GPULoad         *float64  `json:"gpu_load"`
	UpdatedAt       time.Time `json:"updated_at,omitzero"`
}

// Motion is the latest IMU reading and the motion signal the engine used.
type Motion struct {
	// Source is "imu", "visual" or "imu+visual" (live camera with an IMU
	// stream, where the engine takes the larger of both); "" before any frame.
	Source      string     `json:"source"`
	HasIMU      bool       `json:"has_imu"`
	AccelMPS2   [3]float64 `json:"accel_mps2"` // x, y, z in m/s²
	GyroRadPS   [3]float64 `json:"gyro_radps"` // x, y, z in rad/s
	Frames      uint64     `json:"frames"`
	IMUFrames   uint64     `json:"imu_frames"`
	MotionScore float64    `json:"motion_score"`
}

// LabelCount is a cumulative detection total for one label.
type LabelCount struct {
	Label string `json:"label"`
	Count uint64 `json:"count"`
}

// Snapshot is a consistent copy of a Recorder's state.
type Snapshot struct {
	Info                Info         `json:"info"`
	Telemetry           Telemetry    `json:"telemetry"`
	Motion              Motion       `json:"motion"`
	Labels              []LabelCount `json:"detections_by_label"`
	ConfiguredThreshold float64      `json:"configured_motion_threshold"`
	Retries             uint64       `json:"retries"`
	LastError           string       `json:"last_error"`
	HeapBytes           uint64       `json:"go_heap_bytes"`
}

// Recorder accumulates one run's state. The zero value is not usable; call New.
type Recorder struct {
	info Info

	mu         sync.Mutex
	retries    func() uint64
	telemetry  Telemetry
	motion     Motion
	labels     map[string]uint64
	configured float64
	lastError  string
	heapBytes  uint64
	series     ring
	window     interval
}

// New returns a Recorder that keeps up to capacity time-series samples.
func New(info Info, capacity int) (*Recorder, error) {
	if capacity < 1 {
		return nil, errors.New("runstate: time series capacity must be positive")
	}
	return &Recorder{info: info, labels: make(map[string]uint64), series: newRing(capacity)}, nil
}

// Info returns the launch settings.
func (r *Recorder) Info() Info { return r.info }

// SetRetries selects the transport retry counter reported in snapshots.
func (r *Recorder) SetRetries(retries func() uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.retries = retries
}

// SetConfiguredThreshold records the motion threshold the user asked for.
// Backpressure may later raise the engine's effective threshold above it.
func (r *Recorder) SetConfiguredThreshold(threshold float64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.configured = threshold
}

// ConfiguredThreshold returns the user's motion threshold.
func (r *Recorder) ConfiguredThreshold() float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.configured
}

// SetLastError keeps the most recent inference error; nil is ignored.
func (r *Recorder) SetLastError(err error) {
	if err == nil {
		return
	}
	msg := truncate(err.Error(), maxErrorBytes)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastError = msg
}

// ObserveTelemetry stores the latest detector telemetry sample.
func (r *Recorder) ObserveTelemetry(t transport.Telemetry) {
	now := time.Now()
	ms := float64(t.InferenceDuration) / float64(time.Millisecond)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.telemetry = Telemetry{
		Samples: r.telemetry.Samples + 1, InferenceMS: ms, UpdatedAt: now,
		CPUTemperatureC: copyFloat(t.CPUTemperatureC), GPUTemperatureC: copyFloat(t.GPUTemperatureC),
		CPULoad: copyFloat(t.CPULoad), GPULoad: copyFloat(t.GPULoad),
	}
	r.window.inferenceSum += ms
	r.window.inferenceCount++
}

// ObserveFrame records the motion signal of one captured frame. imu is the
// frame's averaged reading and may be nil; window reports raw IMU readings.
func (r *Recorder) ObserveFrame(motionSource string, motion float64, imu *pb.Imu, window bool) {
	source := motionSource
	if window && motionSource != "imu" {
		source = "imu+visual"
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	m := r.motion
	m.Source, m.MotionScore = source, motion
	m.Frames++
	accel := [3]float64{float64(imu.GetAccelX()), float64(imu.GetAccelY()), float64(imu.GetAccelZ())}
	gyro := [3]float64{float64(imu.GetGyroX()), float64(imu.GetGyroY()), float64(imu.GetGyroZ())}
	// A replayed session may hold NaN or Inf readings; JSON cannot encode them.
	if imu != nil && finite(accel[:]...) && finite(gyro[:]...) {
		m.HasIMU = true
		m.IMUFrames++
		m.AccelMPS2, m.GyroRadPS = accel, gyro
	}
	if !finite(m.MotionScore) {
		m.MotionScore = 0
	}
	r.motion = m
}

// ObserveResult adds a frame's detections to the per-label totals.
func (r *Recorder) ObserveResult(result *pb.FrameResult) {
	detections := result.GetDetections()
	if len(detections) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, d := range detections {
		label := normalizeLabel(d.GetLabel())
		if _, known := r.labels[label]; !known && len(r.labels) >= maxLabels {
			label = OtherLabel
		}
		r.labels[label]++
	}
}

// Dispatched implements engine.Observer: it feeds the batch-size series.
func (r *Recorder) Dispatched(frames int) {
	if frames <= 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.window.frames += uint64(frames)
	r.window.batches++
}

// Finished implements engine.Observer. Latency comes from engine.Stats.
func (r *Recorder) Finished(time.Duration, bool) {}

// Snapshot returns a copy of the current state.
func (r *Recorder) Snapshot() Snapshot {
	r.mu.Lock()
	s := Snapshot{
		Info: r.info, Motion: r.motion, ConfiguredThreshold: r.configured,
		LastError: r.lastError, HeapBytes: r.heapBytes, Labels: sortedLabels(r.labels),
		Telemetry: copyTelemetry(r.telemetry),
	}
	retries := r.retries
	r.mu.Unlock()
	if retries != nil {
		s.Retries = retries() // outside the lock: the source may take its own.
	}
	return s
}

func sortedLabels(labels map[string]uint64) []LabelCount {
	out := make([]LabelCount, 0, len(labels))
	for label, count := range labels {
		out = append(out, LabelCount{Label: label, Count: count})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Label < out[j].Label
	})
	return out
}

func normalizeLabel(label string) string {
	label = strings.TrimSpace(strings.ToValidUTF8(label, "�"))
	if label == "" {
		return UnlabeledLabel
	}
	return truncate(label, maxLabelBytes)
}

// truncate cuts s to at most n bytes without splitting a rune.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func finite(values ...float64) bool {
	for _, v := range values {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return false
		}
	}
	return true
}

func copyFloat(v *float64) *float64 {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

func copyTelemetry(t Telemetry) Telemetry {
	t.CPUTemperatureC = copyFloat(t.CPUTemperatureC)
	t.GPUTemperatureC = copyFloat(t.GPUTemperatureC)
	t.CPULoad = copyFloat(t.CPULoad)
	t.GPULoad = copyFloat(t.GPULoad)
	return t
}
