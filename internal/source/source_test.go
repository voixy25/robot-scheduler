package source

import (
	"bytes"
	"context"
	"errors"
	"image"

	"image/jpeg"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
)

func TestRecordReplay(t *testing.T) {
	for _, folder := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "take.rsf")
		if folder {
			path = filepath.Join(t.TempDir(), "take")
		}
		src, err := NewSynthetic(3, 1000)
		if err != nil {
			t.Fatal(err)
		}
		rec, err := NewRecorder(path)
		if err != nil {
			t.Fatal(err)
		}
		var original []*Sample
		for {
			s, err := src.Next(context.Background())
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := rec.Write(s); err != nil {
				t.Fatal(err)
			}
			original = append(original, s)
		}
		if err := rec.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := NewRecorder(path); err == nil {
			t.Fatal("overwrote recording")
		}
		replay, err := NewReplay(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range original {
			got, err := replay.Next(context.Background())
			if err != nil || !proto.Equal(w.Frame, got.Frame) || !bytes.Equal(w.Raw, got.Raw) ||
				w.RawFormat != got.RawFormat || w.MonoNS != got.MonoNS || w.Motion != got.Motion ||
				w.MotionSource != got.MotionSource || !reflect.DeepEqual(w.IMUWindow, got.IMUWindow) {
				t.Fatalf("roundtrip = %v, %v", got, err)
			}
		}
		if _, err := replay.Next(context.Background()); err != io.EOF {
			t.Fatal(err)
		}
		replay.Close()
	}
}

func TestCorruptOrPartialRecording(t *testing.T) {
	path := filepath.Join(t.TempDir(), "take.rsf")
	rec, err := NewRecorder(path)
	if err != nil {
		t.Fatal(err)
	}
	src, _ := NewSynthetic(1, 1)
	s, _ := src.Next(context.Background())
	if err := rec.Write(s); err != nil {
		t.Fatal(err)
	}
	if err := rec.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func([]byte) []byte{
		func(p []byte) []byte { return p[:len(p)-1] },
		func(p []byte) []byte { p[len(p)/2] ^= 1; return p },
	} {
		if err := os.WriteFile(path, mutate(bytes.Clone(data)), 0600); err != nil {
			t.Fatal(err)
		}
		rep, err := NewReplay(path)
		if err != nil {
			t.Fatal(err)
		}
		for err == nil {
			_, err = rep.Next(context.Background())
		}
		rep.Close()
		if errors.Is(err, io.EOF) {
			t.Fatalf("corruption reported EOF: %v", err)
		}
	}
}

func TestIMUWindows(t *testing.T) {
	var b imuBuffer
	for _, ns := range []int64{5, 10, 20, 25} {
		b.append(IMUReading{MonoNS: ns, GyroZ: float32(ns)})
	}
	items := b.window(5, 20)
	if len(items) != 2 || items[0].MonoNS != 10 || items[1].MonoNS != 20 || average(items).GyroZ != 15 {
		t.Fatalf("window: %v", items)
	}
	if items = b.window(20, 40); len(items) != 1 || items[0].MonoNS != 25 {
		t.Fatalf("remaining %v", items)
	}
}

func jpegFrame(t *testing.T, gray uint8) []byte {
	t.Helper()
	img := image.NewGray(image.Rect(0, 0, 320, 160))
	for i := range img.Pix {
		img.Pix[i] = gray
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestLiveMotionAndCameraResize(t *testing.T) {
	white, black := jpegFrame(t, 255), jpegFrame(t, 0)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := multipart.NewWriter(w)
		w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary="+m.Boundary())
		for _, jpg := range [][]byte{black, white} {
			p, err := m.CreatePart(textproto.MIMEHeader{"Content-Type": {"image/jpeg"}})
			if err != nil {
				return
			}
			if _, err = p.Write(jpg); err != nil {
				return
			}
		}
		m.Close()
	}))
	defer server.Close()
	src, err := NewLive(server.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	a, err := src.Next(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	b, err := src.Next(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if a.Motion != 0 || b.Motion != 255 || b.MotionSource != "visual" || b.Frame.Width != 256 || b.Frame.Height != 128 ||
		!bytes.Equal(b.Raw, white) || b.Frame.Imu == nil || b.MonoNS < a.MonoNS || b.Frame.Gray8[0] != 255 {
		t.Fatalf("unexpected live frames %v %v %v", a.Motion, b.Motion, b.Frame.Width)
	}
	if _, err := src.Next(context.Background()); err != io.EOF {
		t.Fatal(err)
	}
}

func TestSyntheticCancellation(t *testing.T) {
	src, err := NewSynthetic(2, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	_, _ = src.Next(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	if _, err := src.Next(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if _, err := NewSynthetic(-1, 1); err == nil {
		t.Fatal("invalid count")
	}

}

func TestVisualDifferenceWeightsCenter(t *testing.T) {
	previous := make([]byte, 64*64)
	center := make([]byte, 64*64)
	corner := make([]byte, 64*64)
	for y := 0; y < 10; y++ {
		for x := 0; x < 10; x++ {
			corner[y*64+x] = 255
			center[(y+27)*64+x+27] = 255
		}
	}
	if visualDifference(previous, center) <= visualDifference(previous, corner) {
		t.Fatal("center changes should have greater weight")
	}
}
