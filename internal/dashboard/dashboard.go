// Package dashboard serves the scheduler's local controls, metrics and camera streams.
package dashboard

import (
	"embed"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/voixy25/robot-scheduler/internal/engine"
	"github.com/voixy25/robot-scheduler/internal/runstate"
)

//go:embed assets/*
var assets embed.FS

var pages = template.Must(template.New("dashboard").Funcs(templateFuncs).ParseFS(assets, "assets/*.html"))

type Dashboard struct {
	stats       func() engine.Stats
	settings    func() engine.Settings
	update      func(engine.Settings) error
	mux         *http.ServeMux
	captured    feed
	inferred    feed
	playback    *playback
	playbackErr error
	allowLAN    bool
	uploadDir   string
	uploadMu    sync.Mutex
	binary      string
	runner      Runner
	runLabel    string

	rec           *runstate.Recorder // nil while the --serve hub is idle
	evaluationDir string
	sessionDirs   []string
	recordSession string
	eventPeriod   time.Duration
	streams       atomic.Int32
	closing       chan struct{} // closed by Close: ends event streams
	closeOnce     sync.Once
	finished      chan struct{} // closed by Finish: wakes event streams

	mu                          sync.Mutex
	final                       *metricsView
	lastAt                      time.Time
	lastCaptured, lastCompleted uint64
	inputFPS, outputFPS         float64
}

func New(stats func() engine.Stats, settings func() engine.Settings, update func(engine.Settings) error) *Dashboard {
	d := &Dashboard{stats: stats, settings: settings, update: update, mux: http.NewServeMux(),
		captured: newFeed(), inferred: newFeed(), lastAt: time.Now(),
		eventPeriod: defaultEventPeriod, closing: make(chan struct{}), finished: make(chan struct{})}
	d.mux.HandleFunc("GET /{$}", d.page)
	d.mux.HandleFunc("GET /stats", d.metrics)
	d.mux.HandleFunc("POST /controls", d.controls)
	d.mux.HandleFunc("GET /stream.mjpg", d.inferred.stream)
	d.mux.HandleFunc("GET /capture.mjpg", d.captured.stream)
	d.mux.HandleFunc("GET /playback.mjpg", d.playbackStream)
	d.mux.HandleFunc("GET /playback/frames/{index}", d.playbackFrame)
	d.mux.HandleFunc("GET /playback/timeline", d.playbackTimeline)
	d.mux.HandleFunc("GET /record", d.recordPage)
	d.mux.HandleFunc("POST /uploads", d.upload)
	d.mux.HandleFunc("POST /runs", d.startRun)
	d.mux.Handle("GET /assets/", http.FileServerFS(assets))
	d.registerAPI()
	return d
}

