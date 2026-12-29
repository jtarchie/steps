package pipeline

import (
	"slices"
	"testing"
	"time"
)

// takeAll starts every item the gate allows without anything finishing.
func takeAll(g *gate) []int {
	var items []int

	for item := range g.started {
		if !g.started[item] && g.free(item) {
			g.take(item)
			items = append(items, item)
		}
	}

	return items
}

// TestConformanceGateNestsAxisLimits is Concourse's documented example: var1 (3 values, all), var2 (2, unset) and var3 (2, limit 2) run six at a time, and a value gives its place back only when everything under it is done.
func TestConformanceGateNestsAxisLimits(t *testing.T) {
	t.Parallel()

	g := newGate(0, axisSlots{3, 0}, axisSlots{2, 1}, axisSlots{2, 2})

	// Items are var1*4 + var2*2 + var3: var2's first value under each of var1's three.
	if got := takeAll(g); !slices.Equal(got, []int{0, 1, 4, 5, 8, 9}) {
		t.Fatalf("first six = %v", got)
	}

	g.done(4)

	if got := takeAll(g); got != nil {
		t.Fatalf("%v started while var2's first value still had item 5 running", got)
	}

	g.done(5)

	if got := takeAll(g); !slices.Equal(got, []int{6, 7}) {
		t.Fatalf("after the second var1 value's first pair: %v, want its next pair", got)
	}
}

// TestGateHoldsAnOuterValueUntilAllUnderItIsDone: an outer limit counts values in progress, so a gap between a value's items never lets a third value in.
func TestGateHoldsAnOuterValueUntilAllUnderItIsDone(t *testing.T) {
	t.Parallel()

	g := newGate(0, axisSlots{3, 2}, axisSlots{2, 1})

	if got := takeAll(g); !slices.Equal(got, []int{0, 2}) {
		t.Fatalf("first = %v, want one item of each of two values", got)
	}

	g.done(0)

	if got := takeAll(g); !slices.Equal(got, []int{1}) {
		t.Fatalf("after one of the first value's two items: %v, want its other item", got)
	}

	g.done(1)

	if got := takeAll(g); !slices.Equal(got, []int{4}) {
		t.Fatalf("after the first value finished: %v, want the third value's first item", got)
	}
}

// TestGateCapsTheWholeMatrixToo: the step's own limit holds whatever the axes allow.
func TestGateCapsTheWholeMatrixToo(t *testing.T) {
	t.Parallel()

	g := newGate(3, axisSlots{2, 0}, axisSlots{2, 0})

	if got := takeAll(g); !slices.Equal(got, []int{0, 1, 2}) {
		t.Fatalf("started %v, want three", got)
	}
}

// TestGateDrainsEveryShape: whatever the limits, running items to completion in any order starts every one of them once and never leaves next waiting on nothing.
func TestGateDrainsEveryShape(t *testing.T) {
	t.Parallel()

	for limit := range 4 {
		for shape := range 27 {
			axes := []axisSlots{{3, shape % 3}, {2, shape / 3 % 3}, {4, shape / 9}}
			if seen := drain(t, newGate(limit, axes...)); seen != 24 {
				t.Errorf("limit %d axes %v started %d of 24", limit, axes, seen)
			}
		}
	}

	if _, ok := newGate(0, axisSlots{0, 0}, axisSlots{3, 0}).next(); ok {
		t.Error("a matrix with an empty axis started an item")
	}
}

// drain finishes each item as soon as it starts, on a goroutine of its own, and counts the distinct items started; short when the gate stalls.
func drain(t *testing.T, g *gate) int {
	t.Helper()

	ran := make(chan int, 24)

	go func() {
		defer close(ran)

		for item, ok := g.next(); ok; item, ok = g.next() {
			ran <- item

			go g.done(item)
		}
	}()

	seen := map[int]bool{}

	for {
		select {
		case item, ok := <-ran:
			if !ok {
				return len(seen)
			}

			seen[item] = true
		case <-time.After(10 * time.Second):
			t.Errorf("stalled after %d items", len(seen))

			return len(seen)
		}
	}
}
