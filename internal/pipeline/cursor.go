package pipeline

// The `get: version: every` cursor: which versions a job has already fanned
// out over, so a second trigger does not redo the first one's work.
//
// Why this is not the merkle cache's job, since that is the first place anyone
// looks: the version IS part of a get node's hashed content, so a chain re-run
// against a version it already ran hashes identically and is skipped. But
// merkle.UncacheableReason deliberately never skips an `agent:` or a
// `put:` — one is non-deterministic, the other's whole worth is an effect on
// the outside world — so a plan containing either re-executes for every
// version the check still returns. The cache avoids recomputing a VALUE; it
// was never a mechanism for avoiding repeating an EFFECT. That belongs one
// layer up, in deciding which versions to fan out over at all.
//
// Concourse does the same thing with a per-job cursor over versions the job
// has not built: NextEveryVersion (atc/db/versions_db.go) reads the versions a
// build was CREATED with (build_resource_config_version_inputs) and filters on
// build status nowhere, so a version taken by a failed build stays taken. This
// follows that exactly — see runGetStep. What this cannot do is resurrect:
// it decides which of the versions steps HAS that a job still owes work on.
// Which versions steps has is resource_versions' answer, and a version
// pruned from there is beyond both.

import (
	"context"
	"fmt"
	"log/slog"
	"slices"

	"github.com/jtarchie/steps/internal/config"
	rsrc "github.com/jtarchie/steps/internal/resource"
	"github.com/jtarchie/steps/internal/store"
)

// versionCursor answers "has this job already taken this version", for the
// resources one job's plan fans out over.
type versionCursor struct {
	// marks is resource name -> the highest check_order this job has taken.
	// Loaded once per run, before planning, so the plan-time and run-time
	// views cannot drift apart mid-run as versions are consumed.
	marks map[string]int64
	// orders maps a version's canonical JSON to its check_order, for the
	// resources this job reads. A version with no entry has never been
	// recorded, so it sits above every mark and is still to do.
	orders map[string]map[store.VersionKey]int64

	// suppress is false only when a caller asked for taken versions to be
	// reopened (`steps test`), never under --force (#145). It gates only
	// `has`: the run still RECORDS what it took. A resume does not lift it
	// either: its builds come from the run's own record (resumeInputSets),
	// never from this filter.
	suppress bool
}

// loadVersionCursor reads the consumed set for every resource this job fans
// out over. A job with no `version: every` get reads nothing and allocates
// nothing, which is nearly every job.
//
// A store failure is returned rather than swallowed: guessing "nothing is
// consumed" would re-run every visible version — the exact behaviour this
// exists to stop — and guessing the opposite would silently skip real work.
//
// suppress is false only for `steps test`. The cursor is still built and still
// records; only the filtering is switched off.
func loadVersionCursor(ctx context.Context, st store.Versions, job *config.Job, suppress bool) (*versionCursor, error) {
	var resources []string

	seen := map[string]bool{}

	for _, step := range job.BuildGets() {
		if !fansOutOverEveryVersion(step) {
			continue
		}

		name := step.GetResourceName()
		if seen[name] {
			continue
		}

		seen[name] = true

		resources = append(resources, name)
	}

	if len(resources) == 0 {
		return nil, nil //nolint:nilnil // "no cursor needed" is the common case, and a nil *versionCursor is a valid receiver
	}

	cursor := &versionCursor{
		marks:    make(map[string]int64, len(resources)),
		orders:   make(map[string]map[store.VersionKey]int64, len(resources)),
		suppress: suppress,
	}

	for _, name := range resources {
		mark, err := st.ConsumedMark(ctx, job.Name, name)
		if err != nil {
			return nil, err //nolint:wrapcheck // ConsumedMark already names the job
		}

		orders, err := st.VersionOrders(ctx, name)
		if err != nil {
			return nil, err //nolint:wrapcheck // VersionOrders already names the resource
		}

		cursor.marks[name] = mark
		cursor.orders[name] = orders
	}

	return cursor, nil
}

