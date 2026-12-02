package web

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/runview"
	"github.com/jtarchie/steps/internal/store"
)

// versionRow is one version on a resource page with one cell per job that
// gets the resource, in the order the jobs are configured.
type versionRow struct {
	Version store.VersionKey
	// Facts is what the version's resource said about it when a get fetched it or a put published it.
	Facts []runview.Fact
	Cells []versionCell
}

// versionCell is where one version stands in one job: the runs that took it,
// newest first, or — when there are none — the word for why not.
type versionCell struct {
	Job   string
	Runs  []store.RunRow
	State string
}

// Pin is the version as the fields a pinned trigger names, the form `steps runs trigger --pin` sends; empty for a version that will not decode.
func (r versionRow) Pin() map[string]string {
	version, err := store.DecodeVersion(r.Version)
	if err != nil {
		return nil
	}

	pin := make(map[string]string, len(version))
	for k, v := range version {
		pin[k] = fmt.Sprint(v)
	}

	return pin
}

// Latest is the run a cell leads with; the zero row when there is none.
func (c versionCell) Latest() store.RunRow {
	if len(c.Runs) == 0 {
		return store.RunRow{}
	}

	return c.Runs[0]
}

// Title lists every run of the version in the job, for the cell's tooltip.
func (c versionCell) Title() string { return c.TitleIn(englishLocale()) }

func (c versionCell) TitleIn(loc *locale) string {
	lines := make([]string, len(c.Runs))
	for i, run := range c.Runs {
		lines[i] = statusMark(run.Status) + " " + shortID(run.ID) + " " + loc.word("status", statusWord(run.Status))
	}

	return strings.Join(lines, "\n")
}

// consumer is a job that gets the resource, and how it picks a version.
type consumer struct {
	Job  string
	mode string
	pin  map[string]string
	// supersede is an every get's supersede: field, "" for none.
	supersede string
}

// consumersOf is every job that gets the resource. A job with any
// `version: every` get of it fans out over every version, so that wins over a
// second, plainer get of the same resource in the same job.
func consumersOf(cfg *config.Config, resource string) []consumer {
	var consumers []consumer

	for _, job := range cfg.Jobs {
		gets := job.ResourceGets(resource)
		if len(gets) == 0 {
			continue
		}

		one := consumer{Job: job.Name, mode: "latest"}

		for _, get := range gets {
			if get.VersionEvery() {
				one.mode, one.pin, one.supersede = "every", nil, get.Supersede

				break
			}

			if pin, ok := get.Version.(map[string]any); ok {
				one.mode, one.pin = "pinned", map[string]string{}
				for k, v := range pin {
					one.pin[k] = fmt.Sprint(v)
				}
			}
		}

		consumers = append(consumers, one)
	}

	return consumers
}

// runlessState says why a job has no run of a version. Every answer comes
// from what the store already records — the job's consumed mark, its newest
// built version, its queue row — so "no run" is never left blank, where it
// could mean any of four different things.
//
// queued: the job has a pending or claimed queue row and this version is
// still ahead of it. waiting: still ahead, but nothing will start it yet.
// reaped: the job took it, but run_history: has since removed the run.
// superseded: a latest-mode job only ever builds the newest version, and this
// is not it; or a newer version of the same supersede: group replaced it
// (replaced). not pinned: the job only ever builds its pin.
func runlessState(c consumer, order, mark, newest int64, pinned, queued, replaced bool) string {
	ahead := "waiting"
	if queued {
		ahead = "queued"
	}

	switch c.mode {
	case "every":
		if replaced {
			return "superseded"
		}

		if order > mark {
			return ahead
		}

		return "reaped"
	case "pinned":
		if !pinned {
			return "not pinned"
		}

		return ahead
	default:
		if order == newest {
			return ahead
		}

		return "superseded"
	}
}

// versionReader is what the version matrix reads.
type versionReader interface {
	store.Versions
	store.Queue
}

