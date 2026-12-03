package metrics

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/voixy25/robot-scheduler/internal/engine"
)

func scrape(t *testing.T, m *Metrics) string {
	t.Helper()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	body, err := io.ReadAll(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestMetricsExposeQueueDispatchAndLatency(t *testing.T) {
	m := New()
	m.SetSource(func() engine.Stats {
		return engine.Stats{Pending: 5, PeakPending: 9, InFlight: 2, Submitted: 40, DroppedOverload: 3,
			Completed: 30, LatencyP50MS: 20, LatencyP95MS: 80, LatencyP99MS: 120}
	})
	m.Dispatched(3)
	m.Dispatched(2)
	m.Finished(15*time.Millisecond, false)
	m.Finished(400*time.Millisecond, true)

	body := scrape(t, m)
	for _, want := range []string{
		"robot_scheduler_queue_depth 5",
		"robot_scheduler_queue_peak_depth 9",
		"robot_scheduler_in_flight_frames 2",
		"robot_scheduler_frames_dispatched_total 5",
		"robot_scheduler_batches_dispatched_total 2",
		`robot_scheduler_frames_finished_total{result="completed"} 1`,
		`robot_scheduler_frames_finished_total{result="failed"} 1`,
		"robot_scheduler_frame_latency_seconds_count 2",
		`robot_scheduler_run_frames{outcome="submitted"} 40`,
		`robot_scheduler_run_frames{outcome="dropped_overload"} 3`,
		`robot_scheduler_run_latency_seconds{quantile="0.95"} 0.08`,
		"go_goroutines",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
}

func TestMetricsWithoutSourceReportZeroDepth(t *testing.T) {
	body := scrape(t, New())
	if !strings.Contains(body, "robot_scheduler_queue_depth 0") {
		t.Fatalf("idle scrape lacks zero queue depth:\n%s", body)
	}
}

func TestSetSourceSwapsRuns(t *testing.T) {
	m := New()
	m.SetSource(func() engine.Stats { return engine.Stats{Pending: 7} })
	m.SetSource(func() engine.Stats { return engine.Stats{Pending: 1} })
	if body := scrape(t, m); !strings.Contains(body, "robot_scheduler_queue_depth 1") {
		t.Fatal("scrape did not use the latest source")
	}
}
