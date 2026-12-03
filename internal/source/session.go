package source

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"path/filepath"
	"time"
)

// Each record stores its length and CRC32 followed by a JSON Sample. The zero
// header terminates a cleanly closed recording, including an empty recording.
const sessionMagic = "RSFRAME1\n"
const sessionName = "session.rsf"
const maxRecord = 32 << 20

func sessionPath(path string, create bool) (string, error) {
	if path == "" {
		return "", errors.New("session path is required")
	}
	info, err := os.Stat(path)
	if err == nil {
		if info.IsDir() {
			return filepath.Join(path, sessionName), nil
		}
		return path, nil
	}
	if !os.IsNotExist(err) || !create {
		return "", err
	}
	if filepath.Ext(path) == "" {
		if err := os.MkdirAll(path, 0700); err != nil {
			return "", err
		}
		return filepath.Join(path, sessionName), nil
	}
	return path, nil
}

// Recorder writes one versioned session without overwriting existing data.
type Recorder struct {
	file    *os.File
	failure error
}

func NewRecorder(path string) (*Recorder, error) {
	path, err := sessionPath(path, true)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	if _, err := io.WriteString(f, sessionMagic); err != nil {
		f.Close()
		return nil, err
	}
	return &Recorder{file: f}, nil
}

func (r *Recorder) Write(s *Sample) error {
	if r.file == nil {
		return os.ErrClosed
	}
	if r.failure != nil {
		return r.failure
	}
	r.failure = r.write(s)
	return r.failure
}
func (r *Recorder) write(s *Sample) error {
	if err := validateSample(s); err != nil {
		return err
	}
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if len(data) > maxRecord {
		return errors.New("frame record too large")
	}
	var hdr [8]byte
	binary.LittleEndian.PutUint32(hdr[:4], uint32(len(data)))
	binary.LittleEndian.PutUint32(hdr[4:], crc32.ChecksumIEEE(data))
	if _, err := r.file.Write(hdr[:]); err != nil {
		return err
	}
	_, err = r.file.Write(data)
	return err
}
func (r *Recorder) Close() error {
	if r.file == nil {
		return r.failure
	}
	if r.failure == nil {
		_, r.failure = r.file.Write(make([]byte, 8))
	}
	r.failure = errors.Join(r.failure, r.file.Close())
	r.file = nil
	return r.failure
}

type replay struct {
	file            *os.File
	epoch           time.Time
	firstNS, lastNS int64
	done            bool
}

func NewReplay(path string) (FrameSource, error) {
	path, err := sessionPath(path, false)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	header := make([]byte, len(sessionMagic))
	if _, err = io.ReadFull(f, header); err != nil || string(header) != sessionMagic {
		f.Close()
		return nil, errors.New("invalid or incomplete Robot Scheduler session header")
	}
	return &replay{file: f}, nil
}

func (r *replay) Next(ctx context.Context) (*Sample, error) {
	if r.done {
		return nil, io.EOF
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var hdr [8]byte
	if _, err := io.ReadFull(r.file, hdr[:]); err != nil {
		return nil, fmt.Errorf("incomplete frame record: %v", err)
	}
	size := binary.LittleEndian.Uint32(hdr[:4])
	crc := binary.LittleEndian.Uint32(hdr[4:])
	if size == 0 && crc == 0 {
		var tail [1]byte
		if _, err := io.ReadFull(r.file, tail[:]); err != io.EOF {
			return nil, errors.New("unexpected data after end of session")
		}
		r.done = true
		return nil, io.EOF
	}
	if size == 0 || size > maxRecord {
		return nil, errors.New("invalid frame record size")
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(r.file, data); err != nil {
		return nil, fmt.Errorf("truncated frame record: %v", err)
	}
	if crc32.ChecksumIEEE(data) != crc {
		return nil, errors.New("frame record checksum mismatch")
	}
	var s Sample
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("decode recorded frame: %w", err)
	}
	if err := validateSample(&s); err != nil {
		return nil, err
	}
	if s.MonoNS < r.lastNS {
		return nil, errors.New("recorded timestamps are out of order")
	}
	if r.epoch.IsZero() {
		r.epoch = time.Now()
		r.firstNS = s.MonoNS
	}
	r.lastNS = s.MonoNS
	if err := waitUntil(ctx, r.epoch.Add(time.Duration(s.MonoNS-r.firstNS))); err != nil {
		return nil, err
	}
	return &s, nil
}
func (r *replay) Close() error { r.done = true; return r.file.Close() }

func validateSample(s *Sample) error {
	if s == nil || s.Frame == nil {
		return errors.New("missing recorded frame")
	}
	f := s.Frame
	if f.Id == 0 || f.CapturedUnixNano <= 0 || f.Width < 1 || f.Height < 1 || f.Width > 256 || f.Height > 256 || len(f.Gray8) != int(f.Width*f.Height) || f.Imu == nil {
		return errors.New("invalid recorded frame metadata or pixels")
	}
	if s.MonoNS < 0 || s.Motion < 0 || math.IsNaN(s.Motion) || math.IsInf(s.Motion, 0) || (s.MotionSource != "visual" && s.MotionSource != "imu") {
		return errors.New("invalid recorded motion or timestamp")
	}
	if len(s.Raw) == 0 || len(s.Raw) > maxJPEG || (s.RawFormat != "jpeg" && s.RawFormat != "gray8") {
		return errors.New("invalid recorded raw frame")
	}
	return nil
}
