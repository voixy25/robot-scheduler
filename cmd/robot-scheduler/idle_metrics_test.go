package main

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/voixy25/robot-scheduler/internal/engine"
	"github.com/voixy25/robot-scheduler/internal/metrics"
)

func TestIdleMetricsReportConfiguredMotionThreshold(t *testing.T) {
	m := metrics.New()
	h := &hub{metrics: m, settings: engine.Settings{MotionThreshold: 4.5}}
	h.observeIdleSettings()
	response := httptest.NewRecorder()
	m.Handler().ServeHTTP(response, httptest.NewRequest("GET", "/metrics", nil))
	if !strings.Contains(response.Body.String(), "robot_scheduler_motion_threshold 4.5") {
		t.Fatalf("missing idle threshold: %s", response.Body.String())
	}
}
