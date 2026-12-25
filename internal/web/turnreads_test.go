package web

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/store"
)

// turnSpy records which reads of a run's agent traffic a request made.
type turnSpy struct {
	store.Store

	mu    sync.Mutex
	whole int
	steps []int64
}

func (s *turnSpy) RunEvents(ctx context.Context, runID string, afterSeq int64, limit int) ([]store.RunEventRow, error) {
	s.mu.Lock()
	s.whole++
	s.mu.Unlock()

	return s.Store.RunEvents(ctx, runID, afterSeq, limit) //nolint:wrapcheck // a test passthrough
}

func (s *turnSpy) RunTurns(ctx context.Context, runID string, stepID, afterSeq int64, limit int) ([]store.RunEventRow, error) {
	s.mu.Lock()
	s.steps = append(s.steps, stepID)
	s.mu.Unlock()

	return s.Store.RunTurns(ctx, runID, stepID, afterSeq, limit) //nolint:wrapcheck // a test passthrough
}

func (s *turnSpy) read() (int, []int64) {
	s.mu.Lock()
	defer s.mu.Unlock()

	whole, steps := s.whole, slices.Clone(s.steps)
	s.whole, s.steps = 0, nil

	return whole, steps
}

// TestTheRunPageReadsOnlyTheTurnsItDraws: a passed agent's conversation is nearly all of a long run's bytes and the page draws none of it (#423), so the page reads the failed agent's alone and a body reads its own step's alone.
func TestTheRunPageReadsOnlyTheTurnsItDraws(t *testing.T) {
	t.Parallel()

	_, inner := testPipeline(t)
	spy := &turnSpy{Store: inner.Store}
	pipeline := NewPipeline("demo", inner.Path(), inner.Config(), spy, events.New(nil))

	server, err := New([]*Pipeline{pipeline}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	failed := passedAgent(2, "broken", "FAILED-MARKER")
	failed[len(failed)-1].Status = "failed"
	recordRun(t, pipeline.Store, "run-reads", "failed", append(passedAgent(1, "quiet", "PASSED-MARKER"), failed...))

	_, page := get(t, server, "/p/demo/runs/run-reads")

	if whole, steps := spy.read(); whole != 0 || !slices.Equal(steps, []int64{2}) {
		t.Errorf("the page read the whole run %d times and the turns of steps %v, want only the failed agent's (2)", whole, steps)
	}

	if !strings.Contains(page, "FAILED-MARKER") || strings.Contains(page, "PASSED-MARKER") {
		t.Errorf("the page should draw the failed agent's turns and leave the passed agent's to its body")
	}

	if !strings.Contains(page, stepBodyURL("demo", "run-reads", "step-1-quiet")) {
		t.Errorf("the passed agent, whose turns went unread, drew no body to open")
	}

	body := stepBody(t, server, "demo", "run-reads", "step-1-quiet")

	if whole, steps := spy.read(); whole != 0 || !slices.Equal(steps, []int64{1}) {
		t.Errorf("a body read the whole run %d times and the turns of steps %v, want only its own (1)", whole, steps)
	}

	if !strings.Contains(body, "PASSED-MARKER") {
		t.Errorf("the body does not hold its step's turns:\n%s", body)
	}
}
