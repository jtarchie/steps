package store

import (
	"context"
	"time"
)

// Versions is resource version history and the three marks kept against it:
// what a check SAW, what a job PASSED, and how far a job has CONSUMED.
//
// One facet rather than two because the marks are meaningless without the
// history they point into — a passed row cascades off the version it names, so
// a cap on one is a cap on the other.
type Versions interface {
	// RecordVersions files what a check reported and prunes beyond limit,
	// returning how many were new to check-history. A version already filed
	// keeps its discovery order. Zero means no limit, as Retention's fields
	// do; a negative limit prunes at DefaultResourceVersionCap.
	RecordVersions(ctx context.Context, resourceName string, versions []map[string]any, limit int) (int, error)
	// BackfillVersions files the versions a check from an older version reported ahead of the first one already filed, in report order BELOW every filed version, and returns how many. Nothing filed moves, so "latest" and every job's consumed mark stand: Concourse renumbers the whole report to the top instead (docs/conformance.md). It never prunes; the next RecordVersions does, oldest first.
	BackfillVersions(ctx context.Context, resourceName string, versions []map[string]any) (int, error)
	ResourceVersionsJSON(ctx context.Context, resourceName string) ([]VersionKey, error)
	VersionOrders(ctx context.Context, resourceName string) (map[VersionKey]int64, error)
	// RecordVersionOrder files a version no check reported (a put's, or one a job resolved itself) if it is not already known, and answers its order. With a limit it then prunes the run-filed versions beyond the newest limit, as RecordVersions prunes a check's, except the one just filed and any a passed: record, a recorded run input, a pending or running trigger_queue pin or a held pin (HoldPins) still names (RecordVersions spares all but the passed: ones too). Check-filed rows are RecordVersions' to prune, since only it knows the window a check still reports. Zero means no prune; negative is DefaultResourceVersionCap.
	RecordVersionOrder(ctx context.Context, resourceName string, version VersionKey, limit int) (int64, error)
	// HoldPins replaces the pins this handle holds that no queue row records (HeldPin), and every later prune of RecordVersions, RecordVersionOrder and RecordDelivery spares what they name (HeldVersions). Process memory, not a row: they are the configuration's and the command line's, set again wherever either is adopted.
	HoldPins(pins []HeldPin)
	GreenVersions(ctx context.Context, resourceName string, upstreamJobs []string) ([]map[string]any, error)
	RecordCheckedVersion(ctx context.Context, resourceName string, version VersionKey) error
	// CompareAndSetCheckedVersion moves the checked version to next only if it is still expected — or, with expectedFound false, still absent — reporting whether it moved. It is how a poll advances a resource something else may have advanced since the poll read it.
	CompareAndSetCheckedVersion(ctx context.Context, swap CheckedSwap) (bool, error)
	LastChecked(ctx context.Context, resourceName string) (CheckedResource, bool, error)
	CheckedResources(ctx context.Context) ([]CheckedResource, error)
	// RecordCheckError files why a resource's check failed; an empty message
	// clears what was filed. A check that errors leaves the recorded version
	// exactly where it was — which is correct, and which is why a failing
	// resource is otherwise indistinguishable from a quiet one.
	RecordCheckError(ctx context.Context, resourceName, message string) error
	// CheckErrors is every resource whose last check failed, by name. It is
	// kept apart from CheckedResources because the two answer different
	// questions about different rows: a resource that has never checked
	// successfully has an error and no version at all.
	CheckErrors(ctx context.Context) ([]CheckError, error)
	RecordPassedVersion(ctx context.Context, pass Pass) error
	// RecordPassedVersions is RecordPassedVersion for a whole build's
	// versions in one transaction: all of them land or none does.
	RecordPassedVersions(ctx context.Context, passes []Pass) error
	PassedVersions(ctx context.Context, jobName string, limit int) ([]PassedVersion, error)
	HasPassedVersionSet(ctx context.Context, jobName string, want map[string]VersionKey) (bool, error)
	// PassedSet is the newest versions that satisfy every passed: constraint, resource to the upstream jobs it names, at once: per upstream job one green build holding every resource it constrains, the jobs agreeing on any resource they share (see ResolvePassedSet). A build is newer by the discovery order of its versions, so a rerun of an old build does not jump ahead. found is false when no build combination satisfies them all; no constraints are vacuously found.
	PassedSet(ctx context.Context, constraints map[string][]string) (map[string]VersionKey, bool, error)
	// NewestVersion is the newest version a check filed for the resource — what a get with no gate resolves "latest" to.
	NewestVersion(ctx context.Context, resourceName string) (VersionKey, bool, error)
	ConsumedMark(ctx context.Context, jobName, resourceName string) (int64, error)
	RecordConsumedMark(ctx context.Context, jobName, resourceName string, order int64) error
	// RecordRunInput files the versions a run was created with, all of them in one statement: a trigger judging whether the job already built these versions reads between writes, and a build seen with some of its inputs was given a second build.
	RecordRunInput(ctx context.Context, runID string, inputs ...RunInput) error
	RunInputs(ctx context.Context, runID string) ([]RunInput, error)
	// JobBuiltVersion reports whether any run of the job, however it ended, took this version of the resource as an input: VersionRuns asked of one job, without reading every run of every job that took it.
	JobBuiltVersion(ctx context.Context, jobName, resourceName string, version VersionKey) (bool, error)
	// RecordVersionMetadata keeps a version's metadata — what its resource
	// said about it when it was fetched or published, events.EncodeFacts'
	// JSON — filing the version first if nothing has. The newest answer
	// replaces the last; "" is never written over what is kept.
	RecordVersionMetadata(ctx context.Context, resourceName string, version VersionKey, metadata string) error
	// VersionMetadata is the metadata kept for each of versions that has any.
	VersionMetadata(ctx context.Context, resourceName string, versions []VersionKey) (map[VersionKey]string, error)
	// VersionRuns is every run that took one of versions of the resource as
	// an input, newest first. Naming the versions bounds the read by what a
	// caller shows rather than by run history, which zero leaves unbounded;
	// none named is none read.
	VersionRuns(ctx context.Context, resourceName string, versions []VersionKey) ([]VersionRun, error)
	// RecordResourceConfigs files the configuration each named resource is now under, by name to hash, and returns, sorted, the resources whose filed hash differed: each has lost its versions, check cursor, check error, passed: records and every: marks, as a new configuration in Concourse starts a new version history. A resource filed for the first time adopts what it has. Resources not named are left alone, as Concourse keeps a removed resource's history.
	RecordResourceConfigs(ctx context.Context, configs map[string]string) ([]string, error)
	// ResourceConfiguredAt is when the resource's configuration was first filed or last changed: where its history here begins. Zero for a resource nothing has filed, and for one filed before this was kept.
	ResourceConfiguredAt(ctx context.Context, resourceName string) (time.Time, error)
}

