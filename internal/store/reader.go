package store

import (
	"context"
	"errors"
	"time"
)

// Reader reads ACROSS the pipelines in one database.
//
// Every read on a Store is scoped: the handle holds its pipeline and every
// method filters by it, which is what makes forgetting to scope impossible.
// That property is worth keeping exactly as it is, so a cross-pipeline read is
// a different TYPE rather than a nullable parameter threaded through the
// scoped methods — the alternative puts the footgun back, and puts it in the
// one place merkle hashing makes it dangerous.
//
// A Reader can therefore answer only questions that name their pipelines out
// loud. It cannot be handed to code expecting a Store, and there is no method
// here that silently means "all of them".
type Reader interface {
	// Pipelines is what this database actually holds.
	Pipelines(ctx context.Context) ([]PipelineRow, error)
	// PendingPipelines names every pipeline with a queued row waiting to be claimed: one question for the whole daemon, so an idle pipeline's workers ask the database nothing. A superset of what can be claimed right now, since a row a serial group or a pause holds back is still pending.
	PendingPipelines(ctx context.Context) ([]string, error)
	// Facts is what a page listing pipelines reads about each named one, in a fixed handful of statements however many are named. Every field is exactly what the scoped read of the same name answers (storetest holds them equal); a name the database has never heard of is absent.
	Facts(ctx context.Context, pipelines []string, queueLimit, historyLimit int) (map[string]PipelineFacts, error)
	// RecentRuns interleaves the named pipelines' runs, newest first. A name
	// the database has never heard of contributes nothing rather than failing:
	// the caller asked about a set, not about each one.
	RecentRuns(ctx context.Context, pipelines []string, limit int) ([]CrossRunRow, error)
	// Activity is the log of what people did, newest first, across every
	// pipeline — including ones since destroyed, by the name they had.
	Activity(ctx context.Context, filter ActivityFilter) ([]ActivityEntry, error)
	// ActivityTally is how many entries Activity(filter) would answer, and the newest of them (ok false when none), without reading them all: filter.Limit bounds the count as it bounds the listing, so a caller wanting "N or more" asks for one past N.
	ActivityTally(ctx context.Context, filter ActivityFilter) (count int, newest ActivityEntry, ok bool, err error)
	// Close releases the connection, unless this Reader borrowed one from a
	// Store — in which case closing is the Store's to do.
	Close() error
}

// PipelineFacts is one pipeline's answers to the scoped reads a listing makes of every pipeline.
type PipelineFacts struct {
	// Paused is Control.Paused, its own pause or PauseAll's; OwnPaused is PipelinePaused.
	Paused, OwnPaused bool
	Held              []HeldJob
	// PausedJobs is Queue.PausedJobs.
	PausedJobs  map[string]time.Time
	CheckErrors []CheckError
	// Approvals and Questions are the pending ones, oldest first.
	Approvals []Approval
	Questions []Question
	// Latest is LatestRunByJob and Finished is LatestFinishedRunByJob.
	Latest, Finished map[string]RunRow
	// Queue is ListTriggerQueue(queueLimit).
	Queue []QueueRow
	// History is ListRuns(job, historyLimit) for every job with a run.
	History map[string][]RunRow
}

// PipelineRow is one row of the pipelines table: what a state database
// actually holds, which is the question a shared one created and nothing
// asked.
type PipelineRow struct {
	Name string
	Path string
	// CurrentSHA is the revision a `steps pipeline set` made current, empty for a pipeline that only ever ran by hand; a daemon serves exactly the rows that have one.
	CurrentSHA string
	Paused     bool
	// OneOff is a pipeline `steps run --target` handed a daemon: served unpolled, and forgotten once it falls out of the daemon's last finished one-offs.
	OneOff bool
	Provenance
}

// CrossRunRow is a run plus the pipeline it belongs to. The pipeline is not
// optional: a feed that spans pipelines and cannot say which one a row came
// from is showing runs it has no route to.
type CrossRunRow struct {
	RunRow

	Pipeline string
}

// ErrNoState is a state database with no steps schema in it yet: one a writer
// is in the middle of creating, or a file somebody made with touch. Nothing
// has been recorded, which is an answer rather than a failure, and a driver
// distinguishes it from a version mismatch — telling an operator to delete the
// database their first run is this instant creating is the worst possible
// advice.
var ErrNoState = errors.New("state database has nothing recorded yet")

// ErrNoSuchPipeline is a name the state database has never heard of.
//
// It is the reason opening for reading RESOLVES a pipeline rather than
// registering one: a read that invents its own subject answers "no job runs
// recorded" to a typo, which is what a pipeline that has never run says too.
var ErrNoSuchPipeline = errors.New("no such pipeline in this state file")
