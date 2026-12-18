package agent

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"

	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"

	"github.com/jtarchie/steps/internal/agent/llmclient"
	"github.com/jtarchie/steps/internal/config"
)

// pricedResponse is a completion as the chat client hands it over, from a provider that priced it.
func pricedResponse(t *testing.T, usage string) *model.LLMResponse {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"x"}}],"usage":` + usage + `}`))
	}))
	t.Cleanup(server.Close)

	llm := llmclient.New(config.ResolvedInvocation{BaseURL: server.URL + "/v1/", ModelName: "local", Attempts: 1}, "")
	req := &model.LLMRequest{Contents: []*genai.Content{{Role: genai.RoleUser, Parts: []*genai.Part{{Text: "hi"}}}}}

	var got *model.LLMResponse

	for resp, err := range llm.GenerateContent(context.Background(), req, false) {
		if err != nil {
			t.Fatal(err)
		}

		got = resp
	}

	return got
}

// TestStepUsageAddsAProvidersPriceAndCacheWrites carries a priced completion from the chat client into the step's tally: every request's price is summed, a compaction summary's included, and a cache write counts as cached AND as written, the way usage.Step defines the two.
func TestStepUsageAddsAProvidersPriceAndCacheWrites(t *testing.T) {
	t.Parallel()

	spend := &stepUsage{name: "writer"}

	spend.record(pricedResponse(t, `{"prompt_tokens":80,"completion_tokens":20,"total_tokens":100,"cost":0.0125,"prompt_tokens_details":{"cached_tokens":0,"cache_write_tokens":60}}`))
	spend.record(pricedResponse(t, `{"prompt_tokens":90,"completion_tokens":10,"total_tokens":100,"cost":0.0025,"prompt_tokens_details":{"cached_tokens":60,"cache_write_tokens":20}}`))
	spend.recordSummary(pricedResponse(t, `{"prompt_tokens":50,"completion_tokens":10,"total_tokens":60,"cost":0.005}`))

	got := spend.snapshot()

	if math.Abs(got.CostUSD-0.02) > 1e-9 {
		t.Errorf("CostUSD = %v, want 0.02 (two turns and a summary)", got.CostUSD)
	}

	if got.CacheWrite != 80 {
		t.Errorf("CacheWrite = %d, want 80", got.CacheWrite)
	}

	if got.Cached != 140 {
		t.Errorf("Cached = %d, want 140 — 60 read plus the 80 written, since CacheWrite is a part of Cached", got.Cached)
	}
}
