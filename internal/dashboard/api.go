package dashboard

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/voixy25/robot-scheduler/internal/engine"
	"github.com/voixy25/robot-scheduler/internal/runstate"
)

// Run states reported by the API and the event stream.
const (
	stateIdle     = "idle"
	stateRunning  = "running"
	stateFinished = "finished"
)

// runtimeSettings names the four settings the dashboard can change during a
// run. Everything in runstate.Info is fixed by command-line flags.
// timeseriesPeriod is the CLI sampler's resolution (cmd/robot-scheduler samplePeriod).
const timeseriesPeriod = time.Second

var runtimeSettings = []string{"artificial_delay_ms", "motion_threshold", "max_drop_interval_ms", "batch_size"}

// SetRecorder attaches the run's telemetry, IMU and time-series state. Call before serving.
func (d *Dashboard) SetRecorder(rec *runstate.Recorder) { d.rec = rec }

func (d *Dashboard) registerAPI() {
	d.mux.HandleFunc("GET /api/v1/status", d.apiStatus)
	d.mux.HandleFunc("GET /api/v1/stats", d.apiStats)
	d.mux.HandleFunc("GET /api/v1/timeseries", d.apiTimeseries)
	d.mux.HandleFunc("GET /api/v1/recordings", d.apiRecordings)
	d.mux.HandleFunc("GET /api/v1/evaluation", d.apiEvaluation)
	d.mux.HandleFunc("GET /api/v1/events", d.events)
	d.mux.HandleFunc("GET /evaluation/{name}", d.evaluationFile)
}

// envelope is the response shape of every /api/v1 JSON endpoint.
type envelope struct {
	Success bool   `json:"success"`
	Data    any    `json:"data,omitempty"`
	Error   string `json:"error,omitempty"`
}

// writeJSON encodes before writing the status, so an unencodable value
// becomes a 500 envelope instead of a 200 with an empty body.
func writeJSON(w http.ResponseWriter, status int, body envelope) {
	data, err := json.Marshal(body)
	if err != nil {
		status = http.StatusInternalServerError
		data, _ = json.Marshal(envelope{Error: "Could not encode response."})
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(append(data, '\n')) // Only fails when the client has gone.
}

func writeData(w http.ResponseWriter, data any) {
	writeJSON(w, http.StatusOK, envelope{Success: true, Data: data})
}

// thresholdView compares the user's motion threshold with the one the engine
// enforces after inference backpressure raised it.
type thresholdView struct {
	Configured float64 `json:"configured"`
	Effective  float64 `json:"effective"`
	Raised     bool    `json:"raised_by_backpressure"`
}

func (d *Dashboard) threshold() thresholdView {
	effective := d.settings().MotionThreshold
	configured := effective
	if d.rec != nil {
		configured = d.rec.ConfiguredThreshold()
	}
	return thresholdView{Configured: configured, Effective: effective, Raised: effective > configured}
}

func (d *Dashboard) state(finished bool) string {
	switch {
	case finished:
		return stateFinished
	case d.runner != nil && d.runLabel == "":
		return stateIdle
	default:
		return stateRunning
	}
}

// statsPayload is the body of GET /api/v1/stats and of each "stats" event.
type statsPayload struct {
	State    string `json:"state"`
	RunLabel string `json:"run_label"`
	engine.Stats
	InputFPS          float64               `json:"input_fps"`
	OutputFPS         float64               `json:"completed_fps"`
	Retries           uint64                `json:"retries"`
	LastError         string                `json:"last_error"`
	HeapBytes         uint64                `json:"go_heap_bytes"`
	MotionThreshold   thresholdView         `json:"motion_threshold"`
	Telemetry         runstate.Telemetry    `json:"telemetry"`
	Motion            runstate.Motion       `json:"motion"`
	DetectionsByLabel []runstate.LabelCount `json:"detections_by_label"`
	Sample            *runstate.Sample      `json:"sample"`
}

func (d *Dashboard) statsPayload() statsPayload {
	view := d.snapshot()
	p := statsPayload{State: d.state(view.Finished), RunLabel: d.runLabel, Stats: view.Stats,
		InputFPS: view.InputFPS, OutputFPS: view.OutputFPS, MotionThreshold: d.threshold(),
		DetectionsByLabel: []runstate.LabelCount{}}
	if d.rec == nil {
		return p
	}
	run := d.rec.Snapshot()
	p.Retries, p.LastError, p.HeapBytes = run.Retries, run.LastError, run.HeapBytes
	p.Telemetry, p.Motion, p.DetectionsByLabel = run.Telemetry, run.Motion, run.Labels
	if sample, ok := d.rec.Latest(); ok {
		p.Sample = &sample
	}
	return p
}

type statusPayload struct {
	State           string          `json:"state"`
	RunLabel        string          `json:"run_label"`
	Launch          *runstate.Info  `json:"launch"`
	Runtime         engine.Settings `json:"runtime"`
	RuntimeSettings []string        `json:"runtime_settings"`
	MotionThreshold thresholdView   `json:"motion_threshold"`
	ServerTime      time.Time       `json:"server_time"`
}

func (d *Dashboard) apiStatus(w http.ResponseWriter, _ *http.Request) {
	p := statusPayload{State: d.state(d.snapshot().Finished), RunLabel: d.runLabel, Runtime: d.settings(),
		RuntimeSettings: runtimeSettings, MotionThreshold: d.threshold(), ServerTime: time.Now()}
	if d.rec != nil {
		info := d.rec.Info()
		p.Launch = &info
	}
	writeData(w, p)
}

func (d *Dashboard) apiStats(w http.ResponseWriter, _ *http.Request) {
	writeData(w, d.statsPayload())
}

type timeseriesPayload struct {
	PeriodMS int64             `json:"period_ms"`
	Samples  []runstate.Sample `json:"samples"`
}

func (d *Dashboard) apiTimeseries(w http.ResponseWriter, _ *http.Request) {
	p := timeseriesPayload{PeriodMS: timeseriesPeriod.Milliseconds(), Samples: []runstate.Sample{}}
	if d.rec != nil {
		p.Samples = d.rec.Series()
	}
	writeData(w, p)
}

type recordingPayload struct {
	ID        string    `json:"id,omitempty"`
	Name      string    `json:"name"`
	Source    string    `json:"source"`
	SizeBytes int64     `json:"size_bytes"`
	Modified  time.Time `json:"modified"`
	Current   bool      `json:"current"`
	Runnable  bool      `json:"runnable"`
}

func (d *Dashboard) apiRecordings(w http.ResponseWriter, _ *http.Request) {
	list := d.recordings()
	out := make([]recordingPayload, 0, len(list))
	for _, r := range list {
		out = append(out, recordingPayload{ID: r.ID, Name: r.Name, Source: r.Origin, SizeBytes: r.Size,
			Modified: r.Uploaded, Current: r.Current, Runnable: r.Runnable})
	}
	writeData(w, out)
}

func (d *Dashboard) apiEvaluation(w http.ResponseWriter, _ *http.Request) {
	writeData(w, d.evaluation())
}