func (d *Dashboard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host := r.URL.Hostname()
	if host == "" {
		host = (&url.URL{Host: r.Host}).Hostname()
	}
	if !d.hostAllowed(host) {
		http.Error(w, "Loopback host required (start with --web-lan for phone access by IP)", http.StatusForbidden)
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; media-src 'self' blob:; frame-ancestors 'none'; form-action 'self'; base-uri 'none'")
	d.mux.ServeHTTP(w, r)
}

func (d *Dashboard) page(w http.ResponseWriter, r *http.Request) {
	metrics := d.snapshot()
	capture := r.URL.Query().Get("view") == "capture"
	feed := &d.inferred
	if capture {
		feed = &d.captured
	}
	latest, _, _ := feed.state()
	data := d.pageData(metrics)
	data.Capture, data.ShowFrame = capture, !metrics.Finished || latest != nil
	data.PlaybackView = playbackView(r.URL.Query().Get("view"))
	if metrics.Finished && d.playback != nil && d.PlaybackError() == nil {
		data.FrameCount = d.playback.count()
	}
	render(w, "page.html", data)
}

// playbackView maps the ?view= query to a session player mode.
func playbackView(query string) string {
	switch query {
	case "capture", "kept":
		return query
	default:
		return "detections"
	}
}

type metricsView struct {
	engine.Stats
	InputFPS, OutputFPS float64
	Finished            bool
}

func (d *Dashboard) snapshot() metricsView {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.final != nil {
		return *d.final
	}
	s := d.stats()
	now := time.Now()
	if elapsed := now.Sub(d.lastAt); elapsed >= 500*time.Millisecond {
		d.inputFPS = float64(s.Submitted-d.lastCaptured) / elapsed.Seconds()
		d.outputFPS = float64(s.Completed-d.lastCompleted) / elapsed.Seconds()
		d.lastAt, d.lastCaptured, d.lastCompleted = now, s.Submitted, s.Completed
	}
	return metricsView{Stats: s, InputFPS: d.inputFPS, OutputFPS: d.outputFPS}
}

// Finish retains the last images and average throughput for the completed run.
// Existing browser tabs switch to the same final view as new visitors.
func (d *Dashboard) Finish(elapsed float64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.final != nil {
		return
	}
	s := d.stats()
	view := metricsView{Stats: s, Finished: true}
	if elapsed > 0 {
		view.InputFPS = float64(s.Submitted) / elapsed
		view.OutputFPS = float64(s.Completed) / elapsed
	}
	if d.playback != nil {
		d.playback.finish()
	}
	d.captured.close()
	d.inferred.close()
	d.final = &view
	close(d.finished)
}

func (d *Dashboard) metrics(w http.ResponseWriter, r *http.Request) {
	view := d.snapshot()
	if view.Finished && r.Header.Get("HX-Request") == "true" {
		w.Header().Set("HX-Refresh", "true")
	}
	render(w, "stats.html", d.statsView(view))
}

func render(w http.ResponseWriter, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := pages.ExecuteTemplate(w, name, data); err != nil {
		return // Client disconnected during a streamed response.
	}
}

func (d *Dashboard) controls(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" || !sameOrigin(r) {
		http.Error(w, "Same-origin request required", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form", http.StatusBadRequest)
		return
	}
	delay, errDelay := strconv.Atoi(r.PostForm.Get("artificial_delay_ms"))
	threshold, errThreshold := strconv.ParseFloat(r.PostForm.Get("motion_threshold"), 64)
	interval, errInterval := strconv.Atoi(r.PostForm.Get("max_drop_interval_ms"))
	batch, errBatch := strconv.Atoi(r.PostForm.Get("batch_size"))
	if errDelay != nil || errThreshold != nil || errInterval != nil || errBatch != nil {
		http.Error(w, "Enter a number for each control.", http.StatusBadRequest)
		return
	}
	d.mu.Lock()
	finished := d.final != nil
	var err error
	if !finished {
		err = d.update(engine.Settings{ArtificialDelayMS: delay, MotionThreshold: threshold,
			MaxDropIntervalMS: interval, BatchSize: batch})
	}
	d.mu.Unlock()
	if finished {
		http.Error(w, "Run complete.", http.StatusConflict)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprint(w, "Settings applied.")
}

func sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true // Local tools may omit Origin.
	}
	u, err := url.Parse(origin)
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return err == nil && u.Scheme == scheme && u.Host == r.Host
}

// EnablePlayback retains the session for browser playback. Call before starting the HTTP server or capture.
func (d *Dashboard) EnablePlayback() error {
	if d.playback != nil {
		return nil
	}
	var err error
	d.playback, err = newPlayback()
	return err
}

func (d *Dashboard) PlaybackError() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.playbackErr
}

func (d *Dashboard) playbackStream(w http.ResponseWriter, r *http.Request) {
	if d.playback == nil || !d.playback.available() {
		http.NotFound(w, r)
		return
	}
	d.playback.stream(w, r, r.URL.Query().Get("view") == "capture")
}

func (d *Dashboard) playbackFrame(w http.ResponseWriter, r *http.Request) {
	index, err := strconv.Atoi(r.PathValue("index"))
	if err != nil || d.playback == nil || !d.playback.available() || index < 0 || index >= d.playback.count() {
		http.NotFound(w, r)
		return
	}
	d.playback.serveFrame(w, r, index, r.URL.Query().Get("view") == "capture")
}

func (d *Dashboard) playbackTimeline(w http.ResponseWriter, r *http.Request) {
	if d.playback == nil || !d.playback.available() {
		http.NotFound(w, r)
		return
	}
	d.playback.serveTimeline(w)
}

// Close wakes all stream handlers, including those waiting for their first
// frame, and ends live event streams so clients reconnect to the next run.
func (d *Dashboard) Close() {
	d.closeOnce.Do(func() { close(d.closing) })
	if d.playback != nil {
		d.playback.close()
	}
	d.captured.close()
	d.inferred.close()
}
