// Package sim generates a repeatable, synchronized camera and IMU stream.
package sim

import (
	"context"
	"fmt"
	"math"
	"time"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
)

const Width, Height = 64, 48
const MaxRate = 10000

// Frame places an 8x8 target in a moving scene. Every tenth exposure is blank.
func Frame(id uint64, capture time.Time) *pb.Frame {
	pixels := make([]byte, Width*Height)
	if id%10 != 0 {
		x, y := int(id*3%(Width-7)), int(id*2%(Height-7))
		for row := y; row < y+8; row++ {
			for col := x; col < x+8; col++ {
				pixels[row*Width+col] = 240
			}
		}
	}
	phase := float64(id%120) * (2 * math.Pi / 120)
	return &pb.Frame{
		Id: id, CapturedUnixNano: capture.UnixNano(), Width: Width, Height: Height, Gray8: pixels,
		Imu: &pb.Imu{AccelX: float32(math.Cos(phase)), AccelY: float32(math.Sin(phase)),
			AccelZ: 9.81, GyroX: 0.1, GyroZ: float32(3 * math.Sin(phase))},
	}
}

// Stream offers the first frame immediately. Arrival times advance independently
// of inference. After an OS scheduling delay the generator catches up to its clock.
func Stream(ctx context.Context, count, rate int, submit func(*pb.Frame)) error {
	if count < 1 || rate < 1 || rate > MaxRate || submit == nil {
		return fmt.Errorf("frames must be positive, rate must be 1..%d Hz, and submit must be set", MaxRate)
	}
	period := time.Second / time.Duration(rate)
	next := time.Now()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for i := 0; i < count; i++ {
		if wait := time.Until(next); wait > 0 {
			timer.Reset(wait)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		submit(Frame(uint64(i)+1, time.Now()))
		next = next.Add(period)
	}
	return nil
}
