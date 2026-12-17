package config

import "testing"

// The daemon's ceiling lands in each unit a runner the agent may be served by enforces: dollars for a CLI, tokens for a hosted provider, both for a hosted primary with a CLI fallback, so failing over escapes neither.
func TestCapAgentBudgetsTakesTheUnitTheRunnerEnforces(t *testing.T) {
	t.Parallel()

	cfg := &Config{Agents: []Agent{
		{Name: "cli", Source: AgentSource{Model: "@claude/sonnet"}, Budget: &Budget{USD: 20}},
		{Name: "failover", Source: AgentSource{Model: "openrouter/x/y"}, Fallback: []AgentFallback{{Source: AgentSource{Model: "@claude/sonnet"}}}},
		{Name: "cli-first", Source: AgentSource{Model: "@claude/sonnet"}, Fallback: []AgentFallback{{Source: AgentSource{Model: "openrouter/x/y"}}}},
		{Name: "hosted", Source: AgentSource{Model: "openrouter/x/y"}},
	}}

	cfg.CapAgentBudgets(1000, 5)

	for name, want := range map[string]Budget{"cli": {USD: 5}, "failover": {Tokens: 1000, USD: 5}, "cli-first": {Tokens: 1000, USD: 5}, "hosted": {Tokens: 1000}} {
		agent, _ := cfg.FindAgent(name)
		if agent.Budget == nil || *agent.Budget != want {
			t.Errorf("%s: budget = %+v, want %+v", name, agent.Budget, want)
		}
	}
}
