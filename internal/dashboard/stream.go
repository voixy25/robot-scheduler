package dashboard

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"net/http"
	"os"
	"sync"
	"time"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
	"github.com/voixy25/robot-scheduler/internal/engine"
)

// Each feed retains only its newest immutable frame. HTTP viewers share the
// JPEG encoding and slow writes can never hold the scheduler or feed lock.
type viewFrame struct {
	frame  *pb.Frame
	result *pb.FrameResult
	once   sync.Once
	jpeg   []byte
	err    error
}

type feed struct {
	mu      sync.Mutex
	latest  *viewFrame
	changed chan struct{}
	closed  bool
}

func newFeed() feed { return feed{changed: make(chan struct{})} }

func (d *Dashboard) Capture(f *pb.Frame) { d.captured.publish(f, nil) }

// CaptureAt retains each capture and its source-relative timestamp when playback is enabled.
func (d *Dashboard) CaptureAt(f *pb.Frame, offset time.Duration) error {
	if d.playback != nil {
		if err := d.playback.capture(f, offset); err != nil {
			return err
		}
	}
	d.Capture(f)
	return nil
}

func (d *Dashboard) Observe(f *pb.Frame, result *pb.FrameResult) {
	if f != nil && result != nil && result.FrameId == f.Id {
		if d.playback != nil {
			if err := d.playback.observe(result); err != nil {
				d.mu.Lock()
				if d.playbackErr == nil {
					d.playbackErr = err
				}
				d.mu.Unlock()
			}
		}
		d.inferred.publish(f, result)
	}
}

// Decide labels a retained playback frame with the scheduler's verdict.
// It matches engine.DecideFunc and is safe for concurrent use.
func (d *Dashboard) Decide(id uint64, decision engine.Decision) {
	if d.playback == nil {
		return
	}
	// A replaced run's engine may still report cancellations after Close.
	if err := d.playback.decide(id, decision); err != nil && !errors.Is(err, os.ErrClosed) {
		d.mu.Lock()
		if d.playbackErr == nil {
			d.playbackErr = err
		}
		d.mu.Unlock()
	}
}

func (v *feed) publish(f *pb.Frame, result *pb.FrameResult) {
	if f == nil || f.Width == 0 || f.Height == 0 || uint64(f.Width)*uint64(f.Height) != uint64(len(f.Gray8)) {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed || (v.latest != nil && v.latest.frame.Id >= f.Id) {
		return
	}
	v.latest = &viewFrame{frame: f, result: result}
	close(v.changed)
	v.changed = make(chan struct{})
}

func (v *feed) close() {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.closed {
		v.closed = true
		close(v.changed)
	}
}

func (v *feed) state() (*viewFrame, <-chan struct{}, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.latest, v.changed, v.closed
}

func (v *feed) stream(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if latest, _, closed := v.state(); closed {
		if latest == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		latest.once.Do(latest.encode)
		if latest.err != nil {
			http.Error(w, "Could not encode final frame", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("X-Frame-ID", fmt.Sprint(latest.frame.Id))
		w.Write(latest.jpeg)
		return
	}
	const boundary = "scheduler-frame"
	w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary="+boundary)
	rc := http.NewResponseController(w)
	if err := rc.Flush(); err != nil {
		return
	}
	var sent *viewFrame
	for {
		latest, changed, closed := v.state()
		if latest != nil && latest != sent {
			latest.once.Do(latest.encode)
			if latest.err != nil {
				return
			}
			rc.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if _, err := fmt.Fprintf(w, "--%s\r\nContent-Type: image/jpeg\r\nContent-Length: %d\r\nX-Frame-ID: %d\r\n\r\n", boundary, len(latest.jpeg), latest.frame.Id); err != nil {
				return
			}
			if _, err := w.Write(latest.jpeg); err != nil {
				return
			}
			if _, err := w.Write([]byte("\r\n")); err != nil {
				return
			}
			if err := rc.Flush(); err != nil {
				return
			}
			rc.SetWriteDeadline(time.Time{})
			sent = latest
		}
		if closed {
			fmt.Fprintf(w, "--%s--\r\n", boundary)
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-changed:
		}
	}
}

func (v *viewFrame) encode() {
	f := v.frame
	rect := image.Rect(0, 0, int(f.Width), int(f.Height))
	gray := &image.Gray{Pix: f.Gray8, Stride: rect.Dx(), Rect: rect}
	var img image.Image = gray
	if boxes := v.result.GetDetections(); len(boxes) > 0 {
		overlay := image.NewRGBA(rect)
		draw.Draw(overlay, rect, gray, image.Point{}, draw.Src)
		line := image.NewUniform(color.RGBA{R: 255, G: 209, B: 37, A: 255})
		for _, b := range boxes {
			if b == nil {
				continue
			}
			box := image.Rect(int(b.XMin), int(b.YMin), int(b.XMax), int(b.YMax)).Intersect(rect)
			if box.Empty() {
				continue
			}
			drawOutline(overlay, box.Inset(-1), image.Black)
			drawOutline(overlay, box, line)
			if box.Dx() > 5 && box.Dy() > 5 {
				drawOutline(overlay, box.Inset(1), line)
			}
		}
		img = overlay
	}
	var out bytes.Buffer
	v.err = jpeg.Encode(&out, img, &jpeg.Options{Quality: 90})
	v.jpeg = out.Bytes()
}

func drawOutline(dst *image.RGBA, box image.Rectangle, ink image.Image) {
	x, y, r, s := box.Min.X, box.Min.Y, box.Max.X, box.Max.Y
	for _, edge := range []image.Rectangle{image.Rect(x, y, r, y+1), image.Rect(x, s-1, r, s), image.Rect(x, y, x+1, s), image.Rect(r-1, y, r, s)} {
		draw.Draw(dst, edge, ink, image.Point{}, draw.Src)
	}
}
