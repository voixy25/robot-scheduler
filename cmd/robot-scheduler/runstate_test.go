package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/voixy25/robot-scheduler/internal/engine"
	"github.com/voixy25/robot-scheduler/internal/runstate"
)

func TestRedactURLDropsCredentials(t *testing.T) {
	for in, want := range map[string]string{
		"http://user:secret@cam.local:8080/video":            "http://cam.local:8080/video",
		"wss://token@imu.example/stream":                     "wss://imu.example/stream",
		"http://cam/videostream.cgi?user=admin&pwd=secret#x": "http://cam/videostream.cgi?…",
		"rtsp://admin:p#w@cam/s":                             "(unparseable address)",
		"http://admin:pa ss@cam/x":                           "(unparseable address)",
		"webcam:0":                                           "webcam:0",
		"file:/tmp/clip.mp4":                                 "file:/tmp/clip.mp4",
		"":                                                   "",
	} {
		if got := redactURL(in); got != want {
			t.Errorf("redactURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRunInfoDescribesSource(t *testing.T) {
	o, err := parse([]string{"--source", "live", "--camera", "http://a:b@cam/v", "--imu", "udp://127.0.0.1:9", "--rate", "15", "--inference-limit", "80ms"}, os.Stderr)
	if err != nil {
		t.Fatal(err)
	}
	info := runInfo(o)
	if info.Mode != "live" || info.Source != "http://cam/v" || info.IMU != "udp://127.0.0.1:9" || info.RateFPS != 15 || info.InferenceLimitMS != 80 {
		t.Fatalf("info = %+v", info)
	}
	o, err = parse(nil, os.Stderr)
	if err != nil {
		t.Fatal(err)
	}
	if info := runInfo(o); info.Source != "synthetic" || info.FrameLimit != 60 {
		t.Fatalf("synthetic info = %+v", info)
	}
}

func TestForRecordingChoosesReplayForSessions(t *testing.T) {
	dir := t.TempDir()
	session := filepath.Join(dir, "walk")
	if err := os.Mkdir(session, 0o700); err != nil {
		t.Fatal(err)
	}
	base := options{mode: "synthetic", frames: 60, record: "x", imu: "udp://:1"}
	for _, tc := range []struct{ path, mode string }{
		{session, "replay"},
		{filepath.Join(dir, "a.rsf"), "replay"},
		{filepath.Join(dir, "clip.mp4"), "live"},
	} {
		o := base.forRecording(tc.path)
		// Sessions carry their own IMU data; videos keep the live --imu stream.
		wantIMU := map[string]string{"replay": "", "live": base.imu}[tc.mode]
		if o.mode != tc.mode || o.frames != 0 || o.record != "" || o.imu != wantIMU {
			t.Errorf("%s: options = %+v", tc.path, o)
		}
		if tc.mode == "replay" && o.replay != tc.path || tc.mode == "live" && o.camera != "file:"+tc.path {
			t.Errorf("%s: source = %q/%q", tc.path, o.replay, o.camera)
		}
	}
}

func TestRunObserverSkipsNilMetrics(t *testing.T) {
	rec, err := runstate.New(runstate.Info{}, 2)
	if err != nil {
		t.Fatal(err)
	}
	obs := runObserver(nil, rec)
	if obs != rec {
		t.Fatalf("observer = %T, want the recorder itself", obs)
	}
	obs.Dispatched(4)
	obs.Finished(time.Millisecond, false)
	if s := rec.Tick(time.Now(), engine.Stats{}, 0); s.BatchSize != 4 {
		t.Fatalf("batch size = %v", s.BatchSize)
	}
}
