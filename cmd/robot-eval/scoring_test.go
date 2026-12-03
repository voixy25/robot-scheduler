package main

import (
	"testing"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
)

func TestBoxScore(t *testing.T) {
	a := &pb.Detection{Label: "person", XMin: 0, YMin: 0, XMax: 10, YMax: 10}
	b := &pb.Detection{Label: "person", XMin: 5, YMin: 0, XMax: 15, YMax: 10}
	if got := boxScore([]*pb.Detection{a}, []*pb.Detection{a}); got != 1 {
		t.Fatalf("identical = %v", got)
	}
	if got := boxScore([]*pb.Detection{a}, []*pb.Detection{b}); got < .333 || got > .334 {
		t.Fatalf("overlap = %v", got)
	}
	if got := boxScore([]*pb.Detection{a}, nil); got != 0 {
		t.Fatalf("missing = %v", got)
	}
	if got := boxScore(nil, nil); got != 1 {
		t.Fatalf("empty = %v", got)
	}
	if got := boxScore([]*pb.Detection{a}, []*pb.Detection{a, a}); got != .5 {
		t.Fatalf("duplicate = %v", got)
	}
}

func TestScoringAvailability(t *testing.T) {
	box := &pb.Detection{Label: "person", XMax: 10, YMax: 10}
	truth := []truthFrame{{offset: 0, boxes: []*pb.Detection{box}}, {offset: 100, boxes: []*pb.Detection{box}}, {offset: 200, boxes: []*pb.Detection{box}}}
	events := []event{{offset: 150, boxes: []*pb.Detection{box}}}
	got := scoreTimeline(truth, events, nil)
	if len(got) != 4 || got[0].fifo != 0 || got[1].fifo != 0 || got[2].fifo != 1 || got[3].fifo != 1 {
		t.Fatalf("scores %v", got)
	}
}

func TestTimelineIncludesInferenceCompletionBetweenFrames(t *testing.T) {
	box := &pb.Detection{Label: "person", XMax: 10, YMax: 10}
	truth := []truthFrame{{offset: 0, boxes: []*pb.Detection{box}}, {offset: 100, boxes: []*pb.Detection{box}}}
	fifo := []event{{offset: 50, boxes: []*pb.Detection{box}}}
	timeline := scoreTimeline(truth, fifo, nil)
	if len(timeline) != 3 || timeline[1].offset != 50 || timeline[1].fifo != 1 || timeline[1].adaptive != 0 {
		t.Fatalf("timeline = %+v", timeline)
	}
	if got := timelineMean(timeline, false); got != .5 {
		t.Fatalf("time-weighted score = %v", got)
	}
}

func TestTimelineRejectsOlderCompletedFrame(t *testing.T) {
	box := &pb.Detection{Label: "person", XMax: 10, YMax: 10}
	truth := []truthFrame{{offset: 0, boxes: []*pb.Detection{box}}, {offset: 100, boxes: []*pb.Detection{box}}}
	events := []event{{offset: 20, frameID: 2, boxes: []*pb.Detection{box}}, {offset: 50, frameID: 1}}
	got := scoreTimeline(truth, events, nil)
	if len(got) != 4 || got[2].fifo != 1 {
		t.Fatalf("older frame replaced newer memory: %+v", got)
	}
}
