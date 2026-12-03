package dashboard

import (
	"encoding/json"
	"fmt"
	"net/http"
	"unicode/utf8"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
	"github.com/voixy25/robot-scheduler/internal/engine"
	"google.golang.org/protobuf/proto"
)

const (
	// maxTimelineBoxes bounds the boxes listed per frame in the timeline.
	maxTimelineBoxes = 64
	// maxLabelBytes bounds each detection label sent to the browser.
	maxLabelBytes = 128
)

// Frame statuses in the playback timeline. The browser maps them to badges.
const (
	statusCompleted = "completed" // inference returned a result
	statusForced    = "forced"    // completed, queued by the max drop interval
	statusMotion    = "motion"    // dropped below the motion threshold
	statusOverload  = "overload"  // dropped because the queue was full or the camera turned fast
	statusCanceled  = "canceled"  // discarded at shutdown before inference
	statusRejected  = "rejected"  // invalid submission
	statusFailed    = "failed"    // queued, but inference returned no result
	statusUnknown   = "unknown"   // no scheduler decision was recorded
)

type timelineBox struct {
	Label string    `json:"label"`
	Score float32   `json:"score"`
	Box   [4]uint32 `json:"box"` // x_min, y_min, x_max, y_max in frame pixels
}

type timelineFrame struct {
	ID       uint64        `json:"id"`
	OffsetMS float64       `json:"offset_ms"`
	Status   string        `json:"status"`
	Boxes    []timelineBox `json:"boxes"`
}

type timeline struct {
	Frames []timelineFrame `json:"frames"`
}

func truncateLabel(label string) string {
	if len(label) <= maxLabelBytes {
		return label
	}
	end := maxLabelBytes
	for end > 0 && !utf8.RuneStart(label[end]) {
		end--
	}
	return label[:end]
}

func frameStatus(f playbackFrame) string {
	if f.result.size > 0 {
		if f.forced {
			return statusForced
		}
		return statusCompleted
	}
	switch f.decision {
	case engine.DecisionDroppedMotion:
		return statusMotion
	case engine.DecisionDroppedOverload:
		return statusOverload
	case engine.DecisionDroppedCanceled:
		return statusCanceled
	case engine.DecisionRejected:
		return statusRejected
	case engine.DecisionAccepted, engine.DecisionForced:
		return statusFailed
	default:
		return statusUnknown
	}
}

func timelineBoxes(detections []*pb.Detection) []timelineBox {
	boxes := make([]timelineBox, 0, min(len(detections), maxTimelineBoxes))
	for _, d := range detections {
		if len(boxes) == maxTimelineBoxes {
			break
		}
		if d == nil {
			continue
		}
		boxes = append(boxes, timelineBox{Label: truncateLabel(d.GetLabel()), Score: d.GetScore(),
			Box: [4]uint32{d.GetXMin(), d.GetYMin(), d.GetXMax(), d.GetYMax()}})
	}
	return boxes
}

// buildTimeline lists every captured frame with its outcome and boxes.
// The index is immutable once the archive is finished.
func (p *playback) buildTimeline() (timeline, error) {
	n := p.count()
	out := timeline{Frames: make([]timelineFrame, n)}
	for i := 0; i < n; i++ {
		f := p.index[i]
		item := timelineFrame{ID: f.id, OffsetMS: float64(f.at-p.index[0].at) / 1e6, Status: frameStatus(f), Boxes: []timelineBox{}}
		if f.result.size > 0 {
			data, err := p.read(f.result)
			if err != nil {
				return timeline{}, fmt.Errorf("read playback result %d: %w", f.id, err)
			}
			result := &pb.FrameResult{}
			if err := proto.Unmarshal(data, result); err != nil {
				return timeline{}, fmt.Errorf("decode playback result %d: %w", f.id, err)
			}
			item.Boxes = timelineBoxes(result.GetDetections())
		}
		out.Frames[i] = item
	}
	return out, nil
}

// encodedTimeline builds the JSON once. Call only after finish.
func (p *playback) encodedTimeline() ([]byte, error) {
	p.timelineOnce.Do(func() {
		t, err := p.buildTimeline()
		if err != nil {
			p.timelineErr = err
			return
		}
		p.timelineJSON, p.timelineErr = json.Marshal(t)
	})
	return p.timelineJSON, p.timelineErr
}

func (p *playback) serveTimeline(w http.ResponseWriter) {
	body, err := p.encodedTimeline()
	if err != nil {
		http.Error(w, "Could not read playback timeline", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	// A write error means the client went away mid-response; nothing to report.
	_, _ = w.Write(body)
}
