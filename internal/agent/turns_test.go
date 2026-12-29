package agent

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/jtarchie/steps/internal/events"
)

// turn is one published conversation event as a test reads it: the same fields run_events keeps.
type turn struct {
	Type    string         `json:"type"`
	Text    string         `json:"text"`
	Name    string         `json:"name"`
	Args    map[string]any `json:"args"`
	Content string         `json:"content"`
	Depth   string         `json:"depth"`
}

// turnLog collects what a recorder publishes.
type turnLog struct {
	mu    sync.Mutex
	turns []turn
}

// recorded points rec at a bus of its own and collects what it publishes.
func recorded(t *testing.T, rec *transcriptRecorder) *turnLog {
	t.Helper()

	bus := events.New(nil)
	t.Cleanup(bus.Close)

	log := &turnLog{}

	t.Cleanup(bus.Observe(func(event events.Event) {
		log.mu.Lock()
		defer log.mu.Unlock()

		log.turns = append(log.turns, turnOf(event))
	}))

	rec.live.bus = bus

	return log
}

func turnOf(event events.Event) turn {
	got := turn{Type: strings.TrimPrefix(event.Type, "agent_"), Text: event.Text, Name: event.Name, Depth: event.Status}

	// A call's arguments are cut as text, so ones over the cap no longer parse.
	if got.Type != "call" || json.Unmarshal([]byte(event.Detail), &got.Args) != nil {
		got.Content = event.Detail
	}

	return got
}

// watched gives conv a recorder and answers what it publishes.
func watched(t *testing.T, conv *agentConversation) *turnLog {
	t.Helper()

	if conv.recorder == nil {
		conv.recorder = &transcriptRecorder{}
	}

	return recorded(t, conv.recorder)
}

func (l *turnLog) all() []turn {
	l.mu.Lock()
	defer l.mu.Unlock()

	return append([]turn(nil), l.turns...)
}

// types is the shape of the sequence, for an assertion that cares about nothing else.
func (l *turnLog) types() string {
	turns := l.all()
	types := make([]string, 0, len(turns))

	for _, got := range turns {
		types = append(types, got.Type)
	}

	return strings.Join(types, ",")
}
