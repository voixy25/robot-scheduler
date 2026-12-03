package engine

import (
	"container/heap"
	"math"
	"time"

	pb "github.com/voixy25/robot-scheduler/gen/perception/v1"
)

const oldestFrameInterval = 8

type pendingFrame struct {
	frame       *pb.Frame
	submittedAt time.Time
	motion      float64
	sequence    uint64
	protected   bool
	urgent      bool
	indices     [2]int
	previous    *pendingFrame
	next        *pendingFrame
}

type heapOrder int

const (
	highestFirst heapOrder = iota
	lowestFirst
)

type frameHeap struct {
	frames []*pendingFrame
	order  heapOrder
}

func (h *frameHeap) Len() int { return len(h.frames) }

func (h *frameHeap) Less(i, j int) bool {
	left, right := h.frames[i], h.frames[j]
	if h.order == lowestFirst {
		left, right = right, left
	}
	if left.urgent != right.urgent {
		return left.urgent
	}
	if left.protected != right.protected {
		return left.protected
	}
	if left.motion == right.motion {
		return left.sequence < right.sequence
	}
	return left.motion > right.motion
}

func (h *frameHeap) Swap(i, j int) {
	h.frames[i], h.frames[j] = h.frames[j], h.frames[i]
	h.frames[i].indices[h.order] = i
	h.frames[j].indices[h.order] = j
}

func (h *frameHeap) Push(value any) {
	frame := value.(*pendingFrame)
	frame.indices[h.order] = len(h.frames)
	h.frames = append(h.frames, frame)
}

func (h *frameHeap) Pop() any {
	last := len(h.frames) - 1
	frame := h.frames[last]
	h.frames[last] = nil
	h.frames = h.frames[:last]
	return frame
}

// The two heaps support priority dispatch and overload eviction in O(log n).
// The linked list gives the dispatcher direct access to the oldest frame.
type pendingQueue struct {
	highest frameHeap
	lowest  frameHeap
	oldest  *pendingFrame
	newest  *pendingFrame
	served  int
}

func newPendingQueue() pendingQueue {
	return pendingQueue{lowest: frameHeap{order: lowestFirst}}
}

func (q *pendingQueue) len() int { return q.highest.Len() }

func (q *pendingQueue) push(frame *pendingFrame) {
	frame.previous = q.newest
	if q.newest == nil {
		q.oldest = frame
	} else {
		q.newest.next = frame
	}
	q.newest = frame
	heap.Push(&q.highest, frame)
	heap.Push(&q.lowest, frame)
}

func (q *pendingQueue) pop() *pendingFrame {
	frame := q.highest.frames[0]
	q.served++
	if q.served >= oldestFrameInterval && !frame.urgent {
		frame = q.oldest
		q.served = 0
	}
	q.remove(frame)
	return frame
}

func (q *pendingQueue) remove(frame *pendingFrame) {
	heap.Remove(&q.highest, frame.indices[highestFirst])
	heap.Remove(&q.lowest, frame.indices[lowestFirst])
	if frame.previous == nil {
		q.oldest = frame.next
	} else {
		frame.previous.next = frame.next
	}
	if frame.next == nil {
		q.newest = frame.previous
	} else {
		frame.next.previous = frame.previous
	}
	frame.previous, frame.next = nil, nil
}

func motionPriority(frame *pb.Frame) float64 {
	priority := math.Abs(float64(frame.GetImu().GetGyroZ()))
	if math.IsNaN(priority) || math.IsInf(priority, 0) {
		return 0
	}
	return priority
}
