package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
	"github.com/voixy25/robot-scheduler/internal/engine"
	"google.golang.org/protobuf/proto"
)

// maxPlaybackBytes bounds each temporary spool, including pixels and inference results.
const maxPlaybackBytes = 512 << 20

type extent struct {
	offset int64
	size   int
}

type playbackFrame struct {
	id             uint64
	width, height  uint32
	at             time.Duration
	pixels, result extent
	decision       engine.Decision // latest scheduler verdict
	forced         bool            // queued by the max drop interval
}

// The file owns the pixels and protobuf results. Only the small frame index is
// kept in RAM. Capture supplies the canonical order; workers may finish in any order.
type playback struct {
	mu               sync.Mutex
	file             *os.File
	index            []playbackFrame
	byID             map[uint64]int
	bytes            int64
	finished, closed bool
	stopped          chan struct{}

	// The index is immutable after finish, so the timeline is encoded once.
	timelineOnce sync.Once
	timelineJSON []byte
	timelineErr  error
}

func newPlayback() (*playback, error) {
	file, err := os.CreateTemp("", "robot-scheduler-playback-*")
	if err != nil {
		return nil, err
	}
	// The project supports macOS and Linux. Unlinking the private file now
	// also releases it on abrupt process exit, when Close cannot run.
	if err := os.Remove(file.Name()); err != nil {
		file.Close()
		return nil, err
	}
	return &playback{file: file, byID: make(map[uint64]int), stopped: make(chan struct{})}, nil
}

func (p *playback) write(data []byte) (extent, error) {
	if int64(len(data)) > maxPlaybackBytes-p.bytes {
		return extent{}, fmt.Errorf("dashboard playback exceeds the %d MiB storage limit", maxPlaybackBytes>>20)
	}
	part := extent{offset: p.bytes, size: len(data)}
	n, err := p.file.WriteAt(data, p.bytes)
	p.bytes += int64(n)
	return part, err
}

func (p *playback) capture(f *pb.Frame, offset time.Duration) error {
	if f.GetId() == 0 || f.Width == 0 || f.Height == 0 || uint64(f.Width)*uint64(f.Height) != uint64(len(f.Gray8)) || offset < 0 {
		return errors.New("invalid playback frame")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.finished || p.closed {
		return os.ErrClosed
	}
	if _, exists := p.byID[f.Id]; exists {
		return fmt.Errorf("duplicate playback frame %d", f.Id)
	}
	if n := len(p.index); n > 0 && offset < p.index[n-1].at {
		return errors.New("playback capture offsets out of order")
	}
	pixels, err := p.write(f.Gray8)
	if err != nil {
		return err
	}
	p.byID[f.Id] = len(p.index)
	p.index = append(p.index, playbackFrame{id: f.Id, width: f.Width, height: f.Height, at: offset, pixels: pixels})
	return nil
}

func (p *playback) observe(result *pb.FrameResult) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.finished || p.closed {
		return os.ErrClosed
	}
	index, ok := p.byID[result.GetFrameId()]
	if !ok {
		return fmt.Errorf("unknown playback frame %d", result.GetFrameId())
	}
	data, err := proto.Marshal(result)
	if err != nil {
		return err
	}
	part, err := p.write(data)
	if err != nil {
		return err
	}
	p.index[index].result = part
	return nil
}

// decide records the scheduler's latest verdict on a captured frame.
func (p *playback) decide(id uint64, d engine.Decision) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.finished || p.closed {
		return os.ErrClosed
	}
	index, ok := p.byID[id]
	if !ok {
		return fmt.Errorf("unknown playback frame %d", id)
	}
	// Delivery is outside the engine lock, so a shutdown drop can arrive
	// before the accept that preceded it. A drop is final.
	if cur := p.index[index].decision; cur >= engine.DecisionDroppedMotion && d <= engine.DecisionForced {
		return nil
	}
	p.index[index].decision = d
	if d == engine.DecisionForced {
		p.index[index].forced = true
	}
	return nil
}

func (p *playback) finish() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.finished = true
	p.byID = nil
}

