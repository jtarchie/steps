package e2e

import (
	"context"
	"math"
	"strings"
	"testing"
)

// TestAProvidersOwnPriceIsWhatTheRunCost: a provider that prices each request in its usage block (OpenRouter's usage.cost) has that sum recorded as the run's cost, and `steps runs cost` prints it where it used to say unpriced.
func TestAProvidersOwnPriceIsWhatTheRunCost(t *testing.T) {
	t.Parallel()

	fake := newFakeLLM(t,
		callsTool("run_shell", map[string]any{"command": "true"}).spending(60).costing(0.0125, 30),
		says("done").spending(40).costing(0.0075, 0),
	)

	path := budgetPipeline(t, t.TempDir(), fake.URL, "")

	err := stepsRun(t, []string{"run", path, "--job", "publish"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}

	st := openStoreFor(t, path)

	totals, err := st.RunCostTotals(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}

	if len(totals) != 1 {
		t.Fatalf("recorded %d runs of usage, want 1", len(totals))
	}

	if totals[0].CostUSD == nil {
		t.Fatal("cost is unpriced, want the $0.02 the provider reported across both requests")
	}

	if math.Abs(*totals[0].CostUSD-0.02) > 1e-9 {
		t.Errorf("cost = %v, want 0.02 (0.0125 + 0.0075)", *totals[0].CostUSD)
	}

	err = st.Close()
	if err != nil {
		t.Fatalf("close state store: %v", err)
	}

	out := captureStdout(t, func() { err = stepsRun(t, append([]string{"runs", "cost"}, readArgs(path)...)) })
	if err != nil {
		t.Fatalf("runs cost: %v", err)
	}

	if !strings.Contains(out, "$0.0200") || strings.Contains(out, "unpriced") {
		t.Errorf("runs cost does not show the provider's price:\n%s", out)
	}
}
