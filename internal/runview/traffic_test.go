package runview

import (
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/events"
)

// TestAgentTrafficIsWhatTheStoreFiltersByName: the store splits a run's events on the agent_ prefix (RunStepEvents, RunTurns) and cannot import this package, so a type that broke the naming would be read into the wrong half.
func TestAgentTrafficIsWhatTheStoreFiltersByName(t *testing.T) {
	t.Parallel()

	for _, eventType := range []string{
		events.TypeJobStarted, events.TypeJobFinished, events.TypeStepStarted, events.TypeStepFinished, events.TypeStepSkipped,
		events.TypeStepFetched, events.TypeStepOutput, events.TypeStepOutputChunk, events.TypeCommandOffset, events.TypeStepNote,
		events.TypeAgentSystem, events.TypeAgentUser, events.TypeAgentText, events.TypeAgentCall, events.TypeAgentResult,
		events.TypeAgentSubagent, events.TypeAgentCompaction,
	} {
		if isAgentTraffic(eventType) != strings.HasPrefix(eventType, "agent_") {
			t.Errorf("%s: traffic %v, but its name says otherwise", eventType, isAgentTraffic(eventType))
		}
	}
}
