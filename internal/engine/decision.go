package engine

// Decision is the scheduler's verdict on one submitted frame. A frame can
// receive several in order: DecisionAccepted or DecisionForced when it enters
// the queue, then a drop if it is later evicted or canceled before inference.
type Decision uint8

const (
	// DecisionAccepted queues a frame that passed the motion gate.
	DecisionAccepted Decision = iota + 1
	// DecisionForced queues a low-motion frame because the max drop interval elapsed.
	DecisionForced
	// DecisionDroppedMotion skips a frame below the motion threshold.
	DecisionDroppedMotion
	// DecisionDroppedOverload evicts or refuses a frame because the queue is full
	// or the camera is turning rapidly.
	DecisionDroppedOverload
	// DecisionDroppedCanceled discards a queued or batched frame at shutdown.
	DecisionDroppedCanceled
	// DecisionRejected refuses an invalid submission or one after Close.
	DecisionRejected
)

var decisionNames = [...]string{
	DecisionAccepted:        "accepted",
	DecisionForced:          "forced",
	DecisionDroppedMotion:   "dropped_motion",
	DecisionDroppedOverload: "dropped_overload",
	DecisionDroppedCanceled: "dropped_canceled",
	DecisionRejected:        "rejected",
}

func (d Decision) String() string {
	if int(d) < len(decisionNames) && decisionNames[d] != "" {
		return decisionNames[d]
	}
	return "unknown"
}

// DecideFunc receives per-frame decisions. It is called outside the engine
// lock, possibly from several goroutines, and must be concurrency-safe and
// must not block.
type DecideFunc func(frameID uint64, decision Decision)

type frameDecision struct {
	id       uint64
	decision Decision
}

// decisions collects verdicts made under the engine lock for delivery after it.
// Recording is a no-op when no callback is set, so the hot path stays allocation-free.
type decisions struct {
	enabled bool
	list    []frameDecision
}

func (d *decisions) record(frame *pendingFrame, decision Decision) {
	if d.enabled && frame != nil {
		d.add(frame.frame.GetId(), decision)
	}
}

func (d *decisions) add(id uint64, decision Decision) {
	if d.enabled {
		d.list = append(d.list, frameDecision{id: id, decision: decision})
	}
}

func (e *Engine) newDecisions() decisions {
	return decisions{enabled: e.config.Decide != nil}
}

// deliver reports collected decisions. Call it without holding e.mu.
func (e *Engine) deliver(d decisions) {
	for _, item := range d.list {
		e.config.Decide(item.id, item.decision)
	}
}
