package source

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
)

const maxJPEG = 16 << 20
const maxPixels = 16 << 20

// Bound connection setup while letting the caller control the stream's lifetime.
var cameraHTTPClient = &http.Client{
	Transport: &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
	},
}

type live struct {
	camera       string
	ctx          context.Context
	cancel       context.CancelFunc
	epoch        time.Time
	reader       *multipart.Reader
	body         io.ReadCloser
	process      *exec.Cmd
	imu          imuBuffer
	imuDone      chan struct{}
	frameID      uint64
	previousNS   int64
	previousGray []byte
}

// NewLive accepts an HTTP MJPEG stream, a webcam: device name or a file: video
// (for example a phone recording uploaded through the dashboard). FFmpeg is
// used only for local devices and files. The optional IMU address is a UDP listener
// or a WebSocket server; all streams share one host monotonic clock.
func NewLive(camera, imu string) (FrameSource, error) {
	if strings.HasPrefix(camera, "webcam:") {
		if strings.TrimPrefix(camera, "webcam:") == "" {
			return nil, errors.New("webcam device is required")
		}
	} else if path, ok := strings.CutPrefix(camera, "file:"); ok {
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
			return nil, fmt.Errorf("video file %q not readable", path)
		}
	} else {
		u, err := url.ParseRequestURI(camera)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, errors.New("camera must be an HTTP MJPEG URL, webcam:DEVICE or file:PATH")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &live{camera: camera, ctx: ctx, cancel: cancel, epoch: time.Now(), previousNS: -1}
	if err := s.startIMU(imu); err != nil {
		cancel()
		return nil, err
	}
	return s, nil
}

func (s *live) open() error {
	device, webcam := strings.CutPrefix(s.camera, "webcam:")
	if webcam {
		return s.openWebcam(device)
	}
	if path, ok := strings.CutPrefix(s.camera, "file:"); ok {
		if strings.HasPrefix(path, "-") {
			path = "./" + path // Stop FFmpeg reading the path as an option.
		}
		// -re paces decoding at the recording's frame rate, like a moving robot's camera.
		return s.startFFmpeg([]string{"-nostdin", "-hide_banner", "-loglevel", "error", "-re", "-i", path, "-an", "-c:v", "mjpeg"}, "video file")
	}
	req, err := http.NewRequestWithContext(s.ctx, http.MethodGet, s.camera, nil)
	if err != nil {
		return err
	}
	resp, err := cameraHTTPClient.Do(req)
	if err != nil {
		return err
	}
	media, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if resp.StatusCode != http.StatusOK || err != nil || !strings.HasPrefix(media, "multipart/") || params["boundary"] == "" {
		resp.Body.Close()
		return fmt.Errorf("camera returned %s, expected a multipart MJPEG stream (got %q)", resp.Status, resp.Header.Get("Content-Type"))
	}
	s.reader = multipart.NewReader(resp.Body, params["boundary"])
	s.body = resp.Body
	return nil
}

func (s *live) openWebcam(device string) error {
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error"}
	switch runtime.GOOS {
	case "darwin":
		// AVFoundation defaults to 30000/1001 fps, which some Mac cameras reject.
		args = append(args, "-f", "avfoundation", "-pixel_format", "nv12", "-framerate", "30")
	case "linux":
		args = append(args, "-f", "v4l2")
	default:
		return fmt.Errorf("local webcam capture unsupported on %s; use an HTTP MJPEG URL", runtime.GOOS)
	}
	args = append(args, "-i", device, "-an", "-c:v", "mjpeg")
	if runtime.GOOS == "darwin" {
		// AVFoundation timestamps can be irregular. Give each exposure one JPEG.
		args = append(args, "-fps_mode", "passthrough")
	}
	return s.startFFmpeg(args, "webcam")
}

// startFFmpeg runs FFmpeg with the given input arguments and reads its MJPEG output.
func (s *live) startFFmpeg(args []string, what string) error {
	const boundary = "robot-scheduler"
	args = append(args, "-f", "mpjpeg", "-boundary_tag", boundary, "pipe:1")
	cmd := exec.CommandContext(s.ctx, "ffmpeg", args...)
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		out.Close()
		return fmt.Errorf("start %s capture: %w", what, err)
	}
	s.process = cmd
	s.body = out
	s.reader = multipart.NewReader(out, boundary)
	return nil
}

