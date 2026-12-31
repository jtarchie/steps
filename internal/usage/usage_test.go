package usage

import "testing"

func TestRunUsageCeilingIsReachableNotExceeded(t *testing.T) {
	t.Parallel()

	job := NewRun(100)

	if job.WouldExceed(100) {
		t.Error("100 pending of a 100-token job budget would exceed it")
	}

	if job.Add(Step{Step: "a", Total: 100}) {
		t.Error("spending exactly the 100-token job budget exceeded it")
	}

	if !job.WouldExceed(1) {
		t.Error("one token past the job budget would not exceed it")
	}

	if !job.Add(Step{Step: "b", Total: 1}) {
		t.Error("one token past the job budget did not exceed it")
	}

	unbounded := NewRun(0)

	if unbounded.WouldExceed(1) || unbounded.Add(Step{Step: "a", Total: 1}) {
		t.Error("a job with no budget tripped a ceiling")
	}
}

// TestRunUsageWithoutABudgetNeverTrips keeps reporting free of enforcement.
func TestRunUsageWithoutABudgetNeverTrips(t *testing.T) {
	t.Parallel()

	run := NewRun(0)

	if run.Add(Step{Step: "planner", Total: 1_000_000}) {
		t.Error("a job with no budget reported a breach")
	}

	if run.Total() != 1_000_000 {
		t.Errorf("Total() = %d, want 1000000 — usage is counted regardless", run.Total())
	}

	if len(run.Steps()) != 1 {
		t.Errorf("Steps() = %d entries, want 1", len(run.Steps()))
	}
}

func TestRunBoundedWalksTheParentChain(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		run  *Run
		want bool
	}{
		{name: "own ceiling", run: NewRun(1), want: true},
		{name: "none", run: NewRun(0)},
		{name: "scoped under a ceiling", run: NewScopedRun(NewScopedRun(NewRun(1))), want: true},
		{name: "scoped under none", run: NewScopedRun(NewRun(0))},
		{name: "under a bounded scope with no job ceiling", run: NewScopedRun(NewBoundedScopedRun(NewRun(0))), want: true},
	} {
		if got := tc.run.Bounded(); got != tc.want {
			t.Errorf("%s: Bounded() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestASiblingsInFlightSpendCountsAgainstTheCeiling: concurrent steps each used to weigh only their own spend, so N of them could overshoot the cap N-fold.
func TestASiblingsInFlightSpendCountsAgainstTheCeiling(t *testing.T) {
	t.Parallel()

	job := NewRun(100)
	block, branch := NewScopedRun(job), NewScopedRun(job)

	block.Spend(60)

	if branch.WouldExceed(40) || !branch.WouldExceed(41) {
		t.Error("a branch did not weigh its sibling's 60 in-flight tokens against the 100-token job")
	}

	branch.Spend(50)

	if branch.Exceeded() != job {
		t.Error("the breached ceiling is the job's, through the scoped accumulator that has none")
	}

	block.Settle(Step{Step: "a", Total: 60}, 60)

	if job.Spent() != 110 || job.Total() != 60 || block.Total() != 60 || branch.Total() != 0 {
		t.Errorf("after settling: job spent %d total %d, block %d, branch %d; want 110, 60, 60, 0", job.Spent(), job.Total(), block.Total(), branch.Total())
	}

	if got := job.RunningTotals(Step{Step: "c", Total: 20}); got != "a 60 -> still running 30 -> c 20 (tripped here)" {
		t.Errorf("RunningTotals = %q", got)
	}
}