// CheckedSwap moves a resource's checked version from Expected to Next.
// ExpectedFound false expects no checked version at all, and Expected is
// then ignored.
type CheckedSwap struct {
	Resource      string
	Expected      VersionKey
	ExpectedFound bool
	Next          VersionKey
}

// Pass is a version a job went green against, and the build it went green
// in: a downstream fan-in asks whether its versions passed in ONE build.
type Pass struct {
	JobName  string
	Resource string
	Version  VersionKey
	BuildID  string
}

// VersionRun is one run that took a version of a resource as an input.
type VersionRun struct {
	Version VersionKey
	Run     RunRow
}

// RunInput is a version a run was created with, keyed by the get it was
// bound under: two gets of one resource in a run each keep their own.
type RunInput struct {
	Input    string     `json:"input"`
	Resource string     `json:"resource"`
	Version  VersionKey `json:"version"`
}

// CheckedResource is a resource's last observed version.
type CheckedResource struct {
	Name      string
	Version   VersionKey
	CheckedAt time.Time
}

// CheckError is a resource whose last check failed, and what it said.
//
// Recorded because a failing check is otherwise SILENT: the poll aborts on
// the first resource that errors, the recorded version stays where it was,
// and the only trace is a log line on the machine running the daemon.
type CheckError struct {
	Name     string
	Message  string
	FailedAt time.Time
}

// PassedVersion is one resource version a job succeeded against.
type PassedVersion struct {
	Resource   string
	Version    VersionKey
	RecordedAt time.Time
	// Metadata is the version's own, as RecordVersionMetadata kept it.
	Metadata string
}
