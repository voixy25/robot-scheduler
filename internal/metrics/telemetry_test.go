package metrics

import (
	"strings"
	"testing"
	"time"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
	"github.com/voixy25/robot-scheduler/internal/runstate"
	"github.com/voixy25/robot-scheduler/internal/transport"
)

func TestMetricsExposeTelemetryIMUAndConfiguredThreshold(t *testing.T) {
	m := New()
	rec, err := runstate.New(runstate.Info{}, 1)
	if err != nil {
		t.Fatal(err)
	}
	temp, load := 55.0, 0.5
	sample := transport.Telemetry{InferenceDuration: 30 * time.Millisecond, CPUTemperatureC: &temp, GPULoad: &load}
	rec.ObserveTelemetry(sample)
	rec.ObserveFrame("imu", 2, &pb.Imu{GyroZ: 1.5, AccelZ: 9.75}, true)
	rec.SetConfiguredThreshold(24)
	m.ObserveTelemetry(sample)
	m.SetRunSource(rec.Snapshot)

	body := scrape(t, m)
	for _, want := range []string{
		"robot_scheduler_inference_duration_seconds_count 1",
		"robot_scheduler_inference_duration_last_seconds 0.03",
		"robot_scheduler_detector_cpu_temperature_celsius 55",
		"robot_scheduler_detector_gpu_load_ratio 0.5",
		"robot_scheduler_motion_threshold_configured 24",
		`robot_scheduler_imu_gyro_radians_per_second{axis="z"} 1.5`,
		`robot_scheduler_imu_accel_meters_per_second_squared{axis="z"} 9.75`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	// Unavailable sensors are omitted, not exported as zero.
	for _, absent := range []string{"robot_scheduler_detector_gpu_temperature_celsius ", "robot_scheduler_detector_cpu_load_ratio "} {
		if strings.Contains(body, absent) {
			t.Errorf("unexpected %q", absent)
		}
	}
}

func TestMetricsWithoutRunSourceOmitRunGauges(t *testing.T) {
	body := scrape(t, New())
	if strings.Contains(body, "robot_scheduler_motion_threshold_configured ") {
		t.Fatal("idle scrape must not report a configured threshold")
	}
}
