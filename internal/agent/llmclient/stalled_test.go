package llmclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
)

// stallingServer starts an answer and never finishes it, for its first stalls requests.
func stallingServer(t *testing.T, stalls int64) (*httptest.Server, *atomic.Int64) {
	t.Helper()

	var count atomic.Int64

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if count.Add(1) > stalls {
			_, _ = w.Write([]byte(`{"id":"x","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`))

			return
		}

		_, _ = w.Write([]byte(`{"id":"x",`))
		_ = http.NewResponseController(w).Flush()

		<-req.Context().Done()
	}))
	t.Cleanup(server.Close)

	return server, &count
}

// stallingModel is the client an agent really gets, its ten minutes shortened.
func stallingModel(t *testing.T, url string, attempts int, limit time.Duration) *chatModel {
	t.Helper()

	client := agentHTTPClient(config.ResolvedInvocation{BaseURL: url, ModelName: "m", AgentName: "coder", Attempts: attempts})

	repair, _ := client.Transport.(*repairTransport)
	retrying, _ := repair.base.(*requestRetryTransport)

	if retrying.limit != requestTimeout {
		t.Fatalf("an agent's requests are bounded at %s, want %s", retrying.limit, requestTimeout)
	}

	retrying.limit = limit

	return newChatModel(client, url, "", "m")
}

// TestAnAnswerThatStallsCostsOneAttempt: headers used to be the only thing a client waited on with a limit, so a body that never finished held the step until its own timeout: (steps#428).
func TestAnAnswerThatStallsCostsOneAttempt(t *testing.T) {
	t.Parallel()

	server, count := stallingServer(t, 1)

	bus := events.New(nil)
	defer bus.Close()

	var notes atomic.Int64

	defer bus.Observe(func(event events.Event) {
		if event.Type == events.TypeStepNote && strings.Contains(event.Text, "no complete answer from the model") {
			notes.Add(1)
		}
	})()

	resp, err := stallingModel(t, server.URL, 3, 300*time.Millisecond).generate(events.WithBus(t.Context(), bus), capRequest())
	if err != nil || resp.Content.Parts[0].Text != "done" {
		t.Fatalf("generate = %+v, %v; want the second attempt's answer", resp, err)
	}

	if got := count.Load(); got != 2 {
		t.Errorf("the provider saw %d requests, want 2", got)
	}

	if got := notes.Load(); got != 1 {
		t.Errorf("the run was told %d times, want once", got)
	}
}

// TestASourceThatOnlyStallsIsUnwell: with every attempt spent, fallback: has to move on, which it does not do for a deadline of the step's own.
func TestASourceThatOnlyStallsIsUnwell(t *testing.T) {
	t.Parallel()

	server, count := stallingServer(t, 99)

	_, err := stallingModel(t, server.URL, 2, 100*time.Millisecond).generate(t.Context(), capRequest())
	if !errors.As(err, new(stalledError)) || ClassifySource(t.Context(), err) != sourceUnwell {
		t.Errorf("err = %v, class %v; want a stall that reads as an unwell source", err, ClassifySource(t.Context(), err))
	}

	if got := count.Load(); got != 2 {
		t.Errorf("the provider saw %d requests, want attempts: 2", got)
	}
}

// TestTheStepsOwnDeadlineIsNotAStall: read as the provider's, a step out of time would send fallback: to work it has no time for.
func TestTheStepsOwnDeadlineIsNotAStall(t *testing.T) {
	t.Parallel()

	server, _ := stallingServer(t, 99)

	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()

	_, err := stallingModel(t, server.URL, 1, time.Minute).generate(ctx, capRequest())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want the step's deadline", err)
	}
}
