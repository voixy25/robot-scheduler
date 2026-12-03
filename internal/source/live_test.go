package source

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/websocket"
	"google.golang.org/protobuf/proto"
)

const imuPacket = `{"accel_x":1,"accel_y":2,"accel_z":3,"gyro_x":4,"gyro_y":5,"gyro_z":-6}`

func TestLiveIMUAndRecordedOutput(t *testing.T) {
	for _, transport := range []string{"udp", "ws"} {
		t.Run(transport, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			jpg := jpegFrame(t, 100)
			camera := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writer := multipart.NewWriter(w)
				w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary="+writer.Boundary())
				part, _ := writer.CreatePart(textproto.MIMEHeader{"Content-Type": {"image/jpeg"}})
				part.Write(jpg)
				writer.Close()
			}))
			defer camera.Close()
			var address string
			switch transport {
			case "udp":
				sock, err := net.ListenPacket("udp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				address = "udp://" + sock.LocalAddr().String()
				sock.Close()
			case "ws":
				ws := httptest.NewServer(websocket.Handler(func(c *websocket.Conn) {
					_ = websocket.Message.Send(c, imuPacket)
					var done string
					_ = websocket.Message.Receive(c, &done)
				}))
				defer ws.Close()
				address = "ws" + strings.TrimPrefix(ws.URL, "http")
			}
			src, err := NewLive(camera.URL, address)
			if err != nil {
				t.Fatal(err)
			}
			defer src.Close()
			if transport == "udp" {
				conn, err := net.Dial("udp", strings.TrimPrefix(address, "udp://"))
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				if _, err := io.WriteString(conn, imuPacket); err != nil {
					t.Fatal(err)
				}
			}
			buffer := &src.(*live).imu
			for {
				buffer.mu.Lock()
				size := len(buffer.items)
				buffer.mu.Unlock()
				if size > 0 {
					break
				}
				if err := waitUntil(ctx, time.Now().Add(time.Millisecond)); err != nil {
					t.Fatal(err)
				}
			}
			frame, err := src.Next(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if frame.MotionSource != "visual" || frame.Motion != 0 || len(frame.IMUWindow) != 1 || frame.Frame.Imu.AccelZ != 3 || frame.Frame.Imu.GyroZ != -6 {
				t.Fatalf("IMU mismatch: %v", frame.IMUWindow)
			}
			path := filepath.Join(t.TempDir(), "live.rsf")
			rec, err := NewRecorder(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := rec.Write(frame); err != nil {
				t.Fatal(err)
			}
			if err := rec.Close(); err != nil {
				t.Fatal(err)
			}
			replay, err := NewReplay(path)
			if err != nil {
				t.Fatal(err)
			}
			defer replay.Close()
			got, err := replay.Next(ctx)
			if err != nil || !proto.Equal(got.Frame, frame.Frame) || !bytes.Equal(got.Raw, jpg) ||
				got.RawFormat != "jpeg" || got.MotionSource != frame.MotionSource || got.MonoNS != frame.MonoNS ||
				frame.Motion != got.Motion || !reflect.DeepEqual(frame.IMUWindow, got.IMUWindow) {
				t.Fatalf("live roundtrip error: %v", err)
			}
		})
	}
}

func TestUnavailableIMUAndInvalidCamera(t *testing.T) {
	for _, pair := range [][2]string{{"broken", ""}, {"webcam:", ""}, {"http://cam", "tcp://localhost:20"}, {"http://cam", "udp://127.0.0.1:1/path"}, {"http://cam", "ws:///path"}} {
		if s, err := NewLive(pair[0], pair[1]); err == nil {
			s.Close()
			t.Fatalf("accepted %v", pair)
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "missing", 404) }))
	defer server.Close()
	s, err := NewLive(server.URL, "ws://127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Next(context.Background()); err == nil {
		t.Fatal("accepted HTTP error")
	}
	var b imuBuffer
	for _, s := range []string{"bad", `{"gyro_z":6}`} {
		b.receive([]byte(s), time.Now())
	}
	if len(b.items) != 0 {
		t.Fatal("invalid IMU packets accepted")
	}
}

