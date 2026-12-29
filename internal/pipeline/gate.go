package pipeline

import "sync"

// axisSlots is one axis of a fan-out: how many values it has, and how many may be in progress at once under one combination of the axes before it (0 for no limit).
type axisSlots struct{ width, limit int }

// gate decides which item of a fan-out starts next, and when. Items are the axes' combinations, the last axis varying fastest. The lowest-numbered item allowed to start is the next one, so a fan-out of one axis admits in declaration order. It is Concourse's nest of executors, one per axis, flattened: a value holds its place on its axis from its first item's start until its last item is done, not only while an item of it is running.
type gate struct {
	mu    sync.Mutex
	freed *sync.Cond
	// limit bounds items whatever their axes; 0 for none.
	limit, running int
	started        []bool
	levels         []gateLevel
}

type gateLevel struct {
	axisSlots

	// stride is how many items one value of this axis spans.
	stride int
	// unfinished counts the items left in each value, and inProgress the values begun and unfinished under each parent.
	unfinished, inProgress []int
	begun                  []bool
}

func newGate(limit int, axes ...axisSlots) *gate {
	count := 1
	for _, axis := range axes {
		count *= axis.width
	}

	g := &gate{limit: limit, started: make([]bool, count), levels: make([]gateLevel, len(axes))}
	g.freed = sync.NewCond(&g.mu)

	if count == 0 {
		return g
	}

	values, stride := 1, count
	for i, axis := range axes {
		parents := values
		values *= axis.width
		stride /= axis.width

		level := gateLevel{axisSlots: axis, stride: stride, unfinished: make([]int, values), inProgress: make([]int, parents), begun: make([]bool, values)}
		for value := range level.unfinished {
			level.unfinished[value] = stride
		}

		g.levels[i] = level
	}

	return g
}

func (g *gate) next() (int, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()

	for {
		waiting := false

		for item, started := range g.started {
			if started {
				continue
			}

			if g.free(item) {
				g.take(item)

				return item, true
			}

			waiting = true
		}

		if !waiting {
			return 0, false
		}

		g.freed.Wait()
	}
}

func (g *gate) free(item int) bool {
	if g.limit > 0 && g.running >= g.limit {
		return false
	}

	for _, level := range g.levels {
		value := item / level.stride
		if !level.begun[value] && level.limit > 0 && level.inProgress[value/level.width] >= level.limit {
			return false
		}
	}

	return true
}

func (g *gate) take(item int) {
	g.running++
	g.started[item] = true

	for _, level := range g.levels {
		value := item / level.stride
		if !level.begun[value] {
			level.begun[value] = true
			level.inProgress[value/level.width]++
		}
	}
}

func (g *gate) done(item int) {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.running--

	for _, level := range g.levels {
		value := item / level.stride
		level.unfinished[value]--

		if level.unfinished[value] == 0 {
			level.inProgress[value/level.width]--
		}
	}

	g.freed.Broadcast()
}