// The run and plan paths do not read the poller's check cursor
// (resources.checked_version_json), and must not: it means "the newest version the POLLER
// has dispatched" and it advances as soon as a poll enqueues work, so a job
// re-deriving its versions against it asks a different question than the
// poll did and gets nothing. That is not a limitation any more, because they
// no longer re-derive at all — they read history.
//
// resourceHistory answers "which versions of this resource exist", from
// resource_versions, in the order they were discovered.
//
// It replaces handing versions to a job on its queue row. The poll's answer
// used to have to be CARRIED because asking a cursor-driven check twice
// returns two different answers; a lookup is repeatable, which is what makes
// plan time and run time able to agree without anything being threaded
// between them.
//
// What stops a job repeating work is unchanged and separate: the consumed
// set above, keyed to what a job actually took.
type resourceHistory struct {
	versions map[string][]map[string]any
	// gated marks resources whose list is a passed: verdict rather than raw
	// history. For those, EMPTY is an answer — "nothing has passed" — and
	// must not fall back to a check that would resolve around the gate.
	gated map[string]bool
	// together is, per gated resource no get fans out over, its version in the set that passed upstream together (store.Versions.PassedSet) — nil when no set did — so latest builds a pair the trigger judged rather than each resource's newest green version alone.
	together map[string]map[string]any
}

// loadResourceHistory reads the history of every resource this job gets, once
// up front — the same reason the consumed set is read once: the planner and
// the executor have to judge the same list, and a lazy per-resource read
// could see a poll land between them.
func loadResourceHistory(ctx context.Context, st store.Versions, job *config.Job) (*resourceHistory, error) {
	history := &resourceHistory{versions: map[string][]map[string]any{}, gated: map[string]bool{}, together: map[string]map[string]any{}}

	// A passed:-constrained resource resolves among GREEN versions, not raw
	// history. Enforcing the gate here — at resolution — is what makes it a
	// gate at all: checked only at trigger time, it judged a world that could
	// change before a worker claimed the job (a newer, untested version
	// arriving in between was then built as "latest"), and a manual
	// `steps run` never consulted it in the first place. Resolution is the
	// one door every run comes through.
	//
	// The list may legitimately be EMPTY — nothing has passed yet — and empty
	// is an answer, not an absence: the get fails with "no versions
	// available" rather than falling back to a check that would bypass the
	// gate. Note a --pin still overrides; naming a version is an instruction.
	constraints := job.PassedConstraints()

	together, err := passedTogether(ctx, st, constraints)
	if err != nil {
		return nil, err
	}

	for _, name := range job.GetResourceNames() {
		var versions []map[string]any

		if upstreams, constrained := constraints[name]; constrained {
			history.gated[name] = true

			versions, err = st.GreenVersions(ctx, name, upstreams)
			if versions == nil {
				versions = []map[string]any{}
			}

			// ponytail: a version: every get still walks green versions one at a time by its cursor, uncorrelated with the job's other gates; Concourse's group resolver pages every-inputs by build too.
			if !slices.ContainsFunc(job.ResourceGets(name), fansOutOverEveryVersion) {
				history.together[name] = together[name]
			}
		} else {
			versions, err = checkedVersions(ctx, st, name)
		}

		if err != nil {
			return nil, err
		}

		history.versions[name] = versions
	}

	return history, nil
}

// passedTogether decodes the job's PassedSet; an empty map when no set passed, so every gated resource reads as having none.
func passedTogether(ctx context.Context, st store.Versions, constraints map[string][]string) (map[string]map[string]any, error) {
	together := map[string]map[string]any{}

	if len(constraints) == 0 {
		return together, nil
	}

	set, found, err := st.PassedSet(ctx, constraints)
	if err != nil || !found {
		return together, err //nolint:wrapcheck // the store names the job
	}

	for resource, encoded := range set {
		version, err := store.DecodeVersion(encoded)
		if err != nil {
			return nil, fmt.Errorf("could not read the passed version of %q: %w", resource, err)
		}

		together[resource] = version
	}

	return together, nil
}

// resolvable is get's list as a get resolves it: a fan-in's set that passed together goes last, where latest takes it, and a pin still finds any green version; none passed together is none at all.
func (h *resourceHistory) resolvable(resourceName string) []map[string]any {
	versions := h.get(resourceName)

	if h == nil {
		return versions
	}

	pick, decided := h.together[resourceName]
	if !decided {
		return versions
	}

	if pick == nil {
		return []map[string]any{}
	}

	key, _ := encodeVersion(pick)
	ordered := make([]map[string]any, 0, len(versions))

	for _, version := range versions {
		if encoded, ok := encodeVersion(version); !ok || encoded != key {
			ordered = append(ordered, version)
		}
	}

	return append(ordered, pick)
}

// get returns the versions recorded for a resource, or nil when there are
// none — which resource.ResolveVersions treats as "nothing supplied, run the
// check". That is the right fallback: a resource nothing has ever polled has
// no history to read, and a manual `steps run` against one must still work.
func (h *resourceHistory) get(resourceName string) []map[string]any {
	if h == nil {
		return nil
	}

	versions := h.versions[resourceName]

	// A gated resource's list is authoritative even when empty: "nothing has
	// passed" must fail the get, not run a check the gate never sees.
	if len(versions) == 0 && !h.gated[resourceName] {
		return nil
	}

	return versions
}

