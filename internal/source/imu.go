package source

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"sync"
	"time"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
	"golang.org/x/net/websocket"
)

// IMUReading uses host monotonic receive time, m/s² and rad/s.
type IMUReading struct {
	MonoNS int64   `json:"mono_ns"`
	AccelX float32 `json:"accel_x"`
	AccelY float32 `json:"accel_y"`
	AccelZ float32 `json:"accel_z"`
	GyroX  float32 `json:"gyro_x"`
	GyroY  float32 `json:"gyro_y"`
	GyroZ  float32 `json:"gyro_z"`
}

// Bound retained IMU history even when the camera stops delivering frames.
const imuCapacity = 8192

type imuBuffer struct {
	mu    sync.Mutex
	items []IMUReading
}

func (b *imuBuffer) append(r IMUReading) {
	if len(b.items) == imuCapacity {
		// Trim in blocks to amortize copying at high input rates.
		b.items = b.items[imuCapacity/4:]
	}
	b.items = append(b.items, r)
}

func (b *imuBuffer) receive(data []byte, epoch time.Time) {
	var packet struct {
		AccelX *float32 `json:"accel_x"`
		AccelY *float32 `json:"accel_y"`
		AccelZ *float32 `json:"accel_z"`
		GyroX  *float32 `json:"gyro_x"`
		GyroY  *float32 `json:"gyro_y"`
		GyroZ  *float32 `json:"gyro_z"`
	}
	if json.Unmarshal(data, &packet) != nil || packet.AccelX == nil || packet.AccelY == nil ||
		packet.AccelZ == nil || packet.GyroX == nil || packet.GyroY == nil || packet.GyroZ == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.append(IMUReading{time.Since(epoch).Nanoseconds(), *packet.AccelX, *packet.AccelY,
		*packet.AccelZ, *packet.GyroX, *packet.GyroY, *packet.GyroZ})
}

// window consumes observations in (previous, current], retaining future samples.
func (b *imuBuffer) window(previous, current int64) []IMUReading {
	b.mu.Lock()
	defer b.mu.Unlock()
	start := 0
	for start < len(b.items) && b.items[start].MonoNS <= previous {
		start++
	}
	end := start
	for end < len(b.items) && b.items[end].MonoNS <= current {
		end++
	}
	readings := append([]IMUReading(nil), b.items[start:end]...)
	b.items = b.items[end:]
	return readings
}

func average(items []IMUReading) *pb.Imu {
	var sums [6]float64
	for _, r := range items {
		for i, v := range [...]float32{r.AccelX, r.AccelY, r.AccelZ, r.GyroX, r.GyroY, r.GyroZ} {
			sums[i] += float64(v)
		}
	}
	var avg [6]float32
	if len(items) > 0 {
		for i, value := range sums {
			avg[i] = float32(value / float64(len(items)))
		}
	}
	return &pb.Imu{AccelX: avg[0], AccelY: avg[1], AccelZ: avg[2], GyroX: avg[3], GyroY: avg[4], GyroZ: avg[5]}
}

func (s *live) startIMU(address string) error {
	if address == "" {
		return nil
	}
	u, err := url.Parse(address)
	if err != nil {
		return err
	}
	if u.Host == "" {
		return errors.New("IMU address requires a host and scheme")
	}
	switch u.Scheme {
	case "udp":
		if u.Path != "" {
			return errors.New("UDP IMU address must be host:port")
		}
		addr, err := net.ResolveUDPAddr("udp", u.Host)
		if err != nil {
			return err
		}
		conn, err := net.ListenUDP("udp", addr)
		if err != nil {
			return err
		}
		s.imuDone = make(chan struct{})
		go func() {
			defer close(s.imuDone)
			defer conn.Close()
			stop := context.AfterFunc(s.ctx, func() { conn.Close() })
			defer stop()
			buf := make([]byte, 65536)
			for {
				n, _, err := conn.ReadFromUDP(buf)
				if err != nil {
					return
				}
				s.imu.receive(buf[:n], s.epoch)
			}
		}()
	case "ws", "wss":
		origin := "http://" + u.Host
		if u.Scheme == "wss" {
			origin = "https://" + u.Host
		}
		config, err := websocket.NewConfig(address, origin)
		if err != nil {
			return err
		}
		s.imuDone = make(chan struct{})
		go func() {
			defer close(s.imuDone)
			for s.ctx.Err() == nil {
				s.readWebSocket(config)
				if waitUntil(s.ctx, time.Now().Add(time.Second)) != nil {
					return
				}
			}
		}()
	default:
		return fmt.Errorf("unsupported IMU scheme %q", u.Scheme)
	}
	return nil
}

func (s *live) readWebSocket(config *websocket.Config) {
	ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
	conn, err := config.DialContext(ctx)
	cancel()
	if err != nil {
		return
	}
	defer conn.Close()
	stop := context.AfterFunc(s.ctx, func() { conn.Close() })
	defer stop()
	conn.MaxPayloadBytes = 65536
	for {
		var raw []byte
		if err := websocket.Message.Receive(conn, &raw); err != nil {
			return
		}
		s.imu.receive(raw, s.epoch)
	}
}
