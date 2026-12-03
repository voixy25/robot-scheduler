package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/voixy25/robot-scheduler/internal/dashboard"
	"github.com/voixy25/robot-scheduler/internal/engine"
	"github.com/voixy25/robot-scheduler/internal/runstate"
	"github.com/voixy25/robot-scheduler/internal/source"
)

func (o options) openSource() (source.FrameSource, error) {
	switch o.mode {
	case "synthetic":
		return source.NewSynthetic(o.frames, o.rate)
	case "live":
		return source.NewLive(o.camera, o.imu)
	case "replay":
		return source.NewReplay(o.replay)
	}
	return nil, fmt.Errorf("unknown source %q", o.mode)
}

func capture(ctx context.Context, input source.FrameSource, o options, e *engine.Engine, panel *dashboard.Dashboard, rec *runstate.Recorder) (err error) {
	var recorder *source.Recorder
	if o.record != "" {
		recorder, err = source.NewRecorder(o.record)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, recorder.Close()) }()
	}
	for i := 0; o.frames == 0 || i < o.frames; i++ {
		sample, err := input.Next(ctx)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read %s frame: %w", o.mode, err)
		}
		if recorder != nil {
			if err := recorder.Write(sample); err != nil {
				return fmt.Errorf("record frame %d: %w", sample.Frame.Id, err)
			}
		}
		offset := time.Duration(sample.MonoNS)
		if panel != nil {
			if err := panel.CaptureAt(sample.Frame, offset); err != nil {
				return fmt.Errorf("save dashboard frame %d: %w", sample.Frame.Id, err)
			}
		}
		hasIMU := len(sample.IMUWindow) > 0 || sample.MotionSource == "imu"
		rec.ObserveFrame(sample.MotionSource, sample.Motion, sample.Frame.GetImu(), len(sample.IMUWindow) > 0)
		e.SubmitMotionWithIMU(sample.Frame, sample.Motion, offset, hasIMU)
	}
	return nil
}
