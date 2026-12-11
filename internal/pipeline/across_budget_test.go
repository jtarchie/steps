package pipeline

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/usage"
)

// The usage line appears whenever there is spend to report, this attempt's or an earlier one's, and never for a job that spent nothing.
func TestJobUsageIsReportedOnlyWhenSomethingWasSpent(t *testing.T) {
	spentNow := usage.NewRun(0)
	spentNow.Add(usage.Step{Step: "review", Total: 10})

	for name, c := range map[string]struct {
		usage *usage.Run
		want  string
	}{
		"nothing spent":          {usage.NewRun(0), ""},
		"spent this attempt":     {spentNow, "usage: 10 tokens across 1 agent step(s)"},
		"spent only by an older": {usage.NewResumedRun(0, 50), "(50 from earlier attempts)"},
	} {
		ctx, printed := plainOutput(t)
		reportJobUsage(ctx, c.usage)

		out := printed()
		if (c.want == "" && out != "") || !strings.Contains(out, c.want) {
			t.Errorf("%s: printed %q, want %q", name, out, c.want)
		}
	}
}

// TestBlockBudgetUnbindable pins when a block's own ceiling is decorative.
//
// Two things have to hold. The width has to cover every cell — otherwise a
// slot is contended for, a cell finishes and reports, and admission decides on
// real spend. AND the reservations have to be too small to reach the ceiling
// by themselves: nothing has reported when the last cell is admitted, so the
// most any admission can see is what the other cells hold, and (cells-1)
// reservations that never reach the ceiling admit everyone by construction.
//
// A reservation existing is NOT enough, which is the trap this pins.
func TestBlockBudgetUnbindable(t *testing.T) {
	t.Parallel()

	budgeted := func(reserve int) *blockBudget {
		ctx := usage.With(context.Background(), usage.NewRun(0))
		step := config.Step{Budget: &config.Budget{Tokens: 1000, ReservePerCell: reserve}}

		_, budget := newBlockBudget(ctx, &config.Config{}, step, nil)

		return budget
	}

	tests := []struct {
		name        string
		spend       *blockBudget
		maxInFlight int
		cells       int
		want        bool
	}{
		{"a width under the cell count binds", budgeted(0), 2, 6, false},
		{"a width equal to the cell count cannot bind", budgeted(0), 6, 6, true},
		{"a width above the cell count cannot bind", budgeted(0), 8, 6, true},
		{"no budget is never reported", &blockBudget{}, 8, 6, false},
		// A reservation big enough that the cells holding it reach the ceiling
		// binds at any width: 5 * 200 = 1000 refuses the sixth.
		{"a reservation that reaches the ceiling binds", budgeted(200), 8, 6, false},
		// Even a reservation far too small to reach the ceiling on its own
		// binds, because admission PAUSES once it is committed and the next
		// decision is made on what the finished cells really spent.
		{"a small reservation still binds", budgeted(1000 / 6), 6, 6, false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			if got := test.spend.unbindable(test.maxInFlight, test.cells); got != test.want {
				t.Errorf("unbindable(%d, %d) = %v, want %v", test.maxInFlight, test.cells, got, test.want)
			}
		})
	}
}

// newTestBlockBudget builds a block budget over a fresh job accumulator, and
// returns the SCOPED accumulator its cells run under — reporting through that
// is what a finished cell does, and what the block measures.
func newTestBlockBudget(t *testing.T, ceiling, reserve int) (*blockBudget, *usage.Run) {
	t.Helper()

	ctx := usage.With(context.Background(), usage.NewRun(0))
	step := config.Step{Budget: &config.Budget{Tokens: ceiling, ReservePerCell: reserve}}

	cellCtx, budget := newBlockBudget(ctx, &config.Config{}, step, nil)

	return budget, usage.From(cellCtx)
}

// TestBlockBudgetCellsAreBounded: a cell's accumulator must say it is bounded when only the block has a ceiling, or an agent whose provider reports no usage never warns that the block budget is unenforced.
func TestBlockBudgetCellsAreBounded(t *testing.T) {
	t.Parallel()

	_, cells := newTestBlockBudget(t, 1000, 0)
	if !cells.Bounded() {
		t.Error("cell accumulator under a budgeted block with an unbudgeted job: Bounded() = false, want true")
	}
}

