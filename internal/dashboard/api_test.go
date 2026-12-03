package dashboard

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
	"github.com/voixy25/robot-scheduler/internal/engine"
	"github.com/voixy25/robot-scheduler/internal/runstate"
	"github.com/voixy25/robot-scheduler/internal/transport"
)

// apiDashboard returns a dashboard whose engine threshold was raised to 30 by
// backpressure while the user configured 24.
func apiDashboard(t *testing.T) (*Dashboard, *runstate.Recorder) {
	t.Helper()
	settings := engine.Settings{BatchSize: 2, MotionThreshold: 30}
	d := New(func() engine.Stats {
		return engine.Stats{Submitted: 9, Rejected: 2, Pending: 3, Completed: 4}
	}, func() engine.Settings { return settings }, func(s engine.Settings) error { settings = s; return nil })
	t.Cleanup(d.Close)
	rec, err := runstate.New(runstate.Info{Mode: "live", Source: "webcam:0", RateFPS: 30, IMU: "udp://127.0.0.1:9"}, 10)
	if err != nil {
		t.Fatal(err)
	}
	rec.SetConfiguredThreshold(24)
	rec.SetRetries(func() uint64 { return 5 })
	temp := 70.0
	rec.ObserveTelemetry(transport.Telemetry{InferenceDuration: 42 * time.Millisecond, CPUTemperatureC: &temp})
	rec.ObserveFrame("visual", 4, &pb.Imu{GyroZ: 0.5}, true)
	rec.ObserveResult(&pb.FrameResult{Detections: []*pb.Detection{{Label: "person"}, {Label: "person"}, {Label: "dog"}}})
	rec.Tick(time.UnixMilli(1000), engine.Stats{Pending: 3}, 4096)
	d.SetRecorder(rec)
	return d, rec
}

// getData decodes the envelope of a successful API call into out.
func getData(t *testing.T, d *Dashboard, path string, out any) {
	t.Helper()
	w := httptest.NewRecorder()
	d.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://localhost"+path, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("%s: status %d: %s", path, w.Code, w.Body)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Fatalf("%s: content type %q", path, ct)
	}
	var env struct {
		Success bool            `json:"success"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil || !env.Success {
		t.Fatalf("%s: envelope %s (%v)", path, w.Body, err)
	}
	if err := json.Unmarshal(env.Data, out); err != nil {
		t.Fatalf("%s: data: %v", path, err)
	}
}

func TestAPIStatsIncludesCountersTelemetryAndLabels(t *testing.T) {
	d, _ := apiDashboard(t)
	var got struct {
		State     string `json:"state"`
		Rejected  uint64 `json:"rejected"`
		Retries   uint64 `json:"retries"`
		HeapBytes uint64 `json:"go_heap_bytes"`
		Threshold struct {
			Configured, Effective float64
			Raised                bool `json:"raised_by_backpressure"`
		} `json:"motion_threshold"`
		Telemetry struct {
			InferenceMS float64  `json:"inference_ms"`
			CPUTemp     *float64 `json:"cpu_temperature_c"`
			GPUTemp     *float64 `json:"gpu_temperature_c"`
		} `json:"telemetry"`
		Motion struct {
			Source string     `json:"source"`
			Gyro   [3]float64 `json:"gyro_radps"`
		} `json:"motion"`
		Labels []runstate.LabelCount `json:"detections_by_label"`
		Sample *runstate.Sample      `json:"sample"`
	}
	getData(t, d, "/api/v1/stats", &got)
	if got.State != stateRunning || got.Rejected != 2 || got.Retries != 5 || got.HeapBytes != 4096 {
		t.Fatalf("counters = %+v", got)
	}
	if got.Threshold.Configured != 24 || got.Threshold.Effective != 30 || !got.Threshold.Raised {
		t.Fatalf("threshold = %+v", got.Threshold)
	}
	if got.Telemetry.InferenceMS != 42 || got.Telemetry.CPUTemp == nil || got.Telemetry.GPUTemp != nil {
		t.Fatalf("telemetry = %+v", got.Telemetry)
	}
	if got.Motion.Source != "imu+visual" || got.Motion.Gyro[2] != 0.5 {
		t.Fatalf("motion = %+v", got.Motion)
	}
	if len(got.Labels) != 2 || got.Labels[0] != (runstate.LabelCount{Label: "person", Count: 2}) {
		t.Fatalf("labels = %+v", got.Labels)
	}
	if got.Sample == nil || got.Sample.QueueDepth != 3 {
		t.Fatalf("sample = %+v", got.Sample)
	}
}

func TestAPIStatusSeparatesLaunchAndRuntimeSettings(t *testing.T) {
	d, _ := apiDashboard(t)
	var got statusPayload
	getData(t, d, "/api/v1/status", &got)
	if got.State != stateRunning || got.Launch == nil || got.Launch.Mode != "live" || got.Launch.RateFPS != 30 {
		t.Fatalf("status = %+v", got)
	}
	if len(got.RuntimeSettings) != 4 || got.Runtime.BatchSize != 2 {
		t.Fatalf("runtime = %+v %v", got.Runtime, got.RuntimeSettings)
	}

	d.Finish(1)
	getData(t, d, "/api/v1/status", &got)
	if got.State != stateFinished {
		t.Fatalf("state after finish = %q", got.State)
	}
}

func TestAPIWithoutRecorderReportsIdleDefaults(t *testing.T) {
	d := uploadDashboard(t)
	t.Cleanup(d.Close)
	d.SetRunner(func(string) error { return nil }, "")
	var stats statsPayload
	getData(t, d, "/api/v1/stats", &stats)
	if stats.State != stateIdle || stats.DetectionsByLabel == nil || stats.Sample != nil {
		t.Fatalf("idle stats = %+v", stats)
	}
	var series timeseriesPayload
	getData(t, d, "/api/v1/timeseries", &series)
	if series.Samples == nil || len(series.Samples) != 0 || series.PeriodMS != 1000 {
		t.Fatalf("idle series = %+v", series)
	}
	var status statusPayload
	getData(t, d, "/api/v1/status", &status)
	if status.Launch != nil {
		t.Fatal("idle status must not report launch settings")
	}
}

func TestAPITimeseriesReturnsHistory(t *testing.T) {
	d, rec := apiDashboard(t)
	rec.Tick(time.UnixMilli(2000), engine.Stats{Pending: 7}, 0)
	var got timeseriesPayload
	getData(t, d, "/api/v1/timeseries", &got)
	if len(got.Samples) != 2 || got.Samples[1].QueueDepth != 7 {
		t.Fatalf("series = %+v", got.Samples)
	}
}

func TestAPIRoutesAreReadOnly(t *testing.T) {
	d, _ := apiDashboard(t)
	for _, path := range []string{"/api/v1/status", "/api/v1/stats", "/api/v1/timeseries", "/api/v1/recordings", "/api/v1/evaluation"} {
		w := httptest.NewRecorder()
		d.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "http://localhost"+path, nil))
		if w.Code != http.StatusMethodNotAllowed {
			t.Errorf("POST %s = %d, want 405", path, w.Code)
		}
	}
}

func TestWriteJSONReportsEncodingFailure(t *testing.T) {
	w := httptest.NewRecorder()
	writeJSON(w, http.StatusOK, envelope{Success: true, Data: math.NaN()})
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), `"success":false`) {
		t.Fatalf("status %d body %q", w.Code, w.Body)
	}
}