func (p *playback) close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	p.closed = true
	close(p.stopped)
	return p.file.Close()
}

func (p *playback) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.finished || p.closed {
		return 0
	}
	return len(p.index)
}

func (p *playback) available() bool { return p.count() > 0 }

func (p *playback) read(part extent) ([]byte, error) {
	b := make([]byte, part.size)
	_, err := p.file.ReadAt(b, part.offset)
	return b, err
}

func (p *playback) render(i int, raw bool) (*viewFrame, error) {
	f := p.index[i]
	pixels, err := p.read(f.pixels)
	if err != nil {
		return nil, err
	}
	v := &viewFrame{frame: &pb.Frame{Id: f.id, Width: f.width, Height: f.height, Gray8: pixels}}
	if !raw && f.result.size > 0 {
		data, err := p.read(f.result)
		if err != nil {
			return nil, err
		}
		v.result = &pb.FrameResult{}
		if err := proto.Unmarshal(data, v.result); err != nil {
			return nil, err
		}
	}
	v.encode()
	return v, v.err
}

func (p *playback) serveFrame(w http.ResponseWriter, r *http.Request, i int, raw bool) {
	n := p.count()
	if i < 0 || i >= n {
		http.NotFound(w, r)
		return
	}
	v, err := p.render(i, raw)
	if err != nil {
		http.Error(w, "Could not read playback frame", 500)
		return
	}
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Type", "image/jpeg")
	h.Set("X-Frame-ID", strconv.FormatUint(v.frame.Id, 10))
	h.Set("X-Inferred", strconv.FormatBool(v.result != nil))
	h.Set("X-Offset-Ns", strconv.FormatInt(int64(p.index[i].at-p.index[0].at), 10))
	if i+1 < n {
		h.Set("X-Next-Offset-Ns", strconv.FormatInt(int64(p.index[i+1].at-p.index[0].at), 10))
	}
	boxes := v.result.GetDetections()
	h.Set("X-Detections", strconv.Itoa(len(boxes)))
	labels := make([]string, 0, min(len(boxes), 10))
	for _, box := range boxes[:cap(labels)] {
		labels = append(labels, fmt.Sprintf("%s %.0f%%", truncateLabel(box.GetLabel()), box.GetScore()*100))
	}
	encoded, _ := json.Marshal(labels)
	h.Set("X-Detection-Labels", string(encoded))
	w.Write(v.jpeg)
}

func (p *playback) stream(w http.ResponseWriter, r *http.Request, raw bool) {
	n := p.count()
	if n == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	const boundary = "scheduler-playback"
	w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary="+boundary)
	w.Header().Set("Cache-Control", "no-store")
	rc := http.NewResponseController(w)
	start := time.Now()
	for i := 0; i < n; i++ {
		if !p.wait(r.Context(), start.Add(p.index[i].at-p.index[0].at)) {
			return
		}
		v, err := p.render(i, raw)
		if err != nil {
			return
		}
		rc.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if _, err := fmt.Fprintf(w, "--%s\r\nContent-Type: image/jpeg\r\nContent-Length: %d\r\nX-Frame-ID: %d\r\nX-Inferred: %t\r\nX-Detections: %d\r\n\r\n", boundary, len(v.jpeg), v.frame.Id, v.result != nil, len(v.result.GetDetections())); err != nil {
			return
		}
		if _, err = w.Write(v.jpeg); err != nil {
			return
		}
		if _, err = io.WriteString(w, "\r\n"); err != nil {
			return
		}
		if err = rc.Flush(); err != nil {
			return
		}
		rc.SetWriteDeadline(time.Time{})
	}
	fmt.Fprintf(w, "--%s--\r\n", boundary)
}

func (p *playback) wait(ctx context.Context, deadline time.Time) bool {
	if delay := time.Until(deadline); delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-p.stopped:
			return false
		case <-ctx.Done():
			return false
		case <-timer.C:
		}
	}
	select {
	case <-p.stopped:
		return false
	default:
		return ctx.Err() == nil
	}
}
