package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"

	pb "example.com/robot-scheduler/gen/perception/v1"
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

func TestCommandCompletes(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := grpc.NewServer()
	pb.RegisterDetectorServer(s, echoDetector{})
	go s.Serve(l)
	defer s.Stop()
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"-addr", l.Addr().String(), "-frames", "3", "-rate", "500"}, &stdout, &stderr)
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
	code := run(context.Background(), []string{"-addr", addr, "-frames", "1", "-timeout", "10ms", "-attempts", "1"}, &out, &diag)
	if code != 1 || !strings.Contains(out.String(), `"failed":1`) {
		t.Fatalf("code %d, result %s", code, out.String())
	}
}
