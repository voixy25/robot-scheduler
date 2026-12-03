package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
	"google.golang.org/grpc"
)

type echoDetector struct{ pb.UnimplementedDetectorServer }

func (echoDetector) Infer(_ context.Context, req *pb.BatchRequest) (*pb.BatchReply, error) {
	out := &pb.BatchReply{}
	for _, f := range req.Frames {
		out.Results = append(out.Results, &pb.FrameResult{
			FrameId: f.Id,
			Detections: []*pb.Detection{{
				Label: "edge", Score: 1, XMax: 8, YMax: 8,
			}},
		})
	}
	return out, nil
}

func startEchoDetector(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := grpc.NewServer()
	pb.RegisterDetectorServer(s, echoDetector{})
	go s.Serve(l)
	t.Cleanup(s.Stop)
	return l.Addr().String()
}

func TestCommandCompletes(t *testing.T) {
	addr := startEchoDetector(t)
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"-addr", addr, "-frames", "3", "-rate", "500"}, &stdout, &stderr)
	var out struct {
		Completed  uint64
		Submitted  uint64
		Detections uint64
		FPS        float64 `json:"completed_fps"`
		Example    struct {
			FrameID    uint64 `json:"frame_id"`
			Detections []struct {
				XMin *uint32 `json:"x_min"`
				YMin *uint32 `json:"y_min"`
				XMax uint32  `json:"x_max"`
				YMax uint32  `json:"y_max"`
			}
		}
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatal(err, stderr.String())
	}
	if code != 0 || out.Completed != 3 || out.Submitted != 3 || out.Detections != 3 || out.FPS <= 0 {
		t.Fatalf("code=%d output=%s", code, stdout.String())
	}
	if out.Example.FrameID < 1 || out.Example.FrameID > 3 || len(out.Example.Detections) != 1 {
		t.Fatalf("missing detection example in %s", stdout.String())
	}
	box := out.Example.Detections[0]
	if box.XMin == nil || *box.XMin != 0 || box.YMin == nil || *box.YMin != 0 || box.XMax != 8 || box.YMax != 8 {
		t.Fatalf("expected all coordinates for box at the origin in %s", stdout.String())
	}
}

func TestCompletedFPS(t *testing.T) {
	for _, test := range []struct {
		name      string
		completed uint64
		elapsed   float64
		want      float64
	}{
		{name: "zero elapsed with no frames"},
		{name: "zero elapsed with frames", completed: 3},
		{name: "negative elapsed", completed: 3, elapsed: -2},
		{name: "positive elapsed", completed: 3, elapsed: 2, want: 1.5},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := completedFPS(test.completed, test.elapsed); got != test.want {
				t.Fatalf("completed FPS = %v, want %v", got, test.want)
			}
		})
	}
}

func TestCommandRejectsBadFlags(t *testing.T) {
	for _, args := range [][]string{{"-frames", "0"}, {"-rate", "0"}, {"-batch", "33"}, {"-attempts", "0"}, {"extra"}, {"-unknown"}} {
		var out, diag bytes.Buffer
		if code := run(context.Background(), args, &out, &diag); code != 2 || diag.Len() == 0 {
			t.Fatalf("%v: code %d, diagnostics %q", args, code, diag.String())
		}
	}
}

func TestCommandReportsOutage(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	var out, diag bytes.Buffer
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	code := run(ctx, []string{"-addr", addr, "-frames", "1", "-timeout", "10ms", "-attempts", "1", "--web", "127.0.0.1:0"}, &out, &diag)
	if code != 1 || !strings.Contains(out.String(), `"failed":1`) {
		t.Fatalf("code %d, result %s", code, out.String())
	}
}

func TestSourceOptions(t *testing.T) {
	for _, test := range []struct {
		args      []string
		frames    int
		wantError bool
	}{
		{nil, 60, false},
		{[]string{"--source", "live", "--camera", "webcam:0"}, 0, false},
		{[]string{"--source", "replay", "--replay", "demo", "--frames", "2"}, 2, false},
		{[]string{"--source", "live"}, 0, true},
		{[]string{"--source", "replay"}, 0, true},
		{[]string{"--source", "bad"}, 0, true},
		{[]string{"--imu", "udp://localhost:9001"}, 0, true},
	} {
		var diag bytes.Buffer
		o, err := parse(test.args, &diag)
		if (err != nil) != test.wantError || err == nil && (o.frames != test.frames || o.engine.BatchSize != 1) {
			t.Errorf("%v: frames %d batch %d error %v", test.args, o.frames, o.engine.BatchSize, err)
		}
	}
}

