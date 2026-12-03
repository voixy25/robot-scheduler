package engine

import (
	"fmt"
	"math"
	"time"
)

// Settings holds the controls that may change while a run is active.
type Settings struct {
	ArtificialDelayMS int     `json:"artificial_delay_ms"`
	MotionThreshold   float64 `json:"motion_threshold"`
	MaxDropIntervalMS int     `json:"max_drop_interval_ms"`
	BatchSize         int     `json:"batch_size"`
}

// Settings returns a consistent snapshot of all runtime controls.
func (e *Engine) Settings() Settings {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.settings
}

// SetSettings atomically replaces runtime controls and wakes a waiting
// dispatcher. Submitted frames and active batches retain their prior decisions.
func (e *Engine) SetSettings(s Settings) error {
	const maxMS = int64(math.MaxInt64) / int64(time.Millisecond)
	if s.ArtificialDelayMS < 0 || int64(s.ArtificialDelayMS) > maxMS {
		return fmt.Errorf("artificial delay must be in [0, %d] milliseconds", maxMS)
	}
	if s.MaxDropIntervalMS < 0 || int64(s.MaxDropIntervalMS) > maxMS {
		return fmt.Errorf("maximum drop interval must be in [0, %d] milliseconds", maxMS)
	}
	if s.MotionThreshold < 0 || math.IsNaN(s.MotionThreshold) || math.IsInf(s.MotionThreshold, 0) {
		return fmt.Errorf("motion threshold must be finite and nonnegative")
	}
	if s.BatchSize < 1 || s.BatchSize > 32 {
		return fmt.Errorf("batch size must be in [1, 32]")
	}
	e.mu.Lock()
	e.settings = s
	e.mu.Unlock()
	e.signalChange()
	return nil
}
