package dashboard

import (
	"bytes"
	"context"
	"image/jpeg"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
)

func playbackTestFrame(id uint64, value byte) *pb.Frame {
	return &pb.Frame{Id: id, Width: 32, Height: 32, Gray8: bytes.Repeat([]byte{value}, 32*32)}
}

func TestPlaybackPairsResultsInCaptureOrderForEachViewer(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	p, err := newPlayback()
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	for i, id := range []uint64{3, 5, 6} {
		if err := p.capture(playbackTestFrame(id, byte(50*i)), time.Second+time.Duration(i)*8*time.Millisecond); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.observe(&pb.FrameResult{FrameId: 6}); err != nil {
		t.Fatal(err)
	}
	if err := p.observe(&pb.FrameResult{FrameId: 3, Detections: []*pb.Detection{{Label: "square", Score: 0.91, XMin: 4, YMin: 4, XMax: 28, YMax: 28}}}); err != nil {
		t.Fatal(err)
	}
	if p.available() {
		t.Fatal("unfinished archive available")
	}
	p.finish()
	if !p.available() {
		t.Fatal("finished archive unavailable")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { p.stream(w, r, r.URL.Path == "/raw") }))
	defer server.Close()
	var annotated []byte
	for _, route := range []string{"/annotated", "/raw", "/again"} {
		start := time.Now()
		resp, err := http.Get(server.URL + route)
		if err != nil {
			t.Fatal(err)
		}
		_, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		if err != nil {
			t.Fatal(err)
		}
		reader := multipart.NewReader(resp.Body, params["boundary"])
		for i, id := range []int{3, 5, 6} {
			part, err := reader.NextPart()
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(part)
			if err != nil {
				t.Fatal(err)
			}
			if got := part.Header.Get("X-Frame-ID"); got != strconv.Itoa(id) {
				t.Fatalf("frame id %q", got)
			}
			if _, err := jpeg.Decode(bytes.NewReader(body)); err != nil {
				t.Fatal(err)
			}
			if i == 0 {
				switch route {
				case "/annotated":
					annotated = body
				case "/raw":
					if bytes.Equal(annotated, body) {
						t.Fatal("missing overlay")
					}
				case "/again":
					if !bytes.Equal(annotated, body) {
						t.Fatal("different playback on second visit")
					}
				}
			}
			if route != "/raw" {
				if got := part.Header.Get("X-Inferred"); got != strconv.FormatBool(id != 5) {
					t.Fatalf("frame %d inferred %q", id, got)
				}
				want := "0"
				if id == 3 {
					want = "1"
				}
				if got := part.Header.Get("X-Detections"); got != want {
					t.Fatalf("frame %d detections %q", id, got)
				}
			}
		}
		if _, err = reader.NextPart(); err != io.EOF {
			t.Fatalf("unterminated replay: %v", err)
		}
		resp.Body.Close()
		if time.Since(start) < 15*time.Millisecond {
			t.Fatal("timestamps ignored")
		}
	}
	if err := p.close(); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(tmp)
	if err != nil || len(entries) > 0 {
		t.Fatalf("spool remained: %v %v", entries, err)
	}
}

func TestPlaybackCancellationInterruptsLongDelay(t *testing.T) {
	p, err := newPlayback()
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	for i := range 2 {
		if err := p.capture(playbackTestFrame(uint64(i+1), 42), time.Duration(i)*time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	p.finish()
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { defer close(done); p.stream(w, r, false) }))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", server.URL, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("viewer remained blocked")
	}
}

func TestPlaybackFrameResponseTimingAndLabels(t *testing.T) {
	p, err := newPlayback()
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	for i := range 2 {
		if err := p.capture(playbackTestFrame(uint64(i+1), 64), time.Hour+time.Duration(i)*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	labelPrefix := strings.Repeat("a", 127)
	detections := []*pb.Detection{
		{Label: "square\nshape", Score: 0.91, XMin: 4, YMin: 4, XMax: 28, YMax: 28},
		{Label: labelPrefix + "č", Score: 0.82},
	}
	if err := p.observe(&pb.FrameResult{FrameId: 1, Detections: detections}); err != nil {
		t.Fatal(err)
	}
	p.finish()
	req := httptest.NewRequest(http.MethodGet, "/playback/frames/0", nil)
	for _, tc := range []struct {
		index                int
		raw                  bool
		status               int
		offset, next, labels string
	}{
		{0, false, 200, "0", "1000000000", `["square\nshape 91%","` + labelPrefix + ` 82%"]`},
		{1, false, 200, "1000000000", "", "[]"},
		{0, true, 200, "0", "1000000000", "[]"},
		{2, true, 404, "", "", ""},
	} {
		w := httptest.NewRecorder()
		p.serveFrame(w, req, tc.index, tc.raw)
		if w.Code != tc.status || w.Header().Get("X-Offset-Ns") != tc.offset || w.Header().Get("X-Next-Offset-Ns") != tc.next || w.Header().Get("X-Detection-Labels") != tc.labels {
			t.Fatalf("frame %+v: %d %v", tc, w.Code, w.Header())
		}
	}
}

func TestPlaybackRejectsInvalidMetadata(t *testing.T) {
	p, err := newPlayback()
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	f := playbackTestFrame(1, 1)
	if err := p.capture(f, time.Second); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		f  *pb.Frame
		at time.Duration
	}{
		{nil, 0}, {f, time.Second}, {playbackTestFrame(2, 2), 0}, {playbackTestFrame(2, 2), -1},
	} {
		if err := p.capture(tc.f, tc.at); err == nil {
			t.Fatal("accepted invalid capture")
		}
	}
	if err := p.observe(&pb.FrameResult{FrameId: 2}); err == nil {
		t.Fatal("accepted unknown ID")
	}
	p.finish()
	if err := p.capture(f, time.Second); err == nil {
		t.Fatal("accepted after finish")
	}
	if err := p.observe(&pb.FrameResult{FrameId: 1}); err == nil {
		t.Fatal("observed after finish")
	}
}

func TestPlaybackStorageLimitAppliesToFramesAndResults(t *testing.T) {
	p, err := newPlayback()
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	frame := playbackTestFrame(1, 42)
	if err := p.capture(frame, 0); err != nil {
		t.Fatal(err)
	}
	// Start near the configured limit without filling the spool.
	p.bytes = maxPlaybackBytes
	if err := p.capture(playbackTestFrame(2, 42), time.Second); err == nil {
		t.Error("accepted frame at the playback limit")
	}
	if err := p.observe(&pb.FrameResult{FrameId: 1}); err == nil {
		t.Error("accepted result at the playback limit")
	}
	if p.bytes != maxPlaybackBytes || len(p.index) != 1 || p.index[0].result.size != 0 {
		t.Fatalf("playback changed after rejected writes: %d bytes, %+v", p.bytes, p.index)
	}
	info, err := p.file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != int64(len(frame.Gray8)) {
		t.Errorf("unexpected spool size %d", info.Size())
	}
}
