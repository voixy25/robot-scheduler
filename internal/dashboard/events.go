package dashboard

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

const (
	// maxEventStreams bounds concurrent /api/v1/events clients; each holds a
	// goroutine and a ticker for as long as its tab stays open.
	maxEventStreams = 16
	// eventRetry tells EventSource how long to wait before reconnecting.
	eventRetry = 3 * time.Second
	// defaultEventPeriod paces stats events; it matches the sampler period.
	defaultEventPeriod = time.Second
	// eventWriteTimeout ends a stream whose client stopped reading, so its
	// handler cannot stay blocked in Write after the dashboard closes.
	eventWriteTimeout = 10 * time.Second
)

// events streams "stats" events as Server-Sent Events. It ends when the
// client disconnects, the dashboard closes (run replaced or shutdown), or the
// run finishes, after a last "stats" and a "finished" event. Every exit path
// returns from the handler, so no goroutine outlives the request.
func (d *Dashboard) events(w http.ResponseWriter, r *http.Request) {
	if d.streams.Add(1) > maxEventStreams {
		d.streams.Add(-1)
		writeJSON(w, http.StatusServiceUnavailable, envelope{Error: "Too many live connections; close other dashboard tabs."})
		return
	}
	defer d.streams.Add(-1)

	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	// ErrNotSupported (for example in tests) leaves the stream without a deadline.
	extend := func() { _ = rc.SetWriteDeadline(time.Now().Add(eventWriteTimeout)) }
	extend()
	if _, err := fmt.Fprintf(w, "retry: %d\n\n", eventRetry.Milliseconds()); err != nil {
		return
	}

	ticker := time.NewTicker(d.eventPeriod)
	defer ticker.Stop()
	for {
		extend()
		payload := d.statsPayload()
		if writeEvent(w, "stats", payload) != nil {
			return
		}
		finished := payload.State == stateFinished
		if finished && writeEvent(w, "finished", map[string]string{"state": stateFinished}) != nil {
			return
		}
		if rc.Flush() != nil || finished {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-d.closing:
			return
		case <-d.finished:
		case <-ticker.C:
		}
	}
}

// writeEvent writes one SSE event. JSON never contains raw newlines, so the
// payload always fits on a single data line.
func writeEvent(w io.Writer, name string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, data)
	return err
}
