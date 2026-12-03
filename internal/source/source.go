// Package source supplies immutable, timestamped camera frames to the scheduler.
package source

import (
	"context"
	"fmt"
	"io"
	"math"
	"time"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
	"github.com/voixy25/robot-scheduler/internal/sim"
)

// FrameSource yields frames in capture order. One caller owns Next and Close.
type FrameSource interface {
	Next(context.Context) (*Sample, error)
	Close() error
}

// Sample keeps the wire representation alongside unmodified camera input.
// MonoNS is elapsed time on the host's monotonic clock since source startup.
type Sample struct {
	Frame        *pb.Frame    `json:"frame"`
	MonoNS       int64        `json:"mono_ns"`
	Motion       float64      `json:"motion"`
	MotionSource string       `json:"motion_source"`
	Raw          []byte       `json:"raw"`
	RawFormat    string       `json:"raw_format"`
	IMUWindow    []IMUReading `json:"imu_window,omitempty"`
}

type synthetic struct {
	remaining int
	id        uint64
	epoch     time.Time
	period    time.Duration
}

func NewSynthetic(count, rate int) (FrameSource, error) {
	if count < 1 || rate < 1 || rate > sim.MaxRate {
		return nil, fmt.Errorf("positive frame count and rate in [1,%d] required", sim.MaxRate)
	}
	return &synthetic{remaining: count, period: time.Second / time.Duration(rate)}, nil
}

func (s *synthetic) Next(ctx context.Context) (*Sample, error) {
	if s.remaining == 0 {
		return nil, io.EOF
	}
	if s.epoch.IsZero() {
		s.epoch = time.Now()
	}
	if err := waitUntil(ctx, s.epoch.Add(time.Duration(s.id)*s.period)); err != nil {
		return nil, err
	}
	now := time.Now()
	s.id++
	s.remaining--
	frame := sim.Frame(s.id, now)
	ns := now.Sub(s.epoch).Nanoseconds()
	imu := frame.Imu
	reading := IMUReading{MonoNS: ns, AccelX: imu.AccelX, AccelY: imu.AccelY, AccelZ: imu.AccelZ, GyroX: imu.GyroX, GyroY: imu.GyroY, GyroZ: imu.GyroZ}
	return &Sample{Frame: frame, MonoNS: ns, Motion: math.Abs(float64(imu.GyroZ)), MotionSource: "imu", Raw: frame.Gray8, RawFormat: "gray8", IMUWindow: []IMUReading{reading}}, nil
}

func (s *synthetic) Close() error { s.remaining = 0; return nil }

func waitUntil(ctx context.Context, when time.Time) error {
	if d := time.Until(when); d > 0 {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	}
	return ctx.Err()
}
