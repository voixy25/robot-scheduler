package engine

import "math"

// RaiseMotionThreshold atomically increases the motion gate while preserving
// concurrent updates to other settings. Existing values above max are retained.
func (e *Engine) RaiseMotionThreshold(increment, max float64) {
	if increment <= 0 || max < 0 || math.IsNaN(increment) || math.IsInf(increment, 0) || math.IsNaN(max) || math.IsInf(max, 0) {
		return
	}
	e.mu.Lock()
	if e.settings.MotionThreshold < max {
		e.settings.MotionThreshold = math.Min(max, e.settings.MotionThreshold+increment)
	}
	e.mu.Unlock()
}
