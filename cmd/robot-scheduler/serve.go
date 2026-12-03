package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
	"github.com/voixy25/robot-scheduler/internal/dashboard"
	"github.com/voixy25/robot-scheduler/internal/engine"
	"github.com/voixy25/robot-scheduler/internal/metrics"
	"github.com/voixy25/robot-scheduler/internal/transport"
)

// hub keeps one dashboard address alive across many runs. Each run gets a
// fresh engine and dashboard; the hub swaps which one answers requests.
type hub struct {
	ctx         context.Context
	o           options
	client      *transport.Client
	logger      *slog.Logger
	metrics     *metrics.Metrics     // nil unless --metrics is set
	uploadPanel *dashboard.Dashboard // keeps one upload slot across run changes

	startMu  sync.Mutex // serialises run replacement
	closed   bool       // set under startMu once shutdown begins
	mu       sync.Mutex
	current  *dashboard.Dashboard
	settings engine.Settings
	cancel   context.CancelFunc
	done     chan struct{}
}

func (h *hub) observeIdleSettings() {
	if h.metrics != nil {
		h.metrics.SetSettingsSource(func() engine.Settings {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.settings
		})
	}
}

func (h *hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && r.URL.Path == "/uploads" {
		h.uploadPanel.ServeHTTP(w, r)
		return
	}
	h.mu.Lock()
	d := h.current
	h.mu.Unlock()
	d.ServeHTTP(w, r)
}

func (h *hub) configure(d *dashboard.Dashboard, label string) error {
	if h.o.webLAN {
		d.AllowLAN()
	}
	if err := d.EnableUploads(h.o.uploads, os.Args[0]); err != nil {
		return err
	}
	d.SetRunner(h.start, label)
	return nil
}

func (h *hub) idle() (*dashboard.Dashboard, error) {
	d := dashboard.New(func() engine.Stats { return engine.Stats{} },
		func() engine.Settings { h.mu.Lock(); defer h.mu.Unlock(); return h.settings },
		func(s engine.Settings) error { h.mu.Lock(); defer h.mu.Unlock(); h.settings = s; return nil })
	return d, h.configure(d, "")
}

// start cancels any run in progress and begins scheduling the recording at path.
func (h *hub) start(path string) error {
	h.startMu.Lock()
	defer h.startMu.Unlock()
	if h.closed {
		return errors.New("server is shutting down")
	}
	h.stopRun()

	var panel *dashboard.Dashboard
	var e *engine.Engine
	infer := func(ctx context.Context, frames []*pb.Frame) (int, error) {
		return inferWithFeedback(ctx, h.client, frames, panel.Observe, e, h.o)
	}
	cfg := h.o.engine
	h.mu.Lock()
	settings := h.settings
	h.mu.Unlock()
	cfg.BatchSize = settings.BatchSize
	var err error
	e, err = engine.New(cfg, infer)
	if err != nil {
		return err
	}
	if err := e.SetSettings(settings); err != nil {
		return err
	}
	update := func(s engine.Settings) error {
		if err := e.SetSettings(s); err != nil {
			return err
		}
		h.mu.Lock()
		h.settings = s
		h.mu.Unlock()
		return nil
	}
	panel = dashboard.New(e.Stats, e.Settings, update)
	if err := h.configure(panel, filepath.Base(path)); err != nil {
		return err
	}
	if err := panel.EnablePlayback(); err != nil {
		return err
	}
	if h.metrics != nil {
		h.metrics.SetSource(e.Stats)
		h.metrics.SetSettingsSource(e.Settings)
	}
	ctx, cancel := context.WithCancel(h.ctx)
	done := make(chan struct{})
	h.mu.Lock()
	old := h.current
	h.current, h.cancel, h.done = panel, cancel, done
	h.mu.Unlock()
	old.Close()
	go h.runFile(ctx, done, path, e, panel)
	return nil
}

// close refuses new runs and stops the current one. A request that was already
// inside start finishes first, because both hold startMu.
func (h *hub) close() {
	h.startMu.Lock()
	defer h.startMu.Unlock()
	h.closed = true
	h.stopRun()
}

func (h *hub) stopRun() {
	h.mu.Lock()
	cancel, done := h.cancel, h.done
	h.cancel, h.done = nil, nil
	h.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}

func (h *hub) runFile(ctx context.Context, done chan struct{}, path string, e *engine.Engine, panel *dashboard.Dashboard) {
	defer close(done)
	o := h.o
	o.mode, o.camera, o.frames, o.record = "live", "file:"+path, 0, ""
	name := filepath.Base(path)
	input, err := o.openSource()
	if err != nil {
		h.logger.Error("run failed to start", "file", name, "err", err)
		panel.Finish(0)
		return
	}
	start := time.Now()
	engineDone := make(chan struct{})
	go func() { defer close(engineDone); e.Run(ctx) }()
	err = errors.Join(capture(ctx, input, o, e, panel), input.Close())
	e.Close()
	<-engineDone
	panel.Finish(time.Since(start).Seconds())
	if err != nil && ctx.Err() == nil {
		h.logger.Error("run failed", "file", name, "err", err)
	}
	h.logger.Info("run finished", "file", name, "canceled", ctx.Err() != nil, "stats", e.Stats())
}

// serve runs the dashboard until ctx ends, starting runs on demand from uploaded recordings.
func serve(ctx context.Context, o options, client *transport.Client, stderr io.Writer,
	logger *slog.Logger, observer *metrics.Metrics) int {
	if o.web == "" || o.uploads == "" {
		fmt.Fprintln(stderr, "--serve requires --web and --uploads")
		return 2
	}
	listener, scheme, err := openDashboardListener(o)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	h := &hub{ctx: ctx, o: o, client: client, logger: logger, metrics: observer, settings: o.settings}
	h.observeIdleSettings()
	if h.current, err = h.idle(); err != nil {
		listener.Close()
		fmt.Fprintln(stderr, err)
		return 1
	}
	h.uploadPanel = h.current
	server := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second}
	errs := make(chan error, 1)
	go func() { errs <- server.Serve(listener) }()
	printDashboardURLs(stderr, o, listener, scheme)
	fmt.Fprintln(stderr, "Serving. Upload recordings and start runs from the dashboard. Press Ctrl-C to stop.")
	select {
	case <-ctx.Done():
	case err = <-errs:
		logger.Error("dashboard stopped", "err", err)
	}
	// Refuse new runs and stop the current one, then end the camera feeds so
	// streaming viewers disconnect; the drain then only waits for short requests.
	h.close()
	h.mu.Lock()
	h.current.Close()
	h.mu.Unlock()
	if shutdownErr := shutdownServer(server, httpDrainTimeout); shutdownErr != nil {
		logger.Warn("dashboard shutdown", "err", shutdownErr)
	}
	if err != nil {
		return 1
	}
	return 0
}
