package engine

import (
	"context"
	"testing"
	"time"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
)

func TestGyroChangesBatchAndQueueLimit(t *testing.T) {
	e := newTestEngine(t, Config{QueueSize: 8, BatchSize: 2, Workers: 1, GyroLowThreshold: 0.5, GyroHighThreshold: 2}, func(context.Context, []*pb.Frame) (int, error) { return 0, nil })
	e.SubmitMotion(testFrame(1, .2), 1, 0)
	if e.batchTarget() != 4 {
		t.Fatalf("low gyro batch: %d", e.batchTarget())
	}
	e.SubmitMotion(testFrame(2, 1), 1, time.Millisecond)
	if e.batchTarget() != 4 {
		t.Fatalf("middle gyro should retain batch")
	}
	e.SubmitMotion(testFrame(3, -3), 1, 2*time.Millisecond)
	if e.batchTarget() != 1 || e.queue.len() != 1 || e.queue.oldest.frame.Id != 3 {
		t.Fatalf("high gyro batch=%d queue=%d", e.batchTarget(), e.queue.len())
	}
	e.SubmitMotion(testFrame(4, .1), 1, 3*time.Millisecond)
	if e.batchTarget() != 4 {
		t.Fatalf("low gyro did not restore batching")
	}
}

func TestSurpriseBypassesMotionGateAndQueue(t *testing.T) {
	e := newTestEngine(t, Config{QueueSize: 2, BatchSize: 4, Workers: 1, BatchWait: time.Hour}, func(context.Context, []*pb.Frame) (int, error) { return 0, nil })
	if err := e.SetSettings(Settings{BatchSize: 4, MotionThreshold: 100, MaxDropIntervalMS: 1000}); err != nil {
		t.Fatal(err)
	}
	frame := func(id uint64, surprise bool) *pb.Frame {
		gray := make([]byte, 90*90)
		if surprise {
			for y := 60; y < 90; y++ {
				for x := 30; x < 60; x++ {
					gray[y*90+x] = 255
				}
			}
		}
		return &pb.Frame{Id: id, Width: 90, Height: 90, Gray8: gray}
	}
	e.SubmitMotion(frame(1, false), 0, 0)
	e.SubmitMotion(frame(2, true), 0, time.Millisecond)
	if e.queue.len() != 2 || !e.queue.highest.frames[0].urgent {
		t.Fatal("surprise did not bypass gate and priority queue")
	}
	if e.batchTarget() != 1 {
		t.Fatal("surprise should dispatch immediately")
	}
}

func TestVisualMotionWithStationaryIMU(t *testing.T) {
	e := newTestEngine(t, Config{QueueSize: 8, BatchSize: 1, Workers: 1, GyroLowThreshold: .5, GyroHighThreshold: 2}, func(context.Context, []*pb.Frame) (int, error) { return 0, nil })
	if err := e.SetSettings(Settings{BatchSize: 1, MotionThreshold: 10, MaxDropIntervalMS: 1000}); err != nil {
		t.Fatal(err)
	}
	frame := func(id uint64, changed bool) *pb.Frame {
		gray := make([]byte, 90*90)
		if changed {
			for y := 35; y < 55; y++ {
				for x := 35; x < 55; x++ {
					gray[y*90+x] = 255
				}
			}
		}
		return &pb.Frame{Id: id, Width: 90, Height: 90, Gray8: gray, Imu: &pb.Imu{}}
	}
	e.SubmitMotionWithIMU(frame(1, false), 0, 0, true)
	e.SubmitMotionWithIMU(frame(2, true), 0, time.Millisecond, true)
	if e.queue.len() != 2 {
		t.Fatalf("stationary IMU suppressed visual change: queued %d", e.queue.len())
	}
	if e.queue.highest.frames[0].urgent {
		t.Fatal("central change outside lower third should use weighted motion, not surprise")
	}
}