func TestLiveCancellationInterruptsStream(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary=example")
		fmt.Fprint(w, "--example\r\nContent-Type: image/jpeg\r\n\r\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	src, err := NewLive(server.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := src.Next(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline, got %v", err)
	}
}

func TestMJPEGDoesNotWaitForNextFrame(t *testing.T) {
	jpg := jpegFrame(t, 100)
	next := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writer := multipart.NewWriter(w)
		w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary="+writer.Boundary())
		for i := 0; i < 2; i++ {
			p, _ := writer.CreatePart(textproto.MIMEHeader{"Content-Type": {"image/jpeg"}, "Content-Length": {strconv.Itoa(len(jpg))}})
			p.Write(jpg)
			w.(http.Flusher).Flush()
			if i == 0 {
				select {
				case <-next:
				case <-r.Context().Done():
					return
				}
			}
		}
		writer.Close()
	}))
	defer server.Close()
	src, err := NewLive(server.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	first, err := src.Next(ctx)
	if err != nil || first.MotionSource != "visual" {
		t.Fatalf("first part delayed beyond its content: %v", err)
	}
	live := src.(*live)
	live.imu.receive([]byte(imuPacket), live.epoch)
	close(next)
	second, err := src.Next(ctx)
	if err != nil || second.MotionSource != "visual" || second.IMUWindow[0].MonoNS <= first.MonoNS {
		t.Fatalf("wrong IMU window: %v", err)
	}
}

func TestGrayPixelsUsesYCbCrLuminance(t *testing.T) {
	full := image.NewYCbCr(image.Rect(0, 0, 8, 8), image.YCbCrSubsampleRatio420)
	img := full.SubImage(image.Rect(2, 1, 6, 5)).(*image.YCbCr)
	for i := range full.Y {
		full.Y[i] = byte(i * 3)
	}
	for i := range full.Cb {
		full.Cb[i], full.Cr[i] = 255, 0
	}

	want := []byte{30, 36, 78, 84}
	if got := grayPixels(img, 2, 2); !bytes.Equal(got, want) {
		t.Fatalf("gray pixels = %v, want luminance %v", got, want)
	}
}

func TestAVFoundationRequestsSupportedCaptureMode(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("AVFoundation is a macOS input device")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ffmpeg"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	src, err := NewLive("webcam:0", "")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	camera := src.(*live)
	if err := camera.open(); err != nil {
		t.Fatal(err)
	}
	args := strings.Join(camera.process.Args, " ")
	if !strings.Contains(args, "-f avfoundation -pixel_format nv12 -framerate 30 -i 0") {
		t.Fatalf("expected NV12 at 30 fps in AVFoundation input, got %s", args)
	}
	if !strings.Contains(strings.Split(args, "-i 0")[1], "-fps_mode passthrough") {
		t.Fatalf("expected one output per input frame, got %s", args)
	}
}

func TestWebcamProcessLifecycle(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("no supported webcam driver")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	path := filepath.Join(dir, "ffmpeg")
	for _, test := range []struct {
		script  string
		wantErr bool
	}{
		{"exit 15", true}, {"exec sleep 600", false},
	} {
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+test.script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
		src, err := NewLive("webcam:0", "")
		if err != nil {
			t.Fatal(err)
		}
		timeout := 100 * time.Millisecond
		if test.wantErr {
			timeout = 3 * time.Second
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		_, err = src.Next(ctx)
		cancel()
		if test.wantErr {
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 15 {
				t.Fatalf("lost ffmpeg exit status: %v", err)
			}
		} else if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("webcam cancellation: %v", err)
		}
		if err := src.Close(); err != nil {
			t.Fatalf("webcam close: %v", err)
		}
		if src.(*live).process != nil {
			t.Fatal("webcam process not reaped")
		}
	}
}

func TestWebcamCloseReportsEncoderFailure(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("no supported webcam driver")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", "exit 15")
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, pipe); err != nil {
		t.Fatal(err)
	}
	src := &live{ctx: ctx, cancel: cancel, process: cmd, body: pipe}
	var exit *exec.ExitError
	if err := src.Close(); !errors.As(err, &exit) || exit.ExitCode() != 15 {
		t.Fatalf("close lost completed encoder's error: %v", err)
	}
}
