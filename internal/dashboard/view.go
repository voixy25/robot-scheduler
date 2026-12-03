package dashboard

import (
	"fmt"
	"html/template"
	"strconv"
	"strings"

	"github.com/voixy25/robot-scheduler/internal/engine"
	"github.com/voixy25/robot-scheduler/internal/runstate"
)

// templateFuncs format values exactly as assets/live.js does, so the first
// server render and later live updates look the same.
var templateFuncs = template.FuncMap{
	// opt formats an optional sensor reading; nil means unavailable.
	"opt": func(v *float64, format string) string {
		if v == nil {
			return "n/a"
		}
		return fmt.Sprintf(format, *v)
	},
	// pct formats an optional 0..1 ratio as a whole percentage.
	"pct": func(v *float64) string {
		if v == nil {
			return "n/a"
		}
		return fmt.Sprintf("%.0f%%", *v*100)
	},
	"mib": func(b uint64) string { return fmt.Sprintf("%.1f MiB", float64(b)/(1<<20)) },
	// vec formats an x, y, z reading, or a dash when no IMU data arrived.
	"vec": func(v [3]float64, ok bool) string {
		if !ok {
			return "—"
		}
		return fmt.Sprintf("%.2f, %.2f, %.2f", v[0], v[1], v[2])
	},
	// topCount is the largest label count; labels arrive sorted, but do not rely on it.
	"topCount": func(labels []runstate.LabelCount) uint64 {
		var top uint64
		for _, l := range labels {
			top = max(top, l.Count)
		}
		return top
	},
	// share is count as a percentage of top, for the label bars' --share.
	"share": func(count, top uint64) string {
		if top == 0 {
			return "0.0"
		}
		return fmt.Sprintf("%.1f", float64(count)*100/float64(top))
	},
	"sensorGaps": sensorGaps,
	"imuActive":  imuActive,
	"limit": func(n int) string {
		if n == 0 {
			return "unlimited"
		}
		return strconv.Itoa(n)
	},
}

// KPI accent thresholds. stats.html writes them into data-warn/data-bad so
// live.js applies the same tones as the server render.
const (
	p95WarnMS       = 250.0
	p95BadMS        = 1000.0
	overloadWarnPct = 5.0
	overloadBadPct  = 20.0
)

// kpiLimits exposes the accent thresholds to stats.html.
type kpiLimits struct{ P95WarnMS, P95BadMS, OverloadWarnPct, OverloadBadPct float64 }

var defaultKPILimits = kpiLimits{p95WarnMS, p95BadMS, overloadWarnPct, overloadBadPct}

// tone names the accent for value: "" (normal), "warn" or "bad".
func tone(value, warn, bad float64) string {
	switch {
	case value >= bad:
		return "bad"
	case value >= warn:
		return "warn"
	}
	return ""
}

// sensorGaps lists the optional telemetry readings that never arrived.
func sensorGaps(t runstate.Telemetry) string {
	var missing []string
	for _, s := range []struct {
		name string
		v    *float64
	}{{"CPU temp", t.CPUTemperatureC}, {"GPU temp", t.GPUTemperatureC}, {"CPU load", t.CPULoad}, {"GPU load", t.GPULoad}} {
		if s.v == nil {
			missing = append(missing, s.name)
		}
	}
	if len(missing) == 0 {
		return ""
	}
	return strings.Join(missing, ", ") + " unavailable"
}

// imuActive reports a real IMU stream: video uploads carry zeroed IMU frames
// but derive motion visually, so has_imu alone would show 0.00 readings.
func imuActive(m runstate.Motion) bool {
	return m.HasIMU && strings.Contains(m.Source, "imu")
}

// statsView is the data of stats.html.
type statsView struct {
	metricsView
	Threshold thresholdView
	Run       runstate.Snapshot
	Limits    kpiLimits
}

func percentOf(part, whole uint64) float64 {
	if whole == 0 {
		return 0
	}
	return float64(part) * 100 / float64(whole)
}

// DropRatePct is every dropped frame as a share of submitted frames.
func (v statsView) DropRatePct() float64 { return percentOf(v.Dropped, v.Submitted) }

// OverloadRatePct is the overload share of submitted frames, which drives the drop KPI accent.
func (v statsView) OverloadRatePct() float64 { return percentOf(v.DroppedOverload, v.Submitted) }

// P95Tone and DropTone are the KPI accents for the first server render.
func (v statsView) P95Tone() string { return tone(v.LatencyP95MS, p95WarnMS, p95BadMS) }

func (v statsView) DropTone() string {
	return tone(v.OverloadRatePct(), overloadWarnPct, overloadBadPct)
}

func (d *Dashboard) statsView(m metricsView) statsView {
	v := statsView{metricsView: m, Threshold: d.threshold(), Limits: defaultKPILimits}
	if d.rec != nil {
		v.Run = d.rec.Snapshot()
	}
	return v
}

// pageData is the data of page.html.
type pageData struct {
	Controls engine.Settings
	Metrics  metricsView
	Stats    statsView
	State    string
	Capture  bool
	// PlaybackView is the session player mode: capture, detections or kept.
	PlaybackView string
	ShowFrame    bool
	FrameCount   int
	Library      bool
	CanRun       bool
	Uploads      bool
	Recordings   []recording
	RunLabel     string
	Idle         bool
	HasRun       bool
	Run          runstate.Info
	Threshold    thresholdView
	Evaluation   evaluationView
	EvalSVG      evaluationArtifact
	EvalCSV      evaluationArtifact
}

func (d *Dashboard) pageData(metrics metricsView) pageData {
	recordings := d.recordings()
	p := pageData{
		Controls: d.settings(), Metrics: metrics, Stats: d.statsView(metrics), State: d.state(metrics.Finished),
		Library: d.runner != nil || len(recordings) > 0, CanRun: d.runner != nil, Uploads: d.uploadDir != "",
		Recordings: recordings, RunLabel: d.runLabel, Idle: d.runner != nil && d.runLabel == "",
		Threshold: d.threshold(), Evaluation: d.evaluation(),
	}
	// The form shows the user's threshold; backpressure's raise is shown beside it.
	p.Controls.MotionThreshold = p.Threshold.Configured
	if d.rec != nil {
		p.HasRun, p.Run = true, d.rec.Info()
	}
	for _, f := range p.Evaluation.Files {
		switch f.Name {
		case "results.svg":
			p.EvalSVG = f
		case "results.csv":
			p.EvalCSV = f
		}
	}
	return p
}
