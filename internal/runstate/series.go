package runstate

import (
	"context"
	"runtime"
	"time"

	"github.com/voixy25/robot-scheduler/internal/engine"
)

// DefaultCapacity keeps five minutes of history at one sample per second.
const DefaultCapacity = 300

// Sample is one point of the dashboard time series.
type Sample struct {
	UnixMS       int64    `json:"t"`
	QueueDepth   uint64   `json:"queue_depth"`
	InFlight     uint64   `json:"in_flight"`
	LatencyP50MS float64  `json:"latency_p50_ms"`
	LatencyP95MS float64  `json:"latency_p95_ms"`
	BatchSize    float64  `json:"batch_size"`   // mean frames per batch in the interval; 0 if none
	InferenceMS  *float64 `json:"inference_ms"` // mean detector time in the interval; null if none
}

// interval accumulates per-interval values between two samples.
type interval struct {
	frames, batches uint64
	inferenceSum    float64
	inferenceCount  uint64
}

// ring is a fixed-capacity circular buffer of samples.
type ring struct {
	items []Sample
	next  int
	full  bool
}

func newRing(capacity int) ring { return ring{items: make([]Sample, capacity)} }

func (b *ring) push(s Sample) {
	b.items[b.next] = s
	b.next = (b.next + 1) % len(b.items)
	if b.next == 0 {
		b.full = true
	}
}

// ordered returns the samples oldest first, as a new slice.
func (b *ring) ordered() []Sample {
	if !b.full {
		return append([]Sample(nil), b.items[:b.next]...)
	}
	out := make([]Sample, 0, len(b.items))
	out = append(out, b.items[b.next:]...)
	return append(out, b.items[:b.next]...)
}

// Tick closes the current interval and appends one sample.
func (r *Recorder) Tick(now time.Time, stats engine.Stats, heapBytes uint64) Sample {
	r.mu.Lock()
	defer r.mu.Unlock()
	w := r.window
	r.window = interval{}
	s := Sample{UnixMS: now.UnixMilli(), QueueDepth: stats.Pending, InFlight: stats.InFlight,
		LatencyP50MS: stats.LatencyP50MS, LatencyP95MS: stats.LatencyP95MS}
	if w.batches > 0 {
		s.BatchSize = float64(w.frames) / float64(w.batches)
	}
	if w.inferenceCount > 0 {
		mean := w.inferenceSum / float64(w.inferenceCount)
		s.InferenceMS = &mean
	}
	r.heapBytes = heapBytes
	r.series.push(s)
	return copySample(s)
}

// Series returns the retained samples, oldest first.
func (r *Recorder) Series() []Sample {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.series.ordered()
	for i := range out {
		out[i] = copySample(out[i])
	}
	return out
}

// Latest returns the newest sample, if any.
func (r *Recorder) Latest() (Sample, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.series.full && r.series.next == 0 {
		return Sample{}, false
	}
	i := (r.series.next - 1 + len(r.series.items)) % len(r.series.items)
	return copySample(r.series.items[i]), true
}

// Run samples stats every period until ctx ends, then takes one final sample
// so the series and heap size cover the end of the run.
func (r *Recorder) Run(ctx context.Context, stats func() engine.Stats, period time.Duration) {
	ticker := time.NewTicker(period)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			r.Tick(time.Now(), stats(), heapBytes())
			return
		case now := <-ticker.C:
			r.Tick(now, stats(), heapBytes())
		}
	}
}

// heapBytes reads the Go heap size. ReadMemStats briefly stops the world,
// which is acceptable at one call per second.
func heapBytes() uint64 {
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	return mem.HeapAlloc
}

func copySample(s Sample) Sample {
	s.InferenceMS = copyFloat(s.InferenceMS)
	return s
}
