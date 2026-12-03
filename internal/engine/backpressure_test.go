package engine

import (
	"math"
	"sync"
	"testing"
)

func TestRaiseMotionThresholdConcurrentAndBounded(t *testing.T) {
	e := &Engine{settings: Settings{MotionThreshold: 0, BatchSize: 1}}
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); e.RaiseMotionThreshold(1, 25) }()
	}
	wg.Wait()
	if got := e.Settings().MotionThreshold; got != 25 {
		t.Fatalf("got %v", got)
	}
	e.RaiseMotionThreshold(math.NaN(), 255)
	if got := e.Settings().MotionThreshold; got != 25 {
		t.Fatalf("NaN changed threshold to %v", got)
	}
}
