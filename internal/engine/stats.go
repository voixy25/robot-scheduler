package engine

import (
	"log/slog"
	"slices"
	"time"
)

const latencyWindow = 4096

// Stats is a consistent snapshot of frame accounting and recent latency.
type Stats struct {
	Submitted       uint64  `json:"submitted"`
	Dropped         uint64  `json:"dropped"`
	DroppedMotion   uint64  `json:"dropped_motion"`
	Forced          uint64  `json:"forced"`
	DroppedOverload uint64  `json:"dropped_overload"`
	DroppedCanceled uint64  `json:"dropped_canceled"`
	Rejected        uint64  `json:"rejected"`
	Pending         uint64  `json:"pending"`
	PeakPending     uint64  `json:"peak_pending"`
	InFlight        uint64  `json:"in_flight"`
	Completed       uint64  `json:"completed"`
	Failed          uint64  `json:"failed"`
	Detections      uint64  `json:"detections"`
	Batches         uint64  `json:"batches"`
	LatencyP50MS    float64 `json:"latency_p50_ms"`
	LatencyP95MS    float64 `json:"latency_p95_ms"`
	LatencyP99MS    float64 `json:"latency_p99_ms"`
}

// LogValue groups the counters under their JSON names, so slog text and JSON
// handlers both emit one field per counter (for example stats.pending=3).
func (s Stats) LogValue() slog.Value {
	return slog.GroupValue(
		slog.Uint64("submitted", s.Submitted),
		slog.Uint64("dropped", s.Dropped),
		slog.Uint64("dropped_motion", s.DroppedMotion),
		slog.Uint64("forced", s.Forced),
		slog.Uint64("dropped_overload", s.DroppedOverload),
		slog.Uint64("dropped_canceled", s.DroppedCanceled),
		slog.Uint64("rejected", s.Rejected),
		slog.Uint64("pending", s.Pending),
		slog.Uint64("peak_pending", s.PeakPending),
		slog.Uint64("in_flight", s.InFlight),
		slog.Uint64("completed", s.Completed),
		slog.Uint64("failed", s.Failed),
		slog.Uint64("detections", s.Detections),
		slog.Uint64("batches", s.Batches),
		slog.Float64("latency_p50_ms", s.LatencyP50MS),
		slog.Float64("latency_p95_ms", s.LatencyP95MS),
		slog.Float64("latency_p99_ms", s.LatencyP99MS),
	)
}

type latencySamples struct {
	values [latencyWindow]time.Duration
	next   int
	count  int
}

func (s *latencySamples) add(value time.Duration) {
	s.values[s.next] = value
	s.next = (s.next + 1) % latencyWindow
	s.count = min(s.count+1, latencyWindow)
}

// Stats returns the most recent latency percentiles over up to 4096 frames
// whose inference calls finished, including failed calls.
func (e *Engine) Stats() Stats {
	e.mu.Lock()
	stats := e.stats
	latencies := slices.Clone(e.latencies.values[:e.latencies.count])
	e.mu.Unlock()

	slices.Sort(latencies)
	stats.LatencyP50MS = percentileMS(latencies, 50)
	stats.LatencyP95MS = percentileMS(latencies, 95)
	stats.LatencyP99MS = percentileMS(latencies, 99)
	return stats
}

func percentileMS(sorted []time.Duration, percent int) float64 {
	if len(sorted) == 0 {
		return 0
	}
	rank := (len(sorted)*percent + 99) / 100
	return float64(sorted[rank-1]) / float64(time.Millisecond)
}
