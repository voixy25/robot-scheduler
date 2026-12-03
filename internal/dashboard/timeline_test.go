package dashboard

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
	"github.com/voixy25/robot-scheduler/internal/engine"
)

func TestPlaybackTimelineReportsOutcomeAndBoxesPerFrame(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	p, err := newPlayback()
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	decisions := map[uint64][]engine.Decision{
		1: {engine.DecisionAccepted},
		2: {engine.DecisionDroppedMotion},
		3: {engine.DecisionAccepted, engine.DecisionDroppedOverload},
		4: {engine.DecisionForced},
		5: {engine.DecisionAccepted},
		6: {engine.DecisionForced, engine.DecisionDroppedCanceled},
		7: {engine.DecisionRejected},
		8: nil,
	}
	for id := uint64(1); id <= 8; id++ {
		if err := p.capture(playbackTestFrame(id, 10), time.Second+time.Duration(id)*10*time.Millisecond); err != nil {
			t.Fatal(err)
		}
		for _, d := range decisions[id] {
			if err := p.decide(id, d); err != nil {
				t.Fatal(err)
			}
		}
	}
	long := strings.Repeat("é", maxLabelBytes) // two bytes per rune
	if err := p.observe(&pb.FrameResult{FrameId: 1, Detections: []*pb.Detection{{Label: long, Score: 0.5, XMin: 1, YMin: 2, XMax: 3, YMax: 4}}}); err != nil {
		t.Fatal(err)
	}
	if err := p.observe(&pb.FrameResult{FrameId: 4}); err != nil {
		t.Fatal(err)
	}
	p.finish()

	rec := httptest.NewRecorder()
	p.serveTimeline(rec)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("status %d, type %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	var got timeline
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := []string{statusCompleted, statusMotion, statusOverload, statusForced, statusFailed, statusCanceled, statusRejected, statusUnknown}
	if len(got.Frames) != len(want) {
		t.Fatalf("frames = %d, want %d", len(got.Frames), len(want))
	}
	for i, f := range got.Frames {
		if f.Status != want[i] || f.ID != uint64(i+1) {
			t.Errorf("frame %d = id %d %q, want id %d %q", i, f.ID, f.Status, i+1, want[i])
		}
		if wantMS := float64(i * 10); f.OffsetMS != wantMS {
			t.Errorf("frame %d offset %v ms, want %v", i, f.OffsetMS, wantMS)
		}
		if f.Boxes == nil {
			t.Errorf("frame %d boxes encoded as null", i)
		}
	}
	boxes := got.Frames[0].Boxes
	if len(boxes) != 1 || boxes[0].Box != [4]uint32{1, 2, 3, 4} || boxes[0].Score != 0.5 {
		t.Fatalf("boxes = %+v", boxes)
	}
	if label := boxes[0].Label; len(label) != maxLabelBytes || !strings.HasPrefix(long, label) {
		t.Fatalf("label truncated to %d bytes", len(label))
	}
}

func TestPlaybackTimelineCapsBoxesPerFrame(t *testing.T) {
	detections := make([]*pb.Detection, maxTimelineBoxes+5)
	for i := range detections {
		detections[i] = &pb.Detection{Label: "x"}
	}
	if got := len(timelineBoxes(detections)); got != maxTimelineBoxes {
		t.Fatalf("boxes = %d, want %d", got, maxTimelineBoxes)
	}
}

func TestPlaybackDecideRejectsUnknownAndLateFrames(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	d := New(nil, nil, nil)
	if err := d.EnablePlayback(); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	d.Decide(99, engine.DecisionAccepted)
	if err := d.PlaybackError(); err == nil || !strings.Contains(err.Error(), "unknown playback frame 99") {
		t.Fatalf("PlaybackError = %v", err)
	}
	d.playback.finish()
	if err := d.playback.decide(1, engine.DecisionAccepted); err == nil {
		t.Fatal("decide after finish succeeded")
	}
}

func TestPlaybackTimelineRouteRequiresFinishedArchive(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	d := New(nil, nil, nil)
	rec := httptest.NewRecorder()
	d.playbackTimeline(rec, httptest.NewRequest("GET", "/playback/timeline", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("without playback: %d", rec.Code)
	}
	if err := d.EnablePlayback(); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := d.CaptureAt(playbackTestFrame(1, 1), 0); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	d.playbackTimeline(rec, httptest.NewRequest("GET", "/playback/timeline", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unfinished playback: %d", rec.Code)
	}
	d.playback.finish()
	rec = httptest.NewRecorder()
	d.playbackTimeline(rec, httptest.NewRequest("GET", "/playback/timeline", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"unknown"`) {
		t.Fatalf("finished playback: %d %s", rec.Code, rec.Body)
	}
}

func TestPlaybackDropVerdictIsFinalAndCloseIsQuiet(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	d := New(nil, nil, nil)
	if err := d.EnablePlayback(); err != nil {
		t.Fatal(err)
	}
	if err := d.CaptureAt(playbackTestFrame(1, 1), 0); err != nil {
		t.Fatal(err)
	}
	d.Decide(1, engine.DecisionDroppedCanceled)
	d.Decide(1, engine.DecisionAccepted) // delivered late, after the drop
	d.playback.finish()
	body, err := d.playback.encodedTimeline()
	if err != nil || !strings.Contains(string(body), `"status":"canceled"`) {
		t.Fatalf("timeline %s, %v", body, err)
	}
	d.Close()
	d.Decide(1, engine.DecisionDroppedCanceled)
	if err := d.PlaybackError(); err != nil {
		t.Fatalf("decision after Close set %v", err)
	}
}
