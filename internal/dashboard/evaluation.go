package dashboard

import (
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// maxEvaluationBytes caps served and parsed evaluation artifacts.
const maxEvaluationBytes = 16 << 20

// evaluationFiles is the complete set of servable artifacts. Requests name a
// key, never a path, so nothing outside these two files can be reached.
var evaluationFiles = []struct{ name, contentType string }{
	{"results.svg", "image/svg+xml"},
	{"results.csv", "text/csv; charset=utf-8"},
}

// svgPolicy keeps a served SVG inert even when opened directly: no scripts,
// no network, sandboxed. The page itself shows it through <img>.
const svgPolicy = "default-src 'none'; style-src 'unsafe-inline'; img-src data:; sandbox"

var errNoEvaluation = errors.New("evaluation artifact not available")

// EnableEvaluation serves robot-eval output (results.csv, results.svg) from
// dir. The folder may not exist yet; files appear once robot-eval writes them.
func (d *Dashboard) EnableEvaluation(dir string) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("evaluation folder %q: %w", dir, err)
	}
	d.evaluationDir = abs
	return nil
}

func evaluationType(name string) (string, bool) {
	for _, f := range evaluationFiles {
		if f.name == name {
			return f.contentType, true
		}
	}
	return "", false
}

// openEvaluation opens a known artifact through os.Root, which refuses any
// path, symlink included, that resolves outside the evaluation folder.
func (d *Dashboard) openEvaluation(name string) (*os.File, os.FileInfo, error) {
	if _, ok := evaluationType(name); !ok || d.evaluationDir == "" {
		return nil, nil, errNoEvaluation
	}
	root, err := os.OpenRoot(d.evaluationDir)
	if err != nil {
		return nil, nil, errNoEvaluation
	}
	defer root.Close()
	f, err := root.Open(name)
	if err != nil {
		return nil, nil, errNoEvaluation
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxEvaluationBytes {
		f.Close()
		return nil, nil, errNoEvaluation
	}
	return f, info, nil
}

func (d *Dashboard) evaluationFile(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	f, info, err := d.openEvaluation(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	contentType, _ := evaluationType(name)
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("Cache-Control", "no-cache")
	if filepath.Ext(name) == ".svg" {
		h.Set("Content-Security-Policy", svgPolicy)
	} else {
		h.Set("Content-Disposition", `attachment; filename="`+name+`"`)
	}
	http.ServeContent(w, r, name, info.ModTime(), f)
}

type evaluationArtifact struct {
	Name        string    `json:"name"`
	URL         string    `json:"url"`
	ContentType string    `json:"content_type"`
	Available   bool      `json:"available"`
	SizeBytes   int64     `json:"size_bytes,omitempty"`
	Modified    time.Time `json:"modified,omitzero"`
}

// evaluationSummary reduces results.csv (time_seconds,fifo_iou,adaptive_iou).
type evaluationSummary struct {
	Rows            int     `json:"rows"`
	DurationSeconds float64 `json:"duration_seconds"`
	MeanFIFOIoU     float64 `json:"mean_fifo_iou"`
	MeanAdaptiveIoU float64 `json:"mean_adaptive_iou"`
}

type evaluationView struct {
	Available bool                 `json:"available"`
	Files     []evaluationArtifact `json:"files"`
	Summary   *evaluationSummary   `json:"summary"`
}

func (d *Dashboard) evaluation() evaluationView {
	view := evaluationView{Files: make([]evaluationArtifact, 0, len(evaluationFiles))}
	for _, spec := range evaluationFiles {
		a := evaluationArtifact{Name: spec.name, URL: "/evaluation/" + spec.name, ContentType: spec.contentType}
		if f, info, err := d.openEvaluation(spec.name); err == nil {
			a.Available, a.SizeBytes, a.Modified = true, info.Size(), info.ModTime()
			view.Available = true
			if spec.name == "results.csv" {
				view.Summary = summarizeEvaluation(f)
			}
			f.Close()
		}
		view.Files = append(view.Files, a)
	}
	return view
}

// summarizeEvaluation returns nil unless the CSV has the robot-eval header.
// Rows that fail to parse are skipped rather than failing the whole summary.
func summarizeEvaluation(r io.Reader) *evaluationSummary {
	reader := csv.NewReader(io.LimitReader(r, maxEvaluationBytes))
	reader.FieldsPerRecord = 3
	header, err := reader.Read()
	if err != nil || header[0] != "time_seconds" || header[1] != "fifo_iou" || header[2] != "adaptive_iou" {
		return nil
	}
	var s evaluationSummary
	var fifo, adaptive float64
	for {
		row, err := reader.Read()
		var parseErr *csv.ParseError
		if errors.As(err, &parseErr) {
			continue // malformed row: skip it, keep reading
		}
		if err != nil {
			break // io.EOF or a read error
		}
		values, ok := parseFloats(row)
		if !ok {
			continue
		}
		s.Rows++
		s.DurationSeconds = max(s.DurationSeconds, values[0])
		fifo += values[1]
		adaptive += values[2]
	}
	if s.Rows > 0 {
		s.MeanFIFOIoU, s.MeanAdaptiveIoU = fifo/float64(s.Rows), adaptive/float64(s.Rows)
	}
	// Huge values can overflow the sums; an Inf mean cannot be encoded.
	for _, v := range []float64{s.DurationSeconds, s.MeanFIFOIoU, s.MeanAdaptiveIoU} {
		if math.IsInf(v, 0) || math.IsNaN(v) {
			return nil
		}
	}
	return &s
}

func parseFloats(row []string) ([3]float64, bool) {
	var out [3]float64
	for i, field := range row {
		v, err := strconv.ParseFloat(field, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return out, false
		}
		out[i] = v
	}
	return out, true
}
