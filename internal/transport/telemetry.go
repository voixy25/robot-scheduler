package transport

import (
	"math"
	"strconv"
	"time"

	"google.golang.org/grpc/metadata"
)

// Telemetry contains one successful detector call's inference duration and
// available hardware readings. A nil reading means the sensor is unavailable.
type Telemetry struct {
	InferenceDuration time.Duration
	CPUTemperatureC   *float64
	GPUTemperatureC   *float64
	CPULoad           *float64 // one-minute load average divided by CPU count
	GPULoad           *float64 // fraction of time busy, 0 to 1
}

func parseTelemetry(md metadata.MD) (Telemetry, bool) {
	read := func(key string) *float64 {
		values := md.Get(key)
		if len(values) != 1 {
			return nil
		}
		n, err := strconv.ParseFloat(values[0], 64)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
			return nil
		}
		return &n
	}
	seconds := read("inference-duration-seconds")
	if seconds == nil || *seconds < 0 || *seconds > float64(math.MaxInt64)/float64(time.Second) {
		return Telemetry{}, false
	}
	t := Telemetry{
		InferenceDuration: time.Duration(*seconds * float64(time.Second)),
		CPUTemperatureC:   read("cpu-temperature-c"), GPUTemperatureC: read("gpu-temperature-c"),
		CPULoad: read("cpu-load"), GPULoad: read("gpu-load"),
	}
	if t.CPULoad != nil && *t.CPULoad < 0 {
		t.CPULoad = nil
	}
	if t.GPULoad != nil && (*t.GPULoad < 0 || *t.GPULoad > 1) {
		t.GPULoad = nil
	}
	return t, true
}