func (s *live) Next(ctx context.Context) (*Sample, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, s.cancel)
	defer stop()
	if s.reader == nil {
		if err := s.open(); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
	}
	part, err := s.reader.NextPart()
	// Stamp the header immediately. Reading the body can span another exposure.
	now := time.Now()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if s.process != nil && errors.Is(err, io.EOF) {
			err = s.process.Wait()
			s.process = nil
			s.body = nil // Wait closes the child stdout pipe.
			if err == nil {
				err = io.EOF
			}
		}
		return nil, err
	}
	raw, err := readJPEG(part)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	mono := now.Sub(s.epoch).Nanoseconds()
	items := s.imu.window(s.previousNS, mono)
	img, err := decodeJPEG(raw)
	if err != nil {
		return nil, err
	}
	gray := grayPixels(img, 64, 64)
	motion := visualDifference(s.previousGray, gray)
	s.previousGray = gray
	s.previousNS = mono
	imu := average(items)
	width, height := img.Bounds().Dx(), img.Bounds().Dy()
	longest := max(width, height)
	if longest > 256 {
		width = max(1, width*256/longest)
		height = max(1, height*256/longest)
	}
	s.frameID++
	frame := &pb.Frame{Id: s.frameID, CapturedUnixNano: now.UnixNano(), Width: uint32(width), Height: uint32(height), Gray8: grayPixels(img, width, height), Imu: imu}
	return &Sample{Frame: frame, MonoNS: mono, Motion: motion, MotionSource: "visual", IMUWindow: items, Raw: raw, RawFormat: "jpeg"}, nil
}

func readJPEG(part *multipart.Part) ([]byte, error) {
	if length := part.Header.Get("Content-Length"); length != "" {
		n, err := strconv.Atoi(length)
		if err != nil || n < 1 || n > maxJPEG {
			return nil, errors.New("invalid MJPEG Content-Length")
		}
		raw := make([]byte, n)
		if _, err := io.ReadFull(part, raw); err != nil {
			return nil, fmt.Errorf("incomplete MJPEG part: %v", err)
		}
		return raw, nil
	}
	// Closing a part drains it. On a size error, close the source instead.
	raw, err := io.ReadAll(io.LimitReader(part, maxJPEG+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxJPEG {
		return nil, errors.New("MJPEG frame exceeds 16 MiB")
	}
	return raw, nil
}

func decodeJPEG(raw []byte) (image.Image, error) {
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > maxPixels {
		return nil, errors.New("camera image exceeds supported pixel count")
	}
	return jpeg.Decode(bytes.NewReader(raw))
}

func grayPixels(img image.Image, width, height int) []byte {
	r := img.Bounds()
	ycbcr, isYCbCr := img.(*image.YCbCr)
	gray := make([]byte, width*height)
	for y := 0; y < height; y++ {
		sy := r.Min.Y + y*r.Dy()/height
		for x := 0; x < width; x++ {
			sx := r.Min.X + x*r.Dx()/width
			if isYCbCr {
				gray[y*width+x] = ycbcr.Y[ycbcr.YOffset(sx, sy)]
			} else {
				gray[y*width+x] = color.GrayModel.Convert(img.At(sx, sy)).(color.Gray).Y
			}
		}
	}
	return gray
}

func visualDifference(previous, current []byte) float64 {
	if len(previous) != 64*64 || len(current) != 64*64 {
		return 0
	}
	sum, weights := 0, 0
	for i, v := range current {
		d := int(v) - int(previous[i])
		if d < 0 {
			d = -d
		}
		weight := 1
		x, y := i%64, i/64
		if x >= 64/3 && x < 2*64/3 && y >= 64/3 && y < 2*64/3 {
			weight = 3
		}
		sum += d * weight
		weights += weight
	}
	return float64(sum) / float64(weights)
}

func (s *live) Close() error {
	s.cancel()
	var err error
	if s.process != nil {
		// Let FFmpeg stop before Wait closes its stdout pipe.
		err = s.process.Wait()
		s.process = nil
		s.body = nil
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signal() == os.Kill {
				err = nil // CommandContext killed the continuous encoder.
			}
		} else if errors.Is(err, context.Canceled) {
			err = nil
		}
	} else if s.body != nil {
		err = s.body.Close()
	}
	if s.imuDone != nil {
		<-s.imuDone
	}
	return err
}