// TestBlockBudgetReservesOnAdmit is the case a spent()-only ceiling could
// never bind: nothing has finished, so nothing has reported, and without a
// reservation every cell is admitted against a total of ~0.
//
// With one, the allowance is consumed up front. A cell that cannot fit is not
// refused outright — its reservation may yet be released — so this drives the
// PERMANENT half: once real spend reaches the ceiling, admission is over.
func TestBlockBudgetReservesOnAdmit(t *testing.T) {
	t.Parallel()

	// Room for exactly three cells at 200 apiece.
	spend, cells := newTestBlockBudget(t, 600, 200)

	for i := range 3 {
		if !spend.admit() {
			t.Fatalf("cell %d refused, want admitted: nothing has finished, so only reservations bound it", i)
		}
	}

	// They finish having spent the whole allowance.
	for range 3 {
		cells.Add(usage.Step{Total: 200})
		spend.settle()
	}

	if spend.admit() {
		t.Error("a fourth cell was admitted after the allowance was spent outright")
	}
}

// TestBlockBudgetAdmitWaitsForAReservation pins the difference between the two
// kinds of refusal, which is the whole correctness of admission.
//
// Spend only grows, so a spend-driven refusal is permanent. Reservations are
// released as cells finish, so a reservation-driven one is not — treating it
// as permanent truncated matrices nowhere near their ceiling. This admits to
// capacity, then proves the next admission BLOCKS until a settle rather than
// coming back false.
func TestBlockBudgetAdmitWaitsForAReservation(t *testing.T) {
	t.Parallel()

	spend, cells := newTestBlockBudget(t, 600, 200)

	for range 3 {
		spend.admit()
	}

	admitted := make(chan bool, 1)
	go func() { admitted <- spend.admit() }()

	select {
	case got := <-admitted:
		t.Fatalf("admit returned %v immediately; it must wait while only reservations stand in the way", got)
	case <-time.After(50 * time.Millisecond):
	}

	// A cell finishes far under its reservation, which frees the allowance.
	cells.Add(usage.Step{Total: 5})
	spend.settle()

	select {
	case got := <-admitted:
		if !got {
			t.Error("admit refused after a reservation was released with almost nothing spent")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("admit never woke after settle")
	}
}

// TestBlockBudgetSettleReleasesUnderspend is why this is a reservation and not
// a hard pre-allocation: a cell that comes in under its reserve hands the
// difference back, so later cells the ceiling would otherwise have refused
// still run.
func TestBlockBudgetSettleReleasesUnderspend(t *testing.T) {
	t.Parallel()

	spend, cells := newTestBlockBudget(t, 600, 200)

	// Three admitted, allowance fully reserved.
	for range 3 {
		spend.admit()
	}

	// All three finish having spent 10 each, not the 200 assumed.
	for range 3 {
		cells.Add(usage.Step{Total: 10})
		spend.settle()
	}

	if !spend.admit() {
		t.Error("a cell was refused after three cells came in far under reserve; settle must return the difference")
	}
}

// TestBlockBudgetAdmitsWithoutReservationAsBefore pins the fallback: a block
// with no reservation source admits on spent() alone, exactly as it did
// before reservations existed. An existing pipeline must not change behaviour
// because a new admission mode wants a number it never asked for.
func TestBlockBudgetAdmitsWithoutReservationAsBefore(t *testing.T) {
	t.Parallel()

	spend, cells := newTestBlockBudget(t, 600, 0)

	for i := range 5 {
		if !spend.admit() {
			t.Fatalf("cell %d refused with nothing spent and no reservation, want admitted", i)
		}

		spend.settle()
	}

	cells.Add(usage.Step{Total: 600})

	if spend.admit() {
		t.Error("admitted a cell after the ceiling was spent outright")
	}
}

// TestBlockBudgetRealSpendCatchesAnOverrun is the cost-safety property the
// reservation alone does NOT provide, and the reason a width below the cell
// count matters.
//
// A reservation is an assumption. When cells overrun it, what stops the block
// is the next wave reading their REAL spend — which only exists because the
// width forced them to finish first. Mirrors examples/pr-review.yml: three at
// a time, 900K reserved, each actually costing 1.2M against a 3.6M ceiling.
func TestBlockBudgetRealSpendCatchesAnOverrun(t *testing.T) {
	t.Parallel()

	spend, cells := newTestBlockBudget(t, 3_600_000, 900_000)

	for i := range 3 {
		if !spend.admit() {
			t.Fatalf("wave-1 cell %d refused with nothing spent", i)
		}
	}

	// Each overruns its reservation by a third.
	for range 3 {
		cells.Add(usage.Step{Total: 1_200_000})
		spend.settle()
	}

	if spend.admit() {
		t.Error("admitted a second wave after the first spent the whole allowance; the overrun went uncaught")
	}
}

// TestBlockBudgetIgnoresConcurrentSiblings is the regression for a block
// charged for work none of its cells did.
//
// spent() used to be a delta on the JOB's accumulator — "how much did the
// job's number move while I ran" — so an agent step running concurrently
// elsewhere in the plan (an in_parallel: branch beside the matrix) exhausted
// the block's allowance before one of its own cells had spent a token. The
// block then stopped admitting and blamed its cells.
func TestBlockBudgetIgnoresConcurrentSiblings(t *testing.T) {
	t.Parallel()

	job := usage.NewRun(0)
	ctx := usage.With(context.Background(), job)
	step := config.Step{Budget: &config.Budget{Tokens: 1500, ReservePerCell: 100}}

	cellCtx, spend := newBlockBudget(ctx, &config.Config{}, step, nil)

	// Something else in the job spends more than the block's whole allowance.
	job.Add(usage.Step{Step: "unrelated-sibling", Total: 2000})

	if got := spend.spent(); got != 0 {
		t.Errorf("block spent = %d after a sibling elsewhere spent 2000, want 0", got)
	}

	if !spend.admit() {
		t.Error("the block refused a cell because of spend that was not its own")
	}

	// Its own cells still count, through the scoped accumulator they run under.
	usage.From(cellCtx).Add(usage.Step{Step: "cell", Total: 1500})

	if got := spend.spent(); got != 1500 {
		t.Errorf("block spent = %d after one of its own cells spent 1500, want 1500", got)
	}
}

// TestScopedCellSpendStillReachesTheJob is the other half: scoping the block's
// view must not hide its cells from the job's ceiling, or a matrix would be a
// way around the backstop.
func TestScopedCellSpendStillReachesTheJob(t *testing.T) {
	t.Parallel()

	job := usage.NewRun(1000)
	ctx := usage.With(context.Background(), job)
	step := config.Step{Budget: &config.Budget{Tokens: 5000}}

	cellCtx, _ := newBlockBudget(ctx, &config.Config{}, step, nil)

	exceeded := usage.From(cellCtx).Add(usage.Step{Step: "cell", Total: 1200})

	if !exceeded {
		t.Error("a cell overrunning the JOB ceiling reported no breach through the scoped accumulator")
	}

	if got := job.Total(); got != 1200 {
		t.Errorf("job total = %d, want 1200: a cell's spend must reach the job accumulator exactly once", got)
	}
}

// TestBlockBudgetReportNamesWhatAdmissionWeighed: the stop line carries spend AND the reservations still standing, grouped in thousands, since "0 of 3,600,000" would name a number that had no part in the decision.
func TestBlockBudgetReportNamesWhatAdmissionWeighed(t *testing.T) {
	t.Parallel()

	budget, cells := newTestBlockBudget(t, 3_600_000, 1_200_000)
	if !budget.admit() {
		t.Fatal("first cell refused against an untouched allowance")
	}

	cells.Add(usage.Step{Total: 1_234_567})

	ctx, printed := plainOutput(t)
	budget.report(ctx, "j", 1, 6)

	want := "budget: across stopped after 1 of 6 cells (2,434,567 of 3,600,000 tokens committed: 1,234,567 spent, 1,200,000 reserved by cells still running)"
	if got := printed(); !strings.Contains(got, want) {
		t.Errorf("printed %q, want it to contain %q", got, want)
	}
}
