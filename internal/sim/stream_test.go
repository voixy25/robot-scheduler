package sim

import (
	"bytes"
	"context"
	"testing"
	"time"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
)

func TestSyntheticPixelsAndIMU(t *testing.T) {
	at := time.Unix(100, 25)
	first := Frame(1, at)
	if first.Id != 1 || first.CapturedUnixNano != at.UnixNano() || first.Width != 64 || first.Height != 48 {
		t.Fatalf("bad metadata: %v", first.Id)
	}
	if len(first.Gray8) != 64*48 || bytes.Count(first.Gray8, []byte{240}) != 8*8 {
		t.Fatal("expected one 8x8 bright object")
	}
	next := Frame(2, at)
	if bytes.Equal(first.Gray8, next.Gray8) || first.Imu.GyroZ == next.Imu.GyroZ || first.Imu.AccelZ != 9.81 {
		t.Fatal("position and angular velocity should vary independently of the clock")
	}
	if blank := Frame(10, at); bytes.Count(blank.Gray8, []byte{240}) != 0 {
		t.Fatal("every tenth frame should be empty")
	}
}

func TestStreamPacesAndOrdersFrames(t *testing.T) {
	start := time.Now()
	var seen []uint64
	err := Stream(context.Background(), 3, 100, func(frame *pb.Frame) { seen = append(seen, frame.Id) })
	if err != nil || len(seen) != 3 || seen[0] != 1 || seen[1] != 2 || seen[2] != 3 {
		t.Fatalf("got %v, %v", seen, err)
	}
	if time.Since(start) < 20*time.Millisecond {
		t.Fatal("emitted three frames too early at 100 Hz")
	}
}

func TestStreamValidationAndCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for _, config := range [][2]int{{0, 1}, {1, 0}, {1, 10001}} {
		if err := Stream(ctx, config[0], config[1], func(*pb.Frame) {}); err == nil {
			t.Fatalf("accepted config %v", config)
		}
	}
	var calls int
	err := Stream(ctx, 10, 1, func(*pb.Frame) { calls++; cancel() })
	if calls != 1 || err != context.Canceled {
		t.Fatalf("got %d frames and %v", calls, err)
	}
}
