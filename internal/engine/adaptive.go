package engine

import (
	"math"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
)

// updateGyro is called under the engine lock. The middle range retains the
// previous mode to avoid rapidly switching on noisy sensor readings.
func (e *Engine) updateGyro(frame *pb.Frame) {
	if e.config.GyroHighThreshold == 0 || frame.Imu == nil {
		return
	}
	gyro := math.Abs(float64(frame.Imu.GyroZ))
	if math.IsNaN(gyro) || math.IsInf(gyro, 0) {
		return
	}
	if gyro > e.config.GyroHighThreshold {
		e.adaptiveBatch, e.highVelocity = 1, true
	} else if gyro < e.config.GyroLowThreshold {
		e.adaptiveBatch, e.highVelocity = 4, false
	}
}

// batchTarget is called while holding the engine lock.
func (e *Engine) batchTarget() int {
	if e.queue.len() > 0 && e.queue.highest.frames[0].urgent {
		return 1
	}
	if e.adaptiveBatch > 0 {
		return e.adaptiveBatch
	}
	return e.settings.BatchSize
}

// visualChange compares consecutive submitted frames, including frames the
// motion gate rejects. A large change in the lower center bypasses it.
func (e *Engine) visualChange(frame *pb.Frame) (float64, bool, bool) {
	width, height := int(frame.Width), int(frame.Height)
	if width < 3 || height < 3 || int64(width)*int64(height) > 16<<20 || len(frame.Gray8) != width*height {
		e.previousGray = nil
		return 0, false, false
	}
	var score float64
	surprise, compared := false, false
	if len(e.previousGray) == len(frame.Gray8) && e.previousWidth == frame.Width && e.previousHeight == frame.Height {
		compared = true
		sum, weights, roiSum, roiCount := 0, 0, 0, 0
		for y := 0; y < height; y++ {
			for x := 0; x < width; x++ {
				i := y*width + x
				d := int(frame.Gray8[i]) - int(e.previousGray[i])
				if d < 0 {
					d = -d
				}
				weight := 1
				if x >= width/3 && x < 2*width/3 && y >= height/3 && y < 2*height/3 {
					weight = 3
				}
				sum += d * weight
				weights += weight
				if x >= width/3 && x < 2*width/3 && y >= 2*height/3 {
					roiSum += d
					roiCount++
				}
			}
		}
		score = float64(sum) / float64(weights)
		surprise = roiCount > 0 && float64(roiSum)/float64(roiCount) >= 35
	}
	e.previousGray = append(e.previousGray[:0], frame.Gray8...)
	e.previousWidth, e.previousHeight = frame.Width, frame.Height
	return score, surprise, compared
}
