package main

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"
)

// startMetricsServer serves handler at GET /metrics on its own listener, so
// Prometheus can scrape even when the dashboard is disabled. Like --web, a
// non-loopback address requires allowLAN (--web-lan).
// It returns the bound address and a stop function that drains and closes it.
func startMetricsServer(addr string, allowLAN bool, handler http.Handler, logger *slog.Logger) (string, func(), error) {
	listener, err := listenLocal(addr, allowLAN)
	if err != nil {
		return "", nil, fmt.Errorf("metrics listener: %w", err)
	}
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", handler)
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("metrics server stopped", "err", err)
		}
	}()
	bound := listener.Addr().String()
	logger.Info("metrics listening", "url", "http://"+bound+"/metrics")
	stop := func() {
		if err := shutdownServer(server, httpDrainTimeout); err != nil {
			logger.Warn("metrics server shutdown", "err", err)
		}
		<-done
	}
	return bound, stop, nil
}