// versionRows builds the matrix: versions newest first, one cell per
// consumer.
func versionRows(ctx context.Context, st versionReader, resource string, versions []store.VersionKey, consumers []consumer) ([]versionRow, error) {
	rows, err := factRows(ctx, st, resource, versions, len(consumers))
	if err != nil || len(consumers) == 0 {
		return rows, err
	}

	runs, err := st.VersionRuns(ctx, resource, versions)
	if err != nil {
		return nil, err //nolint:wrapcheck // VersionRuns names the resource
	}

	orders, err := st.VersionOrders(ctx, resource)
	if err != nil {
		return nil, err //nolint:wrapcheck // VersionOrders names the resource
	}

	queue, err := st.ListTriggerQueue(ctx, 25)
	if err != nil {
		return nil, err //nolint:wrapcheck // the caller wraps with its own context
	}

	byJob := runsByJob(runs)

	var newest int64
	for _, order := range orders {
		newest = max(newest, order)
	}

	for col, c := range consumers {
		var mark int64

		if c.mode == "every" {
			mark, err = st.ConsumedMark(ctx, c.Job, resource)
			if err != nil {
				return nil, err //nolint:wrapcheck // ConsumedMark names the job
			}
		}

		state, _, _ := queuedState(queue, c.Job, time.Time{})
		fillColumn(rows, col, c, byJob[c.Job], orders, mark, newest, state != followWaiting)
	}

	return rows, nil
}

// factRows is a row per version, each with its kept metadata and a cell per consumer still to fill.
func factRows(ctx context.Context, st store.Versions, resource string, versions []store.VersionKey, consumers int) ([]versionRow, error) {
	metadata, err := st.VersionMetadata(ctx, resource, versions)
	if err != nil {
		return nil, err //nolint:wrapcheck // VersionMetadata names the resource
	}

	rows := make([]versionRow, len(versions))
	for i, version := range versions {
		rows[i] = versionRow{Version: version, Facts: keptFacts(metadata[version]), Cells: make([]versionCell, consumers)}
	}

	return rows, nil
}

// fillColumn draws one consumer's cell on every row.
func fillColumn(rows []versionRow, col int, c consumer, runs map[store.VersionKey][]store.RunRow, orders map[store.VersionKey]int64, mark, newest int64, queued bool) {
	groups := newestByGroup(orders, c.supersede)

	for i := range rows {
		cell := versionCell{Job: c.Job, Runs: runs[rows[i].Version]}
		if len(cell.Runs) == 0 {
			order := orders[rows[i].Version]
			group, grouped := versionGroup(rows[i].Version, c.supersede)
			cell.State = runlessState(c, order, mark, newest, matchesPin(rows[i].Version, c.pin), queued, grouped && groups[group] > order)
		}

		rows[i].Cells[col] = cell
	}
}

// newestByGroup is the newest order of each supersede: group among the resource's versions; empty for a job that declares none.
func newestByGroup(orders map[store.VersionKey]int64, field string) map[string]int64 {
	newest := map[string]int64{}

	for version, order := range orders {
		if group, ok := versionGroup(version, field); ok {
			newest[group] = max(newest[group], order)
		}
	}

	return newest
}

func versionGroup(version store.VersionKey, field string) (string, bool) {
	if field == "" {
		return "", false
	}

	decoded, err := store.DecodeVersion(version)
	if err != nil {
		return "", false
	}

	return config.SupersedeGroup(decoded, field)
}

// runsByJob indexes runs as [job][version], each list newest first because
// VersionRuns already is.
func runsByJob(runs []store.VersionRun) map[string]map[store.VersionKey][]store.RunRow {
	byJob := map[string]map[store.VersionKey][]store.RunRow{}

	for _, run := range runs {
		job := run.Run.JobName
		if byJob[job] == nil {
			byJob[job] = map[store.VersionKey][]store.RunRow{}
		}

		byJob[job][run.Version] = append(byJob[job][run.Version], run.Run)
	}

	return byJob
}

// matchesPin reports whether a stored version carries every field of a pin,
// compared as text the way a pin is written.
func matchesPin(versionJSON store.VersionKey, pin map[string]string) bool {
	if pin == nil {
		return false
	}

	var version map[string]any

	err := json.Unmarshal([]byte(versionJSON), &version)
	if err != nil {
		return false
	}

	for k, want := range pin {
		got, ok := version[k]
		if !ok || fmt.Sprint(got) != want {
			return false
		}
	}

	return true
}

// Class is the status class a run-less cell draws with: the shared .st
// vocabulary where a word already means the same thing, two of its own where
// none does.
func (c versionCell) Class() string {
	switch c.State {
	case "superseded", "not pinned":
		return "skipped"
	default:
		return c.State
	}
}
