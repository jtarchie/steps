package store

import (
	"context"
	"errors"
	"time"
)

// Runs is one row per invocation: what --resume continues and what the
// history views list.
type Runs interface {
	// StartRun mints a run. An id some run already holds is ErrRunExists,
	// never an overwrite.
	StartRun(ctx context.Context, run NewRun) error
	// ResumeRun continues a run this pipeline already has, ErrNoSuchRun
	// otherwise.
	ResumeRun(ctx context.Context, id, workspaceDir, configSHA string) error
	// ResumableRuns is every run of this pipeline still recorded running, or that a queue row still waits to resume (a restart before its resume started): at startup, the ones a restart may resume, whose workspaces must survive the stale-build sweep.
	ResumableRuns(ctx context.Context) ([]RunRow, error)
	FinishRun(ctx context.Context, id string, status RunStatus) error
	// RecordRunStep marks one pass of a step of a run done. buildID is "<run>#0" inside
	// the build a get triggers and the bare run id before it.
	RecordRunStep(ctx context.Context, runID string, step RunStep) error
	RecordRunParent(ctx context.Context, runID, parentID string) error
	// RecordRunRerun marks a run as a rerun of another (fly rerun-build).
	RecordRunRerun(ctx context.Context, runID, originalID string) error
	// CompletedRunSteps returns what a run finished, in completion order.
	CompletedRunSteps(ctx context.Context, runID string) ([]RunStep, error)
	// ListRuns returns a job's runs newest first. Zero means no limit, the
	// convention everywhere here.
	ListRuns(ctx context.Context, jobName string, limit int) ([]RunRow, error)
	// FindRuns is ListRuns narrowed and paged, newest first: the runs page's one query.
	FindRuns(ctx context.Context, query RunQuery) ([]RunRow, error)
	LatestRunByJob(ctx context.Context) (map[string]RunRow, error)
	// LatestFinishedRunByJob is each job's newest run that is no longer
	// running, reruns included, as ListRuns includes them.
	LatestFinishedRunByJob(ctx context.Context) (map[string]RunRow, error)
	RunsUsingNode(ctx context.Context, hash string, limit int) ([]RunRow, error)
	FindRunRow(ctx context.Context, id string) (RunRow, bool, error)
	FirstRunSince(ctx context.Context, jobName string, since time.Time) (RunRow, bool, error)
	// SaveRunTree records what one build tree of a run holds outside itself, replacing what it recorded before; ErrNoSuchRun for a run this pipeline does not have.
	SaveRunTree(ctx context.Context, runID string, tree RunTree) error
	// RunTree reads it back, false when the run recorded nothing for that tree.
	RunTree(ctx context.Context, runID, name string) (RunTree, bool, error)
}

// RunTree is a build tree's record of the artifacts it holds elsewhere (a worker, the store), which a resume or a replay continues from when the process that made them is gone.
type RunTree struct {
	// Name is the tree's directory name: a run's job build and the build its get triggered are two trees.
	Name string
	// Filed says the tree itself was removed with nothing left in it: every artifact it had is in Holds, so its absence from disk is not a loss.
	Filed bool
	// Holds is the workspace's own encoding of the holds, opaque here.
	Holds string
}

// RunQuery narrows FindRuns. Every field is optional; the zero value is ListRuns over every job with no limit.
type RunQuery struct {
	// Job keeps one job's runs.
	Job string
	// Text keeps runs whose id, job, stored status, starter or any input version holds it, ignoring case. The input versions are the point: they are the only text that says WHICH fault, PR or message a run handled, and that is what a person types.
	Text string
	// Statuses also keeps a run in one of these, whatever Text says: the caller's way to let the word a reader SEES ("passed") find what is stored ("succeeded"), which this package cannot translate.
	Statuses []RunStatus
	// Status keeps only runs in this status, whatever Text says: the status chip, which narrows rather than widens.
	Status RunStatus
	// Before keeps runs older than this one, in ListRuns' order (started_at, then insertion). A keyset, not an offset, so a run arriving while someone reads page two does not shift every row they have not reached. A run that no longer exists (reaped) keeps nothing, rather than silently restarting at the newest.
	Before string
	Limit  int
}

// RunStatus is where a run is: running until FinishRun records how it ended.
type RunStatus string

// The statuses a run is recorded with.
const (
	RunRunning   RunStatus = "running"
	RunSucceeded RunStatus = "succeeded"
	RunFailed    RunStatus = "failed"
	// RunErrored is a run the machinery broke (outcome.Errored: a get with no version, docker, a lost worker) rather than one a step said no to. It resumes, holds and diffs as failed does; only its word and mark differ, since the fix is elsewhere. Runs recorded before it existed stay failed.
	RunErrored RunStatus = "errored"
	RunAborted RunStatus = "aborted"
	// RunSuperseded is a run stopped because a newer version of what it built arrived (supersede:): an abort the pipeline asked for, never a failure.
	RunSuperseded RunStatus = "superseded"
)

