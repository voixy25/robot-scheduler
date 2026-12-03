package dashboard

import (
	"bytes"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
	"github.com/voixy25/robot-scheduler/internal/engine"
)

func TestFinishedDashboardKeepsBothPicturesAndStats(t *testing.T) {
	stats := engine.Stats{Submitted: 7, Completed: 5}
	d := New(func() engine.Stats { return stats }, func() engine.Settings { return engine.Settings{} }, nil)
	f := &pb.Frame{Id: 7, Width: 8, Height: 8, Gray8: make([]byte, 64)}
	d.Capture(f)
	d.Observe(f, &pb.FrameResult{FrameId: 7})
	d.Finish(2)
	stats.Completed = 0
	d.Finish(10)
	for _, path := range []string{"/stream.mjpg", "/capture.mjpg"} {
		w := httptest.NewRecorder()
		d.ServeHTTP(w, httptest.NewRequest("GET", "http://localhost"+path, nil))
		if w.Header().Get("Content-Type") != "image/jpeg" || w.Header().Get("X-Frame-ID") != "7" {
			t.Fatalf("final %s headers: %v", path, w.Header())
		}
		if _, err := jpeg.Decode(w.Body); err != nil {
			t.Fatal(err)
		}
	}
	page := httptest.NewRecorder()
	d.ServeHTTP(page, httptest.NewRequest("GET", "http://localhost/", nil))
	for _, want := range []string{"Run complete", "Final statistics", "2.5", "3.5", "disabled"} {
		if !strings.Contains(page.Body.String(), want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(page.Body.String(), "every 1s") {
		t.Fatal("finished page still polling")
	}
	poll := httptest.NewRequest("GET", "http://localhost/stats", nil)
	poll.Header.Set("HX-Request", "true")
	w := httptest.NewRecorder()
	d.ServeHTTP(w, poll)
	if w.Header().Get("HX-Refresh") != "true" {
		t.Fatal("active tabs never transition")
	}
	w = httptest.NewRecorder()
	request := httptest.NewRequest("POST", "http://localhost/controls", strings.NewReader("artificial_delay_ms=0&motion_threshold=1&max_drop_interval_ms=500&batch_size=2"))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	d.ServeHTTP(w, request)
	if w.Code != http.StatusConflict {
		t.Fatalf("completed controls: %d", w.Code)
	}
}

func TestFinishBeforeAnyFrame(t *testing.T) {
	d, _ := testDashboard(t)
	d.Finish(0)
	w := httptest.NewRecorder()
	d.ServeHTTP(w, httptest.NewRequest("GET", "http://localhost/stream.mjpg", nil))
	if w.Code != http.StatusNoContent {
		t.Fatal(w.Code)
	}
	w = httptest.NewRecorder()
	d.ServeHTTP(w, httptest.NewRequest("GET", "http://localhost/", nil))
	if strings.Contains(w.Body.String(), "<img ") || !strings.Contains(w.Body.String(), "No frame available") {
		t.Fatal("empty run renders a broken image")
	}
}

func TestFinishSendsLastPartToActiveViewer(t *testing.T) {
	d, _ := testDashboard(t)
	s := httptest.NewServer(d)
	defer s.Close()
	resp, err := http.Get(s.URL + "/capture.mjpg")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	d.Capture(&pb.Frame{Id: 8, Width: 2, Height: 2, Gray8: make([]byte, 4)})
	d.Finish(1)
	body, err := io.ReadAll(resp.Body)
	if err != nil || !bytes.Contains(body, []byte("X-Frame-ID: 8")) || !bytes.HasSuffix(body, []byte("--scheduler-frame--\r\n")) {
		t.Fatalf("missing final frame or boundary: %v", err)
	}
}

func TestCompletedPlaybackUsesCaptureTimelineForBothViews(t *testing.T) {
	d, _ := testDashboard(t)
	if err := d.EnablePlayback(); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		frame := &pb.Frame{Id: uint64(i), Width: 32, Height: 32, Gray8: bytes.Repeat([]byte{byte(i * 40)}, 32*32)}
		if err := d.CaptureAt(frame, time.Duration(i)*time.Millisecond); err != nil {
			t.Fatal(err)
		}
		if i == 2 {
			d.Observe(frame, &pb.FrameResult{FrameId: 2, Detections: []*pb.Detection{{Label: "marker", Score: .9, XMin: 3, YMin: 3, XMax: 7, YMax: 9}}})
		}
	}
	d.Finish(1)
	if err := d.PlaybackError(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ query, mode, current string }{
		{"", "detections", `<a href="/" aria-current="page">Full + Detections</a>`},
		{"?view=capture", "capture", `<a href="/?view=capture" aria-current="page">Raw capture</a>`},
		{"?view=kept", "kept", `<a href="/?view=kept" aria-current="page">Kept frames only</a>`},
		{"?view=bogus", "detections", `<a href="/" aria-current="page">Full + Detections</a>`},
	} {
		w := httptest.NewRecorder()
		d.ServeHTTP(w, httptest.NewRequest("GET", "http://localhost/"+tc.query, nil))
		html := w.Body.String()
		for _, required := range []string{`data-frame-count="3"`, "Play again", "Playback position", `type="module" src="/assets/player.js"`,
			`data-view="` + tc.mode + `"`, tc.current, "Prev detection", "Next detection", "Hold last boxes", "Export video", "data-strip"} {
			if !strings.Contains(html, required) {
				t.Fatalf("missing playback element %q for %q", required, tc.query)
			}
		}
	}
	for _, tc := range []struct {
		path string
		code int
	}{
		{"/playback/frames/0", 200}, {"/playback/frames/1?view=capture", 200},
		{"/playback/frames/3", 404}, {"/playback/frames/not-a-number", 404}, {"/playback/timeline", 200},
		{"/assets/player.js", 200}, {"/assets/player-timeline.js", 200}, {"/assets/player-draw.js", 200},
		{"/assets/player-strip.js", 200}, {"/assets/player-export.js", 200},
	} {
		w := httptest.NewRecorder()
		d.ServeHTTP(w, httptest.NewRequest("GET", "http://localhost"+tc.path, nil))
		if w.Code != tc.code {
			t.Fatalf("%s: returned %d", tc.path, w.Code)
		}
	}
}
