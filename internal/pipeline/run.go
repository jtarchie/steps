package pipeline

import (
	"context"
	"time"

	"github.com/jtarchie/steps/internal/workspace"
)

// Run is what a caller decides about one job run before it starts. These
// were context values once, and a value read off a context is one nothing
// checks a caller for: a rerun key could override a positional --force, and
// shims existed only to forward to internal/agent, which RunJob now feeds
// from here. What stays on the context is what other packages read (the
// events bus, run and step ids, agent's own values) and what a poll reads as
// well as a run — workers, the shared registry, leases, --keep-workspace and
// --no-preflight — because a poll has no Run.
type Run struct {
	// hostSleepTicks stands in for the host-sleep watch's ticker, so a test can move the clock; nil outside tests.
	hostSleepTicks <-chan time.Time
	// Provider materializes every build/step workspace the run needs.
	Provider workspace.Provider
	// Pinned names one version by its fields. It applies to each get whose versions carry those fields; any other get takes its own pin or the latest (resource.ResolveVersions).
	Pinned map[string]string
	// Force (--force) runs every step: neither the chain skip nor the step cache answers for one, though what the run makes is still recorded and filed.
	Force bool
	// RunAll bypasses the chain skip only, leaving the step cache to answer: what `steps test` asks, so its asserts are evaluated on every run without re-earning cached work.
	RunAll bool
	// ID fixes the id of the run RunJob starts, so a caller can address that
	// run — to abort it — before it exists. Empty mints one; a resume keeps
	// the id of the run it continues.
	ID string
	// RerunOf names the recorded run this one re-runs, from the top and
	// against the versions it was created with; see PrepareRerun. Implies
	// Force.
	RerunOf string
	// ReopenTaken makes the `version: every` cursor stop filtering, so
	// versions an earlier run already took are fanned out again. Only `steps
	// test` asks: its execution assertions must hold on every rerun against
	// one state file. Force does not imply it (#145) — replaying a resource's
	// history repeats effects the cache never skips.
	ReopenTaken bool
	// Backlog is told, as the run takes its version, how many input sets are
	// still waiting behind it. The daemon queues the job again; `steps run`
	// says so, building one version per invocation as `fly trigger-job`
	// does. Told at the take rather than at the finish, so the next build can
	// start beside this one when max_in_flight allows it.
	Backlog func(ctx context.Context, sets int)
	// Answers are --answer seeds for ask_user; see ParseAnswers.
	Answers []AnswerSeed
	// AnswerDB is the --db a parked step's printed answer command needs, ""
	// when the read commands' default already opens this run's state.
	AnswerDB string
	// ExternalURL is the daemon's address, published to every step as
	// STEPS_URL.
	ExternalURL string
	// QueueID is the daemon's queue row this run was claimed from, recorded with the run so a restart can resume it; zero for a run no queue started.
	QueueID int64
	// Inputs replaces each named get with a folder on this machine: its resource is neither checked nor fetched, and the folder's version is never recorded as one of the resource's.
	Inputs map[string]Upload
	// Interrupted reports that the run was cancelled because its process is going down, not because anybody stopped it: the run is left running for the next start to resume rather than closed aborted. Nil for a run nothing resumes.
	Interrupted func() bool

	// setIndex builds the index-th waiting set instead of the oldest, and
	// builds hands the job assert to the BuildEveryVersion judging every run
	// of it; only BuildEveryVersion sets either.
	setIndex int
	builds   *jobBuilds
}
