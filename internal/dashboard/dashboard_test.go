package dashboard

import (
	"bytes"
	"errors"
	"image/jpeg"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
	"github.com/voixy25/robot-scheduler/internal/engine"
)

func testDashboard(t *testing.T) (*Dashboard, *engine.Settings) {
	t.Helper()
	settings := engine.Settings{BatchSize: 1}
	d := New(func() engine.Stats { return engine.Stats{Submitted: 7, Pending: 2, Completed: 5} },
		func() engine.Settings { return settings }, func(s engine.Settings) error {
			if s.BatchSize < 1 || s.BatchSize > 32 {
				return errors.New("batch size outside range")
			}
			settings = s
			return nil
		})
	t.Cleanup(d.Close)
	return d, &settings
}

func TestRoutes(t *testing.T) {
	d, _ := testDashboard(t)
	for path, want := range map[string]string{
		"/": "max_drop_interval_ms", "/stats": "Submitted", "/assets/htmx.min.js": "htmx",
	} {
		w := httptest.NewRecorder()
		d.ServeHTTP(w, httptest.NewRequest("GET", "http://localhost"+path, nil))
		if w.Code != 200 || !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s: status=%d, missing %q", path, w.Code, want)
		}
	}
	w := httptest.NewRecorder()
	d.ServeHTTP(w, httptest.NewRequest("GET", "http://localhost/unknown", nil))
	if w.Code != 404 {
		t.Fatal(w.Code)
	}
}

func TestControls(t *testing.T) {
	d, settings := testDashboard(t)
	for _, tc := range []struct {
		origin, size string
		status       int
	}{
		{"http://untrusted.invalid", "2", 403}, {"http://localhost", "nan", 400},
		{"http://localhost", "33", 400}, {"http://localhost", "3", 200},
	} {
		form := url.Values{"artificial_delay_ms": {"12"}, "motion_threshold": {"0.5"}, "max_drop_interval_ms": {"80"}, "batch_size": {tc.size}}
		r := httptest.NewRequest("POST", "http://localhost/controls", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", tc.origin)
		w := httptest.NewRecorder()
		d.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Fatalf("%s: got %d: %s", tc.size, w.Code, w.Body.String())
		}
		if tc.status != 200 && settings.BatchSize != 1 {
			t.Fatal("failed update changed batch size")
		}
	}
	if settings.BatchSize != 3 || settings.ArtificialDelayMS != 12 || settings.MotionThreshold != .5 || settings.MaxDropIntervalMS != 80 {
		t.Fatalf("%+v", settings)
	}
}

func TestMJPEGUsesMatchingFrameAndHalfOpenBoxes(t *testing.T) {
	d, _ := testDashboard(t)
	f := &pb.Frame{Id: 2, Width: 32, Height: 32, Gray8: make([]byte, 32*32)}
	d.Capture(f)
	d.Observe(f, &pb.FrameResult{FrameId: 2, Detections: []*pb.Detection{{XMin: 8, YMin: 8, XMax: 24, YMax: 24}}})
	older := &pb.Frame{Id: 1, Width: 32, Height: 32, Gray8: bytes.Repeat([]byte{240}, 32*32)}
	d.Observe(older, &pb.FrameResult{FrameId: 1})
	d.Observe(f, &pb.FrameResult{FrameId: 3})
	server := httptest.NewServer(d)
	defer server.Close()
	for _, path := range []string{"/stream.mjpg", "/capture.mjpg"} {
		resp, err := http.Get(server.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		ct, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		if err != nil || ct != "multipart/x-mixed-replace" {
			resp.Body.Close()
			t.Fatalf("%s: %v", ct, err)
		}
		part, err := multipart.NewReader(resp.Body, params["boundary"]).NextPart()
		if err != nil {
			resp.Body.Close()
			t.Fatal(err)
		}
		if part.Header.Get("X-Frame-ID") != "2" {
			resp.Body.Close()
			t.Fatal(part.Header)
		}
		img, err := jpeg.Decode(part)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		r, g, b, _ := img.At(12, 8).RGBA()
		marker := r+g+b > 24000
		if marker != (path == "/stream.mjpg") {
			t.Fatalf("%s edge rgb=%d,%d,%d", path, r, g, b)
		}
		r, g, b, _ = img.At(16, 16).RGBA()
		if r+g+b > 12000 {
			t.Fatal("overlay filled box interior")
		}
	}
}

func TestCloseUnblocksStreamBeforeFirstFrame(t *testing.T) {
	d, _ := testDashboard(t)
	s := httptest.NewServer(d)
	defer s.Close()
	resp, err := http.Get(s.URL + "/stream.mjpg")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	d.Close()
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatal(err)
	}
}
