package engine

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"testing"
)

func TestStatsLogValueIsStructured(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	logger.Info("run finished", "stats", Stats{Submitted: 10, Pending: 2, Completed: 7, Dropped: 1, LatencyP95MS: 12.5})

	var record struct {
		Stats map[string]float64 `json:"stats"`
	}
	if err := json.Unmarshal(buf.Bytes(), &record); err != nil {
		t.Fatalf("decode %q: %v", buf.String(), err)
	}
	want := map[string]float64{"submitted": 10, "pending": 2, "completed": 7, "dropped": 1, "latency_p95_ms": 12.5}
	for key, value := range want {
		if got, ok := record.Stats[key]; !ok || got != value {
			t.Errorf("stats.%s = %v (present %t), want %v", key, got, ok, value)
		}
	}
}

func TestStatsLogValueInTextLogs(t *testing.T) {
	var buf bytes.Buffer
	slog.New(slog.NewTextHandler(&buf, nil)).Info("run finished",
		"stats", Stats{Submitted: 10, Pending: 2, DroppedOverload: 3, LatencyP99MS: 40})
	for _, want := range []string{"stats.submitted=10", "stats.pending=2", "stats.dropped_overload=3", "stats.latency_p99_ms=40"} {
		if !bytes.Contains(buf.Bytes(), []byte(want)) {
			t.Errorf("missing %q in %s", want, buf.String())
		}
	}
}
