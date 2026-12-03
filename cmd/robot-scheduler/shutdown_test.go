package main

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

var discardLogger = slog.New(slog.NewTextHandler(io.Discard, nil))

func TestWatchShutdown(t *testing.T) {
	const grace = 1500 * time.Millisecond
	for _, test := range []struct {
		name        string
		signal      bool
		repeats     []time.Duration // delays after the first signal for further signals
		finishAfter time.Duration   // negative: run never finishes
		wantExit    int             // -1: no forced exit
		maxElapsed  time.Duration
	}{
		{"normal exit", false, nil, 0, -1, time.Second},
		{"signal then prompt cleanup", true, nil, 10 * time.Millisecond, -1, time.Second},
		{"process-group echo is absorbed", true, []time.Duration{0, 20 * time.Millisecond}, 700 * time.Millisecond, -1, time.Second},
		{"second signal forces exit", true, []time.Duration{0, signalEcho + 100*time.Millisecond}, -1, 143, time.Second},
		{"stuck cleanup hits grace", true, []time.Duration{0}, -1, exitInterrupted, grace + time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			finished := make(chan struct{})
			signals := make(chan os.Signal, 4)
			var exitCode atomic.Int32
			exitCode.Store(-1)
			watched := make(chan struct{})
			start := time.Now()
			go func() {
				defer close(watched)
				watchShutdown(ctx, finished, signals, grace, discardLogger,
					func(code int) { exitCode.Store(int32(code)) })
			}()
			if test.signal {
				cancel()
			}
			go func() {
				for _, delay := range test.repeats {
					time.Sleep(delay - time.Since(start))
					signals <- syscall.SIGTERM
				}
			}()
			if test.finishAfter >= 0 {
				time.Sleep(test.finishAfter)
				close(finished)
			}
			select {
			case <-watched:
			case <-time.After(grace + 2*time.Second):
				t.Fatal("watchShutdown did not return")
			}
			if got := int(exitCode.Load()); got != test.wantExit {
				t.Errorf("exit code %d, want %d", got, test.wantExit)
			}
			if elapsed := time.Since(start); elapsed > test.maxElapsed {
				t.Errorf("took %v, want at most %v", elapsed, test.maxElapsed)
			}
		})
	}
}

func startTestServer(t *testing.T, handler http.Handler) (*http.Server, string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: time.Second}
	go server.Serve(listener)
	return server, "http://" + listener.Addr().String()
}

func TestShutdownServerLetsActiveRequestFinish(t *testing.T) {
	entered := make(chan struct{})
	server, url := startTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		time.Sleep(100 * time.Millisecond)
		io.WriteString(w, "done")
	}))
	result := make(chan string, 1)
	go func() {
		resp, err := http.Get(url)
		if err != nil {
			result <- err.Error()
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		result <- string(body)
	}()
	<-entered
	if err := shutdownServer(server, 2*time.Second); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if got := <-result; got != "done" {
		t.Fatalf("in-flight request got %q", got)
	}
}

func TestShutdownServerForcesStuckRequests(t *testing.T) {
	entered := make(chan struct{})
	server, url := startTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-r.Context().Done()
	}))
	go http.Get(url)
	<-entered
	start := time.Now()
	shutdownServer(server, 50*time.Millisecond)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("shutdown took %v", elapsed)
	}
}

func TestHubRefusesRunsAfterShutdown(t *testing.T) {
	h := &hub{ctx: context.Background()}
	h.close()
	if err := h.start("clip.mp4"); err == nil || !strings.Contains(err.Error(), "shutting down") {
		t.Fatalf("start after close = %v", err)
	}
}

func TestMetricsServerServesPrometheusText(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "up 1\n") })
	if _, _, err := startMetricsServer("0.0.0.0:0", false, handler, discardLogger); err == nil {
		t.Fatal("non-loopback metrics address accepted without --web-lan")
	}
	addr, stop, err := startMetricsServer("127.0.0.1:0", false, handler, discardLogger)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	resp, err := http.Get("http://" + addr + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "up 1\n" {
		t.Fatalf("status %d body %q", resp.StatusCode, body)
	}
	other, err := http.Get("http://" + addr + "/other")
	if err != nil {
		t.Fatal(err)
	}
	other.Body.Close()
	if other.StatusCode != http.StatusNotFound {
		t.Fatalf("non-metrics path status %d", other.StatusCode)
	}
}