// holds reports whether the resource's recorded history still carries a
// version, by the canonical encoding the record was made in. A resource with
// no history holds nothing: the refresh that precedes resolution polled it
// and found nothing, so there is nothing a build could be rebuilt from.
func (h *resourceHistory) holds(resourceName string, encoded store.VersionKey) bool {
	for _, version := range h.get(resourceName) {
		if key, ok := encodeVersion(version); ok && key == encoded {
			return true
		}
	}

	return false
}

// fansOutOverEveryVersion reports whether a get step uses version: every —
// the only mode that runs the rest of the plan once per version.
func fansOutOverEveryVersion(step config.Step) bool {
	mode, _ := rsrc.VersionMode(step)

	return mode == rsrc.ModeEvery
}

// has reports whether this job has already taken the version. A nil cursor
// (no version: every in the plan) has taken nothing, and neither has one
// whose suppression is off (`steps test`).
func (c *versionCursor) has(resourceName string, version map[string]any) bool {
	if c == nil || !c.suppress {
		return false
	}

	key, ok := encodeVersion(version)
	if !ok {
		// An unencodable version cannot be placed in the order, so it cannot
		// be suppressed either. Running it again is the recoverable failure;
		// skipping work that was never recorded is not.
		return false
	}

	// A version with no recorded order has never been seen, so it is above
	// the mark by definition — the same conclusion, reached without inventing
	// an order for it.
	order, seen := c.orders[resourceName][key]
	if !seen {
		return false
	}

	return order <= c.marks[resourceName]
}

// take records that this job has taken a version — called as its build
// STARTS, whatever that build then does, which is Concourse's rule (see the
// call site in runGetStep for the source it comes from).
//
// It records on a context detached from the build's, so a version whose build
// was already under way is not handed out again purely because the process was
// on its way out.
//
// Best-effort by design: failing to record must not turn a running build into
// a failed one. The cost of a lost row is that the version is taken once more
// later, which is the direction this errs on everywhere.
func (c *versionCursor) take(
	ctx context.Context, st store.Versions, jobName, resourceName string, version map[string]any,
) {
	if c == nil {
		return
	}

	key, ok := encodeVersion(version)
	if !ok {
		return
	}

	detached := context.WithoutCancel(ctx)

	// The version's order, filing it first if this job resolved it itself —
	// which is every `steps run` against a resource no poll has recorded.
	// Without that the cursor could not advance past it and the fan-out would
	// repeat on the next run.
	order, err := st.RecordVersionOrder(detached, resourceName, key, 0)
	if err != nil {
		slog.WarnContext(ctx, "job.cursor_unrecorded", "job", jobName, "resource", resourceName, "error", err)

		return
	}

	err = st.RecordConsumedMark(detached, jobName, resourceName, order)
	if err != nil {
		slog.WarnContext(ctx, "job.cursor_unrecorded", "job", jobName, "resource", resourceName, "error", err)

		return
	}

	if c.orders[resourceName] == nil {
		c.orders[resourceName] = map[store.VersionKey]int64{}
	}

	c.orders[resourceName][key] = order

	if order > c.marks[resourceName] {
		c.marks[resourceName] = order
	}
}

// encodeVersion renders a version the canonical way every table keys on. A
// thin adapter over store.EncodeVersion so the "same version, same string"
// rule has one implementation.
func encodeVersion(version map[string]any) (store.VersionKey, bool) {
	// ponytail: versions are decoded JSON so json.Marshal cannot fail here and this error path is effectively dead; keep the (key, ok) shape until callers are collapsed to store.EncodeVersion.
	encoded, err := store.EncodeVersion(version)
	if err != nil {
		return "", false
	}

	return encoded, true
}

// checkedVersions is a resource's recorded check history, decoded.
//
// The store hands back the stored JSON because its other reader only displays
// it; resolution is the caller that inspects fields, so it is the one that
// pays for the decode.
func checkedVersions(ctx context.Context, st store.Versions, name string) ([]map[string]any, error) {
	encoded, err := st.ResourceVersionsJSON(ctx, name)
	if err != nil {
		return nil, err //nolint:wrapcheck // the store names the resource
	}

	versions, err := store.DecodeVersions(encoded)
	if err != nil {
		return nil, fmt.Errorf("could not read versions for %q: %w", name, err)
	}

	return versions, nil
}