func TestWebListenerRequiresLoopback(t *testing.T) {
	for _, addr := range []string{"0.0.0.0:0", "[::]:0", ":0", "192.0.2.1:0"} {
		if l, err := listenLocal(addr, false); err == nil {
			l.Close()
			t.Errorf("accepted %q", addr)
		}
	}
	l, err := listenLocal("localhost:0", false)
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
}

type commandWrites chan string

func (c commandWrites) Write(p []byte) (int, error) {
	c <- string(p)
	return len(p), nil
}

func TestExplicitDashboardServesAfterFinalReport(t *testing.T) {
	addr := startEchoDetector(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	stdout, stderr := make(commandWrites, 2), make(commandWrites, 4)
	done := make(chan int, 1)
	go func() {
		done <- run(ctx, []string{"--frames", "3", "--rate", "500", "--addr", addr, "--web", "127.0.0.1:0"}, stdout, stderr)
	}()
	var address string
	select {
	case line := <-stderr:
		address = strings.TrimSpace(strings.TrimPrefix(line, "Dashboard "))
	case <-ctx.Done():
		t.Fatal("dashboard never started")
	}
	select {
	case line := <-stdout:
		var result report
		if err := json.Unmarshal([]byte(line), &result); err != nil || result.Completed != 3 {
			t.Fatalf("report: %s (%v)", line, err)
		}
	case <-ctx.Done():
		t.Fatal("missing final report")
	}
	select {
	case code := <-done:
		t.Fatalf("dashboard quit after capture with code %d", code)
	case line := <-stderr:
		if !strings.Contains(line, "Ctrl-C") {
			t.Fatalf("unexpected viewer status: %s", line)
		}
	case <-ctx.Done():
		t.Fatal("missing viewer status")
	}
	client := http.Client{Timeout: time.Second}
	response, err := client.Get(address + "/stats")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("stats: %s", response.Status)
	}
	for _, feed := range []string{"/playback.mjpg", "/playback.mjpg?view=capture"} {
		checkBrowserReplay(t, &client, address+feed)
	}
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("closing finished dashboard: %d", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("dashboard did not stop")
	}
	if len(stdout) != 0 {
		t.Fatal("duplicate final report")
	}
}

func TestExplicitDashboardExitOnFinish(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	addr := startEchoDetector(t)
	args := []string{"--addr", addr, "--web", "127.0.0.1:0", "--web-exit-on-finish", "--frames", "1"}
	if code := run(ctx, args, io.Discard, io.Discard); code != 0 || ctx.Err() != nil {
		t.Fatalf("expected automatic exit, got code %d, context %v", code, ctx.Err())
	}
}

func checkBrowserReplay(t *testing.T, client *http.Client, url string) {
	t.Helper()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	media, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if resp.StatusCode != 200 || err != nil || media != "multipart/x-mixed-replace" {
		t.Fatalf("%s: %s (%s)", url, resp.Status, media)
	}
	parts := multipart.NewReader(resp.Body, params["boundary"])
	for _, id := range []string{"1", "2", "3"} {
		part, err := parts.NextPart()
		if err != nil {
			t.Fatalf("missing frame %s: %v", id, err)
		}
		if got := part.Header.Get("X-Frame-ID"); got != id {
			t.Fatalf("got frame %q, want %q", got, id)
		}
	}
	if _, err := parts.NextPart(); err != io.EOF {
		t.Fatalf("expected end of clip, got %v", err)
	}
}

func TestWebListenerAllowsLANWithOptIn(t *testing.T) {
	l, err := listenLocal("0.0.0.0:0", true)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if len(lanURLs(l, "http")) == 0 {
		t.Log("no LAN interface found; URL list empty")
	}
}
