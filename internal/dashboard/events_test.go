package dashboard

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type sseEvent struct{ name, data string }

// readEvents parses an SSE body into events until the stream ends or n arrive.
func readEvents(t *testing.T, resp *http.Response, n int) []sseEvent {
	t.Helper()
	var events []sseEvent
	var cur sseEvent
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() && len(events) < n {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			cur.name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			cur.data = strings.TrimPrefix(line, "data: ")
		case line == "" && cur.name != "":
			events = append(events, cur)
			cur = sseEvent{}
		}
	}
	return events
}

func openEvents(t *testing.T, ctx context.Context, url string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url+"/api/v1/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// waitStreams waits until the dashboard reports n open event streams.
func waitStreams(t *testing.T, d *Dashboard, n int32) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for d.streams.Load() != n {
		if time.Now().After(deadline) {
			t.Fatalf("open streams = %d, want %d", d.streams.Load(), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestEventsStreamStatsUntilFinished(t *testing.T) {
	d, _ := apiDashboard(t)
	d.eventPeriod = 10 * time.Millisecond
	srv := httptest.NewServer(d)
	defer srv.Close()

	resp := openEvents(t, context.Background(), srv.URL)
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	first := readEvents(t, resp, 2)
	if len(first) != 2 || first[0].name != "stats" {
		t.Fatalf("events = %+v", first)
	}
	var payload statsPayload
	if err := json.Unmarshal([]byte(first[0].data), &payload); err != nil || payload.State != stateRunning || payload.Retries != 5 {
		t.Fatalf("payload = %+v (%v)", payload, err)
	}

	d.Finish(1)
	rest := readEvents(t, resp, 100) // returns when the server ends the stream
	if len(rest) < 2 || rest[len(rest)-1].name != "finished" {
		t.Fatalf("stream did not end with finished: %+v", rest)
	}
	waitStreams(t, d, 0)
}

func TestEventsEndOnClientDisconnectAndClose(t *testing.T) {
	d, _ := apiDashboard(t)
	d.eventPeriod = time.Hour // only disconnects or Close can end these streams
	srv := httptest.NewServer(d)
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	openEvents(t, ctx, srv.URL)
	kept := openEvents(t, context.Background(), srv.URL)
	waitStreams(t, d, 2)

	cancel()
	waitStreams(t, d, 1) // the disconnected client's handler returned

	d.Close()
	if events := readEvents(t, kept, 100); len(events) != 1 || events[0].name != "stats" {
		t.Fatalf("events before close = %+v", events)
	}
	waitStreams(t, d, 0)
}

func TestEventsLimitConcurrentStreams(t *testing.T) {
	d, _ := apiDashboard(t)
	d.eventPeriod = time.Hour
	d.streams.Store(maxEventStreams)
	w := httptest.NewRecorder()
	d.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://localhost/api/v1/events", nil))
	if w.Code != http.StatusServiceUnavailable || d.streams.Load() != maxEventStreams {
		t.Fatalf("status %d streams %d", w.Code, d.streams.Load())
	}
}

func TestEventsOnFinishedRunEndImmediately(t *testing.T) {
	d, _ := apiDashboard(t)
	d.Finish(1)
	w := httptest.NewRecorder()
	d.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://localhost/api/v1/events", nil))
	body := w.Body.String()
	if !strings.HasPrefix(body, "retry: 3000\n\n") || !strings.Contains(body, "event: stats\n") || !strings.HasSuffix(body, "event: finished\ndata: {\"state\":\"finished\"}\n\n") {
		t.Fatalf("body = %q", body)
	}
}
