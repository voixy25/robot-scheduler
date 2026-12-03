package main

import (
	"sort"
	"time"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
)

type truthFrame struct {
	offset time.Duration
	boxes  []*pb.Detection
}
type event struct {
	offset  time.Duration
	boxes   []*pb.Detection
	frameID uint64
}

// boxScore averages greedy, same-label box IoUs over the larger detection set.
// Unmatched boxes score zero, and two empty sets score one.
func boxScore(truth, predicted []*pb.Detection) float64 {
	n := max(len(truth), len(predicted))
	if n == 0 {
		return 1
	}
	type pair struct {
		i, j  int
		value float64
	}
	var pairs []pair
	for i, a := range truth {
		for j, b := range predicted {
			if a.Label == b.Label {
				pairs = append(pairs, pair{i, j, intersectionOverUnion(a, b)})
			}
		}
	}
	sort.SliceStable(pairs, func(i, j int) bool { return pairs[i].value > pairs[j].value })
	usedA := make(map[int]bool)
	usedB := make(map[int]bool)
	sum := 0.0
	for _, p := range pairs {
		if !usedA[p.i] && !usedB[p.j] {
			usedA[p.i] = true
			usedB[p.j] = true
			sum += p.value
		}
	}
	return sum / float64(n)
}

func intersectionOverUnion(a, b *pb.Detection) float64 {
	w := max(0, int64(min(a.XMax, b.XMax))-int64(max(a.XMin, b.XMin)))
	h := max(0, int64(min(a.YMax, b.YMax))-int64(max(a.YMin, b.YMin)))
	intersection := float64(w * h)
	areaA := float64(int64(a.XMax-a.XMin) * int64(a.YMax-a.YMin))
	areaB := float64(int64(b.XMax-b.XMin) * int64(b.YMax-b.YMin))
	if union := areaA + areaB - intersection; union > 0 {
		return intersection / union
	}
	return 0
}

type scoreFrame struct {
	offset         time.Duration
	fifo, adaptive float64
}

// scoreTimeline samples every change in ground truth or available detections.
func scoreTimeline(truth []truthFrame, fifo, adaptive []event) []scoreFrame {
	if len(truth) == 0 {
		return nil
	}
	end := truth[len(truth)-1].offset
	times := make([]time.Duration, 0, len(truth)+len(fifo)+len(adaptive))
	for _, f := range truth {
		times = append(times, f.offset)
	}
	fifo = append([]event(nil), fifo...)
	adaptive = append([]event(nil), adaptive...)
	sort.SliceStable(fifo, func(i, j int) bool { return fifo[i].offset < fifo[j].offset })
	sort.SliceStable(adaptive, func(i, j int) bool { return adaptive[i].offset < adaptive[j].offset })
	for _, events := range [][]event{fifo, adaptive} {
		for _, e := range events {
			if e.offset >= truth[0].offset && e.offset <= end {
				times = append(times, e.offset)
			}
		}
	}
	sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
	var result []scoreFrame
	ti, fi, ai := 0, 0, 0
	var current []*pb.Detection
	var fbox, abox []*pb.Detection
	fready, aready := false, false
	var fid, aid uint64
	for _, at := range times {
		if len(result) > 0 && result[len(result)-1].offset == at {
			continue
		}
		for ti < len(truth) && truth[ti].offset <= at {
			current = truth[ti].boxes
			ti++
		}
		for fi < len(fifo) && fifo[fi].offset <= at {
			if !fready || fifo[fi].frameID > fid {
				fbox = fifo[fi].boxes
				fid = fifo[fi].frameID
				fready = true
			}
			fi++
		}
		for ai < len(adaptive) && adaptive[ai].offset <= at {
			if !aready || adaptive[ai].frameID > aid {
				abox = adaptive[ai].boxes
				aid = adaptive[ai].frameID
				aready = true
			}
			ai++
		}
		point := scoreFrame{offset: at}
		if fready {
			point.fifo = boxScore(current, fbox)
		}
		if aready {
			point.adaptive = boxScore(current, abox)
		}
		result = append(result, point)
	}
	return result
}

func timelineMean(points []scoreFrame, adaptive bool) float64 {
	if len(points) == 0 {
		return 0
	}
	value := func(p scoreFrame) float64 {
		if adaptive {
			return p.adaptive
		}
		return p.fifo
	}
	if len(points) == 1 {
		return value(points[0])
	}
	duration := points[len(points)-1].offset - points[0].offset
	if duration <= 0 {
		return value(points[len(points)-1])
	}
	var sum float64
	for i := 0; i < len(points)-1; i++ {
		sum += value(points[i]) * float64(points[i+1].offset-points[i].offset)
	}
	return sum / float64(duration)
}