// Unfinished reports a run that ended without finishing its work, which a resume can continue: failed or errored. Aborted and superseded were stopped on purpose.
func (s RunStatus) Unfinished() bool { return s == RunFailed || s == RunErrored }

// NewRun is what StartRun mints a run from.
type NewRun struct {
	ID      string
	JobName string
	// Workspace is the directory the run's steps execute in, and what a
	// resume continues from.
	Workspace string
	// ConfigSHA is the configuration the run executes, empty for a caller
	// that loaded no pipeline file.
	ConfigSHA string
	// QueueID is the trigger_queue row that started this run, zero for a run no queue started; recorded on that row, so a restart knows which run to resume.
	QueueID int64
	// CreatedBy is who started a run no queue row did. A queued run takes its row's requester instead, read in the same statement that records the run, so nothing between the claim and the start can lose it.
	CreatedBy string
}

// RunStep is one step a run finished. Index is relative to the walk it ran
// in — the walk after a get counts from zero again — so it names a step only
// together with BuildID.
type RunStep struct {
	BuildID string
	Index   int
	// Visit is which pass of the walk through Index this is, from 1: a to: route that sends the walk back through a step records a row per pass, so a resume replays each pass as it happened rather than the last one only.
	Visit int
	Name  string
	// Outcome is the routing key the pass produced (success, failure, or an agent's verdict), empty for a pass that executed nothing (a when: guard skipped it, or it predates this column). A resume routes on it and counts it toward max_visits, which the walk cannot re-derive without running the step.
	Outcome string
	// Hash is the node the step left for the next one to chain from, so a resume that skips it hashes what follows exactly as the first attempt did. Empty for a step recorded before it was kept.
	Hash string
}

// RunRow is one run invocation as the history views read it: the resume
// record plus the finish timestamp that makes a duration answerable.
type RunRow struct {
	ID         string
	JobName    string
	Workspace  string
	Status     RunStatus
	StartedAt  time.Time
	FinishedAt time.Time
	// ParentRunID is the run a replay forked from, empty for an ordinary run.
	// It is what lets a tuning session read as a session rather than as a pile
	// of unrelated runs that happen to share a job.
	//
	// Filled by EVERY query that builds a RunRow, deliberately: it was briefly
	// selected by only one of them, which made Replayed() answer differently
	// depending on which call site had loaded the row — the jobs list said a
	// forked run was ordinary while its own page linked its parent. That is
	// what the driver's one shared column list exists to make impossible.
	ParentRunID string
	// ConfigSHA is the configuration this run executed, empty for a run
	// started by a caller that loaded no pipeline file. Selected by every
	// RunRow query for the same reason ParentRunID is.
	ConfigSHA string
	// RerunOf is the run this one re-ran against the versions it was created with, empty for any other run. Selected by every RunRow query for the same reason ParentRunID is.
	RerunOf string
	// CreatedBy is the stored form of who or what started the run (actor.Parse reads it), empty for a run recorded before anyone was. Selected by every RunRow query for the same reason ParentRunID is.
	CreatedBy string
}

// Rerun reports a run made by retrying another.
func (r RunRow) Rerun() bool { return r.RerunOf != "" }

// Replayed reports a run forked from another by --replay.
func (r RunRow) Replayed() bool { return r.ParentRunID != "" }

// Duration is how long the run took, or how long it has been going when it
// has not finished. Zero when the run never started.
func (r RunRow) Duration() time.Duration {
	if r.StartedAt.IsZero() {
		return 0
	}

	if r.FinishedAt.IsZero() {
		return time.Since(r.StartedAt)
	}

	return r.FinishedAt.Sub(r.StartedAt)
}

var (
	// ErrRunExists is a MINT against an id some run already holds.
	//
	// Loud on purpose, and the whole reason StartRun is not an upsert. A run
	// id is a single global key, and an upsert answered a collision by taking
	// the existing row OVER: a finished run flipped back to running and its
	// workspace repointed, while the row kept the old job name and the old
	// pipeline — so every child row the new run wrote hung off a record
	// describing a different run of a different job. A build that refuses to
	// start is a bad afternoon; that was silent history corruption, and
	// nothing downstream could tell it had happened.
	ErrRunExists = errors.New("a run with this id already exists")
	// ErrNoSuchRun is a RESUME of, or a run-scoped write to, a run this pipeline does not have.
	ErrNoSuchRun = errors.New("no run with this id")
)
