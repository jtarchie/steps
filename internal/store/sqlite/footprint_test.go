package sqlite

// What a build costs on disk. The retention, interning and cascade work in
// this package was motivated by a real database (a Slack-bot pipeline polling
// overnight), and every claim about it is measured here rather than reasoned
// about: sqlite's dbstat virtual table reports the actual page bytes each
// table and index occupies, so "this change shrank the footprint" is an
// assertion instead of an argument.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/store"
	"github.com/jtarchie/steps/internal/store/storetest"
)

// The synthetic build below reproduces the SHAPE and the BYTE SIZES of the
// pipeline that motivated this work — six steps whose per-node content ranges
// from a 218-byte shell task to a 2.7KB agent step carrying its whole prompt
// and tool definitions, twelve run events, one agent-usage row and one
// transcript. The numbers matter: the whole point of interning content is that
// the big fields are byte-identical across builds while a version field of a
// few dozen bytes is not, and a generator with uniformly tiny content would
// make an interning win look like a rounding error.
const (
	// agentPromptBytes is the size of the one field that dominates a node's
	// content and never varies between builds.
	agentPromptBytes = 2_300
	// exprScriptBytes is the templated shell/expr body a get and a put each
	// carry — also identical build to build.
	exprScriptBytes = 400
	// transcriptBytes is one agent conversation's persisted transcript. Small
	// next to a real one on purpose: the test asserts the CAP, and a generator
	// that already exceeded it could not tell a working cap from a broken one.
	transcriptBytes = 8_000
)

// syntheticStep is one step of the modelled plan.
//
// versioned is the field that makes the measurement honest, and the whole reason
// interning pays: only a get's content holds the version it fetched. An agent's
// content is its prompt and tool definitions, a task's is its script, a put's is
// its expr body — none of which mention a version, so all three are
// byte-identical in every build. Verified against the database that motivated
// this: 12 nodes, 7 distinct contents, and the two that differed were both gets
// of the resource that had moved.
type syntheticStep struct {
	kind, name string
	invariant  int
	result     int
	versioned  bool
}

var syntheticPlan = []syntheticStep{
	{"get", "mentions", exprScriptBytes, 0, true},
	// Two checkouts that only move when someone pushes: stable across a burst of
	// builds, which is the common case and must not be modelled as if every
	// build refetched something new.
	{"get", "backerkit", exprScriptBytes, 0, false},
	{"get", "brain", exprScriptBytes, 0, false},
	{"agent", "responder", agentPromptBytes, 3_700, false},
	{"task", "address", 218, 0, false},
	{"put", "reply", exprScriptBytes, 50, false},
}

// syntheticStepRecords writes the per-step rows that hang off a node: the
// resume record and the pair of events a step publishes.
func syntheticStepRecords(
	ctx context.Context, t *testing.T, st *Store,
	runID string, index int, step syntheticStep, hash string,
) {
	t.Helper()

	err := st.RecordRunStep(ctx, runID, store.RunStep{BuildID: runID + "#0", Index: index, Name: step.name})
	if err != nil {
		t.Fatalf("RecordRunStep: %v", err)
	}

	for _, eventType := range []string{"step_started", "step_finished"} {
		err = st.AppendRunEvent(ctx, store.RunEventRow{
			RunID: runID, Type: eventType, StepIndex: index,
			StepName: step.name, StepKind: step.kind, Status: "succeeded",
			Hash: hash, DurationMS: 1_234, At: time.Now(),
		})
		if err != nil {
			t.Fatalf("AppendRunEvent: %v", err)
		}
	}
}

// syntheticBuild writes one build's worth of rows: a run, its steps, its
// six-node chain, its events, its usage and its transcript. Deliberately
// written through the public Store methods rather than raw SQL — the footprint
// being measured is the one production code actually produces, including every
// column those methods fill in.
// runIDFor is a synthetic run's id, unique across the pipelines that may share
// one state file. runs.id is a global primary key — two pipelines minting the
// same id would upsert onto one row rather than record two runs — which is why
// production ids are random (pipeline.NewRunID) and why this one carries the
// pipeline.
func runIDFor(st *Store, build int) string {
	if st.pipelineID == 1 {
		return fmt.Sprintf("RUN%05d", build)
	}

	return fmt.Sprintf("RUN%d-%05d", st.pipelineID, build)
}

// syntheticRevision records the configuration one build ran, and returns its
// hash for the run row.
//
// A configuration per build is the worst case a reloading daemon produces,
// and the only one worth measuring: a fixture that recorded none left
// pipeline_revisions contributing zero bytes to the one dbstat measurement in
// this repo, so the table could grow without bound while the footprint test
// went on reporting a flat file.
func syntheticRevision(ctx context.Context, t *testing.T, st *Store, build int) string {
	t.Helper()

	sha := fmt.Sprintf("sha-%s-%04d", st.pipeline, build)

	// With its includes, for the reason above: a daemon has no sibling filesystem, so every run_file: body is stored per revision — and a fixture passing nil left revision_includes contributing zero bytes to the same measurement.
	err := st.RecordRevision(ctx, sha, syntheticPipelineSource(build), map[string]string{
		"ci/build.sh":  syntheticIncludeBody(build),
		"ci/deploy.sh": syntheticIncludeBody(build),
	})
	if err != nil {
		t.Fatalf("RecordRevision: %v", err)
	}

	return sha
}

// syntheticIncludeBody is a task script of the size an ordinary pipeline carries.
func syntheticIncludeBody(build int) string {
	return fmt.Sprintf("#!/bin/sh\n# build %d\n%s\n", build, strings.Repeat("echo step; ", 150))
}

// syntheticPipelineSource is a pipeline of a few kilobytes — what a revision
// row actually holds. A short stand-in would make the table look free.
func syntheticPipelineSource(build int) string {
	return fmt.Sprintf("# revision %d\njobs:\n- name: answer-mention\n  plan:\n  - task: work\n    run: |\n      %s\n",
		build, strings.Repeat("echo working; ", 200))
}

func syntheticBuild(ctx context.Context, t *testing.T, st *Store, jobName string, build int) {
	t.Helper()

	runID := runIDFor(st, build)
	version := fmt.Sprintf(`{"channel":"C0BQ88M07NV","ts":"17869%05d.021829"}`, build)

	// Every build is backdated to its own minute, because a test that writes
	// them all inside one wall-clock second cannot tell a working retention pass
	// from a broken one: nodes are stamped to the second, and the floor a prune
	// compares against is the oldest retained run's start. The first version of
	// this generator did write them all at once, and it reported a footprint
	// growing 3.4x under a cap while claiming the cap was applied.
	defer func() { backdateBuild(ctx, t, st, runID, build) }()

	sha := syntheticRevision(ctx, t, st, build)

	err := st.StartRun(ctx, store.NewRun{ID: runID, JobName: jobName, Workspace: "/tmp/steps-ws-" + runID + "/b-" + runID + "-1-" + jobName, ConfigSHA: sha})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	// The chain is linear and each node's parent is the one before it, which is
	// what a plan of plain steps produces.
	parent := ""
	hashes := make([]string, 0, 6)

	for index, step := range syntheticPlan {
		hash := fmt.Sprintf("%064x", int(st.pipelineID)*1_000_000+build*100+index)

		// The invariant part: a prompt, an expr script, a tool list. Identical in
		// every build, which is what interning collapses.
		content := map[string]any{"body": strings.Repeat("p", step.invariant)}
		if step.versioned {
			content["version"] = version
		}

		var result map[string]any
		if step.result > 0 {
			result = map[string]any{"output": strings.Repeat("r", step.result)}
		}

		err = st.RecordNode(ctx, store.NodeRecord{
			Hash: hash, ParentHash: parent, Kind: step.kind,
			StepIndex: index, Resource: step.name, Content: content,
		}, jobName, "succeeded", result, nil)
		if err != nil {
			t.Fatalf("RecordNode: %v", err)
		}

		hashes = append(hashes, hash)
		parent = hash

		syntheticStepRecords(ctx, t, st, runID, index, step, hash)
	}

	err = st.RecordAgentUsage(ctx, store.AgentUsage{
		RunID: runID, StepIndex: 3, StepName: "responder", JobName: jobName,
		NodeHash: hashes[3], ModelReq: "haiku",
		Prompt: 1_014_963, Completion: 4_140, Total: 1_019_103,
		FinishReason: "stop", DurationMS: 54_456,
	})
	if err != nil {
		t.Fatalf("RecordAgentUsage: %v", err)
	}

	// One placed step per build, so the measured footprint is a build that
	// used a worker — the case that costs the most to record.
	instance := "i-0123456789abcdef0"
	uid, gid := 0, 0

	err = st.RecordPlacement(ctx, store.Placement{
		RunID: runID, StepIndex: 1, StepName: "unit", JobName: jobName,
		NodeHash: hashes[1], Slot: hashes[1], Tag: "linux-arm64",
		Address: "aws://" + instance, InstanceID: &instance,
		GOOS: "linux", GOARCH: "arm64",
		Workdir: "/var/tmp/steps/001-90319-83c7c0781e2ab799/work",
		UID:     &uid, GID: &gid,
		Image: "public.ecr.aws/docker/library/golang:1.25", BytesSent: 67_108_864,
	})
	if err != nil {
		t.Fatalf("RecordPlacement: %v", err)
	}

	syntheticQuestion(ctx, t, st, runID, jobName)

	err = st.SaveNodeTranscript(ctx, hashes[3], storetest.TranscriptJSON(transcriptBytes))
	if err != nil {
		t.Fatalf("SaveNodeTranscript: %v", err)
	}

	err = st.FinishRun(ctx, runID, "succeeded")
	if err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
}

// syntheticQuestion records one answered question per build, so the measured
// footprint prices a build whose agent asked its end user something — and so
// the orphan sweep has a table with rows in it to ask about.
func syntheticQuestion(ctx context.Context, t *testing.T, st *Store, runID, jobName string) {
	t.Helper()

	question, _, err := st.AskQuestion(ctx, store.Question{
		RunID: runID, JobName: jobName, AgentName: "responder",
		Question: "Is this release a major or a minor bump?",
		Options:  []string{"major", "minor", "patch"},
		Default:  "patch",
	})
	if err != nil {
		t.Fatalf("AskQuestion: %v", err)
	}

	err = st.AnswerQuestion(ctx, question.ID, "minor", "jtarchie")
	if err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}
}

// buildEpoch is the wall-clock instant build 1 is backdated to; each later
// build is one minute after it. Fixed rather than relative to now, so a failure
// names the same timestamps every run.
var buildEpoch = time.Date(2026, time.August, 16, 0, 0, 0, 0, time.UTC)

// backdateBuild rewrites one build's timestamps so a database of N builds looks
// like it accumulated over N minutes.
//
// Written as direct UPDATEs rather than by making the st's clock injectable:
// a package-level clock variable is shared state, and these tests run in
// parallel. The columns are stamped in the same two formats production uses —
// whole seconds for nodes, nanoseconds for runs — because the mismatch between
// them is precisely what pruneNodes has to survive.
func backdateBuild(ctx context.Context, t *testing.T, st *Store, runID string, build int) {
	t.Helper()

	at := buildEpoch.Add(time.Duration(build) * time.Minute)

	for _, update := range []struct {
		query string
		args  []any
	}{
		{`UPDATE runs SET started_at = ?, finished_at = ? WHERE id = ?`,
			[]any{at.Format(time.RFC3339Nano), at.Add(time.Second).Format(time.RFC3339Nano), runID}},
		{`UPDATE run_events SET created_at = ? WHERE run_id = ?`,
			[]any{at.Format(time.RFC3339Nano), runID}},
		{`UPDATE nodes SET created_at = ?
		    WHERE pipeline_id = ? AND hash IN (SELECT hash FROM run_events WHERE run_id = ?)`,
			[]any{at.Format(time.RFC3339), st.pipelineID, runID}},
	} {
		_, err := st.db.ExecContext(ctx, update.query, update.args...)
		if err != nil {
			t.Fatalf("backdate %s: %v", runID, err)
		}
	}
}

// transcriptJSON builds a transcript of roughly the requested size, in the
// shape internal/agent persists (a JSON array of typed events).

// tableBytes is what dbstat reports each table and index occupies, in bytes.
//
// Read through a fresh connection with a checkpoint first: dbstat sees the
// database FILE, so uncheckpointed WAL pages would be invisible and every
// measurement would read low by however much was still in the log.
func tableBytes(ctx context.Context, t *testing.T, st *Store) map[string]int64 {
	t.Helper()

	_, err := st.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	if err != nil {
		t.Fatalf("wal_checkpoint: %v", err)
	}

	rows, err := st.db.QueryContext(ctx,
		`SELECT name, SUM(pgsize) FROM dbstat GROUP BY name`)
	if err != nil {
		t.Fatalf("dbstat: %v", err)
	}

	defer func() { _ = rows.Close() }()

	sizes := map[string]int64{}

	for rows.Next() {
		var (
			name  string
			bytes int64
		)

		err = rows.Scan(&name, &bytes)
		if err != nil {
			t.Fatalf("dbstat: %v", err)
		}

		sizes[name] = bytes
	}

	err = rows.Err()
	if err != nil {
		t.Fatalf("dbstat: %v", err)
	}

	return sizes
}

// logFootprint prints the per-table byte table, largest first, so a run of
// this test is also the report behind any claim about what shrank.
func logFootprint(t *testing.T, label string, sizes map[string]int64) {
	t.Helper()

	names := make([]string, 0, len(sizes))
	for name := range sizes {
		names = append(names, name)
	}

	sort.Slice(names, func(i, j int) bool { return sizes[names[i]] > sizes[names[j]] })

	var total int64

	report := &strings.Builder{}

	for _, name := range names {
		total += sizes[name]

		if sizes[name] >= 4_096 {
			fmt.Fprintf(report, "\n  %-32s %9d", name, sizes[name])
		}
	}

	t.Logf("%s: %d bytes total (tables/indexes over one page)%s", label, total, report)
}

func totalBytes(sizes map[string]int64) int64 {
	var total int64
	for _, size := range sizes {
		total += size
	}

	return total
}

// hashOf is a node hash from a number, so a fixture can mint distinct ones.
func countRows(ctx context.Context, t *testing.T, st *Store, table string) int {
	t.Helper()

	var count int

	// The table name is a literal from this test, never caller input.
	err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table).Scan(&count)
	if err != nil {
		t.Fatalf("count %s: %v", table, err)
	}

	return count
}

// TestFootprintPerBuildIsBounded is the headline measurement: with retention
// on, a database that has run hundreds of builds is no bigger than one that
// has run the cap.
//
// It is the assertion the whole retention change exists to make true. Before
// it, resource_versions was the only table in the schema with a prune path and
// every run-scoped table grew forever — a pipeline answering a hundred Slack
// mentions a day accumulated about 1.3MB a day, monotonically, and nothing
// ever gave a byte back.
func TestFootprintPerBuildIsBounded(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st := mustOpenStore(t, filepath.Join(t.TempDir(), "state.db"))

	defer func() { _ = st.Close() }()

	// Both measurement points are past the point where the CACHE has filled, which
	// is what makes comparing them meaningful. Retention bounds two things with two
	// different caps — the retained runs, and a larger allowance of cached nodes
	// beyond them (see retention.go) — so the footprint is flat only once the
	// second one has saturated. Measuring at 10 and 60 builds compared a database
	// whose cache was a third full against one whose cache was full, and read the
	// difference as a retention failure.
	const (
		keep      = 10
		saturated = 40
		builds    = 100
		jobName   = "answer-mention"
	)

	buildAndPrune := func(from, to int) {
		for build := from; build <= to; build++ {
			syntheticBuild(ctx, t, st, jobName, build)

			err := st.Prune(ctx, store.Retention{JobName: jobName, Runs: keep}, "")
			if err != nil {
				t.Fatalf("Prune: %v", err)
			}
		}
	}

	buildAndPrune(1, saturated)

	atCap := tableBytes(ctx, t, st)
	logFootprint(t, fmt.Sprintf("after %d builds (cap %d)", saturated, keep), atCap)

	buildAndPrune(saturated+1, builds)

	atSteadyState := tableBytes(ctx, t, st)
	logFootprint(t, fmt.Sprintf("after %d builds (cap %d)", builds, keep), atSteadyState)

	// Six times the builds, and the file must not have grown like it. A little
	// slack for sqlite's own page-allocation lumpiness, not for a per-build
	// leak: growing with builds at all would blow well past this.
	if grown := float64(totalBytes(atSteadyState)) / float64(totalBytes(atCap)); grown > 1.15 {
		t.Errorf("footprint grew %.2fx from %d builds to %d under a cap of %d; retention is not bounding it",
			grown, saturated, builds, keep)
	}

	// And the caches are at their caps rather than still growing, which is the
	// mechanism behind the flatness above.
	for _, bounded := range []struct {
		table string
		limit int
	}{
		{"nodes", keep * store.NodesPerRetainedRun},
		{"job_runs", keep * store.ChainsPerRetainedRun},
	} {
		if got := countRows(ctx, t, st, bounded.table); got > bounded.limit {
			t.Errorf("%s = %d rows after %d builds, want at most %d", bounded.table, got, builds, bounded.limit)
		}
	}

	// And the reason it did not grow is that the old rows are gone, not that
	// they compressed well.
	if got := countRows(ctx, t, st, "runs"); got != keep {
		t.Errorf("runs = %d rows, want %d — the cap is not being applied", got, keep)
	}

	for _, table := range []string{"run_events", "run_steps", "agent_usage", "run_placements", "node_transcripts", "nodes"} {
		if countRows(ctx, t, st, table) == 0 {
			t.Errorf("%s is empty; the prune took the retained builds with it", table)
		}
	}
}

// TestFootprintNoOrphansSurviveAPrune is the cascade, stated as the property
// it exists to guarantee: after retention runs, nothing references a row that
// is no longer there.
//
// Every one of these was a missing REFERENCES clause. The repo's rule is that
// a column pointing at another table's key declares one with an explicit ON
// DELETE, because without it a delete leaves a silently-orphaned row rather
// than taking its dependents with it — and with nine tables and no cascade,
// retention could not have been written as a DELETE at all.
func TestFootprintNoOrphansSurviveAPrune(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st := mustOpenStore(t, filepath.Join(t.TempDir(), "state.db"))

	defer func() { _ = st.Close() }()

	for build := 1; build <= 12; build++ {
		syntheticBuild(ctx, t, st, "answer-mention", build)
	}

	err := st.Prune(ctx, store.Retention{JobName: "answer-mention", Runs: 3}, "")
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}

	for _, orphan := range []struct{ what, query string }{
		{"run_events rows whose run is gone",
			`SELECT COUNT(*) FROM run_events e WHERE NOT EXISTS (SELECT 1 FROM runs r WHERE r.id = e.run_id)`},
		{"run_steps rows whose run is gone",
			`SELECT COUNT(*) FROM run_steps s WHERE NOT EXISTS (SELECT 1 FROM runs r WHERE r.id = s.run_id)`},
		{"agent_usage rows whose run is gone",
			`SELECT COUNT(*) FROM agent_usage a WHERE NOT EXISTS (SELECT 1 FROM runs r WHERE r.id = a.run_id)`},
		{"agent_usage rows whose node is gone",
			`SELECT COUNT(*) FROM agent_usage a WHERE a.node_hash IS NOT NULL AND NOT EXISTS (SELECT 1 FROM nodes n WHERE n.hash = a.node_hash)`},
		{"questions rows whose run is gone",
			`SELECT COUNT(*) FROM questions q WHERE NOT EXISTS (SELECT 1 FROM runs r WHERE r.id = q.run_id)`},
		{"run_placements rows whose run is gone",
			`SELECT COUNT(*) FROM run_placements p WHERE NOT EXISTS (SELECT 1 FROM runs r WHERE r.id = p.run_id)`},
		{"run_placements rows whose node is gone",
			`SELECT COUNT(*) FROM run_placements p WHERE NOT EXISTS (SELECT 1 FROM nodes n WHERE n.hash = p.node_hash)`},
		{"node_transcripts rows whose node is gone",
			`SELECT COUNT(*) FROM node_transcripts t WHERE NOT EXISTS (SELECT 1 FROM nodes n WHERE n.hash = t.hash)`},
		// Only universal because syntheticPlan is a LINEAR chain, where every
		// parent is a step that recorded itself. A plan containing a do: block has
		// children naming a hash no row ever held — the block records nothing of
		// its own — so this is an assertion about retention, not an invariant of
		// the table. TestRetentionKeepsTheDatabaseInternallyConsistent covers the
		// container case through sqlite's own foreign_key_check.
		{"nodes whose parent is gone but still named",
			`SELECT COUNT(*) FROM nodes c WHERE c.parent_hash IS NOT NULL
			   AND NOT EXISTS (SELECT 1 FROM nodes p WHERE p.hash = c.parent_hash)`},
		{"node_content rows no node points at",
			`SELECT COUNT(*) FROM node_content c WHERE NOT EXISTS (SELECT 1 FROM nodes n WHERE n.content_hash = c.content_hash)`},
	} {
		var count int

		err = st.db.QueryRowContext(ctx, orphan.query).Scan(&count)
		if err != nil {
			t.Fatalf("%s: %v", orphan.what, err)
		}

		if count != 0 {
			t.Errorf("%s: %d", orphan.what, count)
		}
	}
}

// TestFootprintInternedContentDoesNotRepeat measures the interning directly:
// a step's content is mostly its prompt and its expr scripts, byte-identical
// in every build, and storing one copy per build was the single largest column
// in the database.
//
// Asserted as a ratio against the one-build case rather than an absolute size,
// so it keeps meaning if the synthetic build's shape changes.
func TestFootprintInternedContentDoesNotRepeat(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st := mustOpenStore(t, filepath.Join(t.TempDir(), "state.db"))

	defer func() { _ = st.Close() }()

	const builds = 40

	for build := 1; build <= builds; build++ {
		syntheticBuild(ctx, t, st, "answer-mention", build)
	}

	var (
		distinct int
		rows     int
	)

	err := st.db.QueryRowContext(ctx,
		`SELECT (SELECT COUNT(*) FROM node_content), (SELECT COUNT(*) FROM nodes)`).Scan(&distinct, &rows)
	if err != nil {
		t.Fatalf("count content: %v", err)
	}

	// One get moves per build; the other five steps' content never changes. So
	// a database of N builds should hold about N distinct contents, not 6N — a
	// third is a generous ceiling that still fails loudly if nothing is shared.
	if distinct*3 >= rows {
		t.Errorf("node_content has %d rows for %d nodes; identical content is not being shared", distinct, rows)
	}

	sizes := tableBytes(ctx, t, st)
	logFootprint(t, fmt.Sprintf("%d builds, interned content", builds), sizes)
}

// TestFootprintTranscriptIsCapped: a transcript is the largest single value the
// schema stores, and until now the only bound on one was per tool RESULT. A
// conversation has unboundedly many turns, so a long agent step could write
// megabytes into one row.
func TestFootprintTranscriptIsCapped(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st := mustOpenStore(t, filepath.Join(t.TempDir(), "state.db"))

	defer func() { _ = st.Close() }()

	err := st.RecordNode(ctx, store.NodeRecord{
		Hash: strings.Repeat("a", 64), Kind: "agent", Resource: "responder",
		Content: map[string]any{"body": "x"},
	}, "job", "succeeded", nil, nil)
	if err != nil {
		t.Fatalf("RecordNode: %v", err)
	}

	err = st.SaveNodeTranscript(ctx, strings.Repeat("a", 64),
		storetest.TranscriptJSON(store.MaxTranscriptBytes*3))
	if err != nil {
		t.Fatalf("SaveNodeTranscript: %v", err)
	}

	var stored int

	err = st.db.QueryRowContext(ctx,
		`SELECT LENGTH(transcript) FROM node_transcripts`).Scan(&stored)
	if err != nil {
		t.Fatalf("read transcript length: %v", err)
	}

	if stored > store.MaxTranscriptBytes {
		t.Errorf("stored transcript is %d bytes, want at most %d", stored, store.MaxTranscriptBytes)
	}

	// Truncated, not dropped: the head of a long conversation is where the task
	// and the first decisions are, so a reader still gets the part that
	// explains what the step was doing.
	transcript, ok, err := st.NodeTranscript(ctx, strings.Repeat("a", 64))
	if err != nil || !ok {
		t.Fatalf("NodeTranscript: ok=%v err=%v", ok, err)
	}

	if transcript == "" {
		t.Error("a transcript over the cap was stored as nothing at all")
	}

	assertRendersAsTranscript(t, transcript)
}

// assertRendersAsTranscript is the assertion the cap test was missing: a stored
// transcript has to still PARSE.
//
// The first truncation sliced the JSON array at a byte offset and appended a
// plain-text notice, so json.Unmarshal in the renderer failed and every over-cap
// transcript displayed as nothing at all — while a non-empty check passed.
// "Stored something" and "stored something readable" are different claims, and
// only the second one is worth anything.
func assertRendersAsTranscript(t *testing.T, transcript string) {
	t.Helper()

	var events []map[string]any

	err := json.Unmarshal([]byte(transcript), &events)
	if err != nil {
		t.Fatalf("a truncated transcript does not parse as JSON, so nothing can render it: %v", err)
	}

	if len(events) == 0 {
		t.Fatal("a truncated transcript parsed to no events")
	}

	// The last entry says the conversation continued, so a reader who reaches the
	// end is not left thinking the step simply stopped there.
	if last, _ := events[len(events)-1]["text"].(string); !strings.Contains(last, "truncated") {
		t.Errorf("the final event is %q, want a truncation notice", last)
	}
}

// TestFootprintForeignKeysAreDeclared holds the repo's own rule against the
// schema: every column that references another table's key declares it, so a
// delete cascades instead of leaving an orphan. Named columns rather than a
// count, so adding a table does not silently satisfy it.
func TestFootprintForeignKeysAreDeclared(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st := mustOpenStore(t, filepath.Join(t.TempDir(), "state.db"))

	defer func() { _ = st.Close() }()

	for _, want := range []struct{ table, column, target, onDelete string }{
		{"run_events", "run_id", "runs", "CASCADE"},
		{"run_steps", "run_id", "runs", "CASCADE"},
		{"run_step_outputs", "run_id", "runs", "CASCADE"},
		{"agent_usage", "run_id", "runs", "CASCADE"},
		{"questions", "run_id", "runs", "CASCADE"},
		{"agent_usage", "node_hash", "nodes", "CASCADE"},
		{"run_placements", "run_id", "runs", "CASCADE"},
		{"run_placements", "node_hash", "nodes", "CASCADE"},
		{"node_transcripts", "hash", "nodes", "CASCADE"},
		{"nodes", "content_hash", "node_content", "RESTRICT"},
		{"runs", "parent_run_id", "runs", "SET NULL"},
		// RESTRICT, and it is what makes Prune's reap order a rule the
		// database keeps rather than a convention retention remembers. SET
		// NULL would turn a reaped configuration into "this run ran none",
		// which is the one thing the column exists to deny.
		{"runs", "revision_id", "pipeline_revisions", "RESTRICT"},
		{"job_versions", "resource_name", "resource_versions", "CASCADE"},
		{"webhook_deliveries", "version_json", "resource_versions", "CASCADE"},
		// SET NULL: a memory outlives run_history:, so reaping the run that
		// remembered a fact must clear the pointer and keep the fact.
		{"memories", "run_id", "runs", "SET NULL"},
		// Every pipeline-scoped table cascades off the pipelines row, which is
		// what makes forgetting a pipeline one DELETE rather than fourteen.
		// The run-scoped tables are absent on purpose: they reach the pipeline
		// through runs and cascade with it.
		{"nodes", "pipeline_id", "pipelines", "CASCADE"},
		{"job_runs", "pipeline_id", "pipelines", "CASCADE"},
		{"runs", "pipeline_id", "pipelines", "CASCADE"},
		{"resource_checks", "pipeline_id", "pipelines", "CASCADE"},
		{"resource_versions", "pipeline_id", "pipelines", "CASCADE"},
		{"job_version_cursor", "pipeline_id", "pipelines", "CASCADE"},
		{"trigger_queue", "pipeline_id", "pipelines", "CASCADE"},
		{"approvals", "pipeline_id", "pipelines", "CASCADE"},
		{"job_concurrency", "pipeline_id", "pipelines", "CASCADE"},
		{"job_serial_groups", "pipeline_id", "pipelines", "CASCADE"},
		{"job_breaker", "pipeline_id", "pipelines", "CASCADE"},
		{"job_pauses", "pipeline_id", "pipelines", "CASCADE"},
		{"pipeline_revisions", "pipeline_id", "pipelines", "CASCADE"},
		// RESTRICT, because pruneRevisions' hand-written exemption would otherwise be the only thing between a sweep and a daemon that restarts into nothing.
		{"pipelines", "current_revision_id", "pipeline_revisions", "RESTRICT"},
		{"revision_includes", "revision_id", "pipeline_revisions", "CASCADE"},
		{"memories", "pipeline_id", "pipelines", "CASCADE"},
		{"resource_configs", "pipeline_id", "pipelines", "CASCADE"},
		{"run_inputs", "run_id", "runs", "CASCADE"},
		{"run_trees", "run_id", "runs", "CASCADE"},
		// Every table keyed by a job's or a resource's name cascades off that name's row, which is what makes forgetting one a single DELETE (RetireAbsent).
		{"nodes", "job_name", "jobs", "CASCADE"},
		{"job_runs", "job_name", "jobs", "CASCADE"},
		{"trigger_queue", "job_name", "jobs", "CASCADE"},
		{"job_versions", "job_name", "jobs", "CASCADE"},
		{"job_version_cursor", "job_name", "jobs", "CASCADE"},
		{"runs", "job_name", "jobs", "CASCADE"},
		{"job_concurrency", "job_name", "jobs", "CASCADE"},
		{"job_serial_groups", "job_name", "jobs", "CASCADE"},
		{"job_breaker", "job_name", "jobs", "CASCADE"},
		{"job_pauses", "job_name", "jobs", "CASCADE"},
		{"resource_configs", "resource_name", "resources", "CASCADE"},
		{"resource_checks", "resource_name", "resources", "CASCADE"},
		{"resource_check_errors", "resource_name", "resources", "CASCADE"},
		{"resource_versions", "resource_name", "resources", "CASCADE"},
		{"job_version_cursor", "resource_name", "resources", "CASCADE"},
		{"jobs", "pipeline_id", "pipelines", "CASCADE"},
		{"resources", "pipeline_id", "pipelines", "CASCADE"},
	} {
		if !hasForeignKey(ctx, t, st, want.table, want.column, want.target, want.onDelete) {
			t.Errorf("%s.%s does not declare REFERENCES %s ... ON DELETE %s",
				want.table, want.column, want.target, want.onDelete)
		}
	}

	// And the one deliberate omission, asserted so it stays deliberate. A
	// container node (in_parallel, race, across, ensemble, do, try) is recorded
	// after the branches that already hashed under it, so a child legitimately
	// precedes its parent — adding this constraint makes every block step fail
	// to record, which is how it was found. pruneNodes nulls dangling links
	// instead.
	if declaresForeignKey(ctx, t, st, "nodes", "parent_hash") {
		t.Error("nodes.parent_hash declares a foreign key; a container node is recorded " +
			"after its branches, so the child exists before the parent and every " +
			"in_parallel/race/ensemble/try step will fail to record")
	}

	// The other deliberate omission. A chain ending in a do:/in_parallel: block
	// has a leaf hash no node row describes — the block records nothing of its
	// own — and cascading this away when a node is reaped would make retention
	// re-run work that succeeded. Aged out by pruneJobRuns instead.
	if declaresForeignKey(ctx, t, st, "job_runs", "root_hash") {
		t.Error("job_runs.root_hash declares a foreign key; a chain whose leaf is a " +
			"container block has no node to point at, and cascading the skip index " +
			"off node retention silently re-runs succeeded work")
	}

	// And the third, for the same shape of reason as nodes.parent_hash: a
	// container publishes its step_finished AFTER the steps that ran inside
	// it, so the child's row precedes the parent's. Self-referential within
	// one table besides, where a cascade would take a whole subtree out on a
	// pass that meant to trim one row. Both rows die with their run either
	// way, via run_id.
	if declaresForeignKey(ctx, t, st, "run_events", "parent_step_id") {
		t.Error("run_events.parent_step_id declares a foreign key; a container's own " +
			"event is written after its children's, so the parent row does not exist " +
			"yet when the child is recorded")
	}

	// The fourth: run_events.step_id is no key (every event of a step carries it), and both rows die with their run.
	if declaresForeignKey(ctx, t, st, "agent_usage", "step_id") {
		t.Error("agent_usage.step_id declares a foreign key; run_events.step_id is not unique, so there is no key to point at")
	}

	// Not one of the five (it holds a name, not a key the rule reaches), and deliberate all the same: an approval is the audit trail of a decision, and must outlive the job that asked for it.
	if declaresForeignKey(ctx, t, st, "approvals", "job_name") {
		t.Error("approvals.job_name declares a foreign key; retiring a job would take the record that somebody allowed its deploy")
	}

	// The fifth, for job_runs.root_hash's reasons: a block's hash has no node, and a resume record must outlive the node it names.
	if declaresForeignKey(ctx, t, st, "run_steps", "hash") {
		t.Error("run_steps.hash declares a foreign key; a do:/in_parallel: block leaves a hash no node describes, " +
			"and cascading off node retention would re-run a step the resume knew had succeeded")
	}
}

func hasForeignKey(ctx context.Context, t *testing.T, st *Store, table, column, target, onDelete string) bool {
	t.Helper()

	// table is a literal from the table above, never caller input.
	rows, err := st.db.QueryContext(ctx, `PRAGMA foreign_key_list(`+table+`)`)
	if err != nil {
		t.Fatalf("foreign_key_list(%s): %v", table, err)
	}

	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			id, seq                    int
			gotTarget, from            string
			gotUpdate, gotDelete, kind string
			toCol                      sql.NullString
		)

		err = rows.Scan(&id, &seq, &gotTarget, &from, &toCol, &gotUpdate, &gotDelete, &kind)
		if err != nil {
			t.Fatalf("foreign_key_list(%s): %v", table, err)
		}

		if from == column && gotTarget == target && gotDelete == onDelete {
			return true
		}
	}

	err = rows.Err()
	if err != nil {
		t.Fatalf("foreign_key_list(%s): %v", table, err)
	}

	return false
}

// declaresForeignKey reports whether a column declares ANY foreign key, whatever
// its target or its ON DELETE action.
//
// Distinct from hasForeignKey on purpose. The negative assertions above are
// "this column must reference nothing", and expressing that as
// !hasForeignKey(..., "SET NULL") only rules out one spelling: adding
// `REFERENCES nodes(hash) ON DELETE CASCADE` to nodes.parent_hash left the test
// green while every in_parallel/race/ensemble/try step failed to record, which is
// the whole regression the assertion exists to catch.
func declaresForeignKey(ctx context.Context, t *testing.T, st *Store, table, column string) bool {
	t.Helper()

	// table is a literal from the caller in this file, never external input.
	rows, err := st.db.QueryContext(ctx, `PRAGMA foreign_key_list(`+table+`)`)
	if err != nil {
		t.Fatalf("foreign_key_list(%s): %v", table, err)
	}

	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			id, seq                     int
			target, from                string
			onUpdate, onDelete, matchOn string
			toCol                       sql.NullString
		)

		err = rows.Scan(&id, &seq, &target, &from, &toCol, &onUpdate, &onDelete, &matchOn)
		if err != nil {
			t.Fatalf("foreign_key_list(%s): %v", table, err)
		}

		if from == column {
			return true
		}
	}

	err = rows.Err()
	if err != nil {
		t.Fatalf("foreign_key_list(%s): %v", table, err)
	}

	return false
}

// The five columns the root CLAUDE.md names: each holds another row's key and must not declare it (the negative assertions above say why).
var deliberateNonReferences = map[string]bool{
	"nodes.parent_hash":         true,
	"job_runs.root_hash":        true,
	"run_events.parent_step_id": true,
	"agent_usage.step_id":       true,
	"run_steps.hash":            true,
}

// Named like a reference, holding no other table's key, so the foreign-key rule has nothing to say about them.
var keylessColumns = map[string]string{
	"node_content.content_hash":    "the table's own primary key",
	"sessions.token_hash":          "the table's own primary key",
	"oauth_tokens.token_hash":      "the table's own primary key",
	"resource_configs.config_hash": "a digest of a resource's type and source, compared, never joined",
	"job_versions.build_id":        "the build label inside a run (\"<run>#0\"), no table's key",
	"run_steps.build_id":           "the build label inside a run (\"<run>#0\"), no table's key",
	"run_events.step_id":           "a step's number within its run, which every event of the step repeats",
	"run_step_outputs.step_id":     "run_events.step_id, which is no key; the run is the reference",
	"run_placements.instance_id":   "a cloud provider's instance id",
	"users.account_id":             "the sign-in provider's account id",
}

// The rule's reach is derived from the schema, not a hand list: a hand list is how resource_configs.pipeline_id and run_inputs.run_id went unchecked.
func TestEveryKeyColumnDeclaresItsReference(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	st := mustOpenStore(t, path)

	defer func() { _ = st.Close() }()

	tables := queryStrings(t, path, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if len(tables) < 20 {
		t.Fatalf("the walk found %d tables; it has stopped reading the schema, and an empty walk passes everything", len(tables))
	}

	seen := map[string]bool{}

	for _, table := range tables {
		referencing := map[string]bool{}

		for _, fk := range foreignKeys(ctx, t, st, table) {
			referencing[fk.from] = true

			if fk.onDelete == "NO ACTION" {
				t.Errorf("%s.%s references %s with no ON DELETE action; the rule wants one chosen", table, fk.from, fk.target)
			}
		}

		for _, column := range queryStrings(t, path, `SELECT name FROM pragma_table_info('`+table+`')`) {
			name := table + "." + column
			seen[name] = true

			if problem := keyColumnProblem(name, column, referencing[column]); problem != "" {
				t.Error(problem)
			}
		}
	}

	for _, name := range staleListings(seen) {
		t.Errorf("%s is listed, but the schema no longer has it; drop it from the list", name)
	}
}

// keyColumnProblem is what is wrong with one column under the rule, or "".
func keyColumnProblem(name, column string, references bool) string {
	_, keyless := keylessColumns[name]

	switch {
	case (deliberateNonReferences[name] || keyless) && references:
		return name + " declares a foreign key but is listed as holding none"
	case deliberateNonReferences[name], keyless, references:
		return ""
	case strings.HasSuffix(column, "_id"), strings.HasSuffix(column, "_hash"):
		return name + " declares no REFERENCES; add one with an ON DELETE action, or name it in keylessColumns with why it holds no key"
	}

	return ""
}

// staleListings are the listed columns the schema no longer has, so neither list outlives what it describes.
func staleListings(seen map[string]bool) []string {
	var stale []string

	for name := range deliberateNonReferences {
		if !seen[name] {
			stale = append(stale, name)
		}
	}

	for name := range keylessColumns {
		if !seen[name] {
			stale = append(stale, name)
		}
	}

	return stale
}

type foreignKey struct{ from, target, onDelete string }

func foreignKeys(ctx context.Context, t *testing.T, st *Store, table string) []foreignKey {
	t.Helper()

	rows, err := st.db.QueryContext(ctx, `SELECT "from", "table", on_delete FROM pragma_foreign_key_list(?)`, table)
	if err != nil {
		t.Fatalf("foreign_key_list(%s): %v", table, err)
	}

	defer func() { _ = rows.Close() }()

	var fks []foreignKey

	for rows.Next() {
		var fk foreignKey

		err = rows.Scan(&fk.from, &fk.target, &fk.onDelete)
		if err != nil {
			t.Fatalf("foreign_key_list(%s): %v", table, err)
		}

		fks = append(fks, fk)
	}

	err = rows.Err()
	if err != nil {
		t.Fatalf("foreign_key_list(%s): %v", table, err)
	}

	return fks
}

// TestRunOrderIsTimeOrder pins the stored timestamp format against the trap that
// made retention able to delete the NEWER of two runs.
//
// time.RFC3339Nano trims trailing zeros, so as text '…:00.5Z' sorts after
// '…:00.51Z' and a whole second sorts after every fraction within it. Everything
// here orders these columns as TEXT, and retention DELETES by that order.
func TestRunOrderIsTimeOrder(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, time.August, 17, 12, 0, 0, 0, time.UTC)

	// Deliberately the values that break under a trimming layout: a whole second,
	// a single-digit fraction, and a longer fraction just after it.
	ordered := []time.Time{
		base,
		base.Add(50 * time.Millisecond),
		base.Add(500 * time.Millisecond),
		base.Add(500*time.Millisecond + time.Microsecond),
		base.Add(510 * time.Millisecond),
	}

	for i := 1; i < len(ordered); i++ {
		earlier := ordered[i-1].Format(sortableNano)
		later := ordered[i].Format(sortableNano)

		if earlier >= later {
			t.Errorf("%s does not sort before %s, so ORDER BY started_at is not time order",
				earlier, later)
		}
	}

	// And it is still a timestamp the readers can parse back.
	if got := parseTimestamp(ordered[2].Format(sortableNano)); !got.Equal(ordered[2]) {
		t.Errorf("parseTimestamp round trip = %v, want %v", got, ordered[2])
	}
}

// TestFootprintSharedDatabaseCostsWhatItHolds is the measurement for --db:
// several pipelines in one file must cost about what they cost apart, and each
// one's retention must bound its own rows and only its own.
//
// The failure it is aimed at is an unscoped index or an unscoped prune. A
// pipeline column added to a key without the query that reads it being narrowed
// turns every scan into a full-table one and every cap into a shared cap — and
// neither shows up as a wrong answer until a second pipeline exists to be wrong
// about. Growth well past the pipeline count is what that looks like on disk.
func TestFootprintSharedDatabaseCostsWhatItHolds(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "shared.db")

	const (
		keep      = 10
		builds    = 40
		pipelines = 3
		jobName   = "answer-mention"
	)

	// The same job name and the same plan in every pipeline, deliberately: it
	// is the case where nothing but pipeline_id tells the rows apart.
	alone := mustOpenStore(t, filepath.Join(t.TempDir(), "alone.db"))

	buildAndPrune(ctx, t, alone, jobName, builds, keep)

	oneAlone := totalBytes(tableBytes(ctx, t, alone))
	logFootprint(t, "one pipeline in its own file", tableBytes(ctx, t, alone))

	err := alone.Close()
	if err != nil {
		t.Fatalf("close: %v", err)
	}

	shared := make([]*Store, 0, pipelines)

	for i := range pipelines {
		st, err := OpenStore(path, fmt.Sprintf("pipeline-%d", i))
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}

		defer func() { _ = st.Close() }()

		shared = append(shared, st)
	}

	for _, st := range shared {
		buildAndPrune(ctx, t, st, jobName, builds, keep)
	}

	sizes := tableBytes(ctx, t, shared[0])
	logFootprint(t, fmt.Sprintf("%d pipelines in one file", pipelines), sizes)

	// Interning is shared across pipelines (node_content is keyed by a hash OF
	// the content), and these three plans are byte-identical, so the shared
	// file should come in UNDER the naive multiple rather than over it. The
	// ceiling is what catches an unscoped prune or index; the generous floor
	// only catches a pipeline whose rows went missing entirely.
	ratio := float64(totalBytes(sizes)) / float64(oneAlone)
	if ratio > pipelines*1.15 {
		t.Errorf("%d pipelines in one file cost %.2fx one pipeline alone; something is not scoped",
			pipelines, ratio)
	}

	if ratio < 1.0 {
		t.Errorf("%d pipelines cost %.2fx one; rows are being lost across pipelines", pipelines, ratio)
	}

	assertEachPipelineAtItsOwnCap(ctx, t, shared, jobName, keep)
}

// buildAndPrune runs `builds` synthetic builds through one st, pruning to
// `keep` after each, which is what a real build does at the end of RunJob.
func buildAndPrune(ctx context.Context, t *testing.T, st *Store, jobName string, builds, keep int) {
	t.Helper()

	for build := 1; build <= builds; build++ {
		syntheticBuild(ctx, t, st, jobName, build)

		err := st.Prune(ctx, store.Retention{JobName: jobName, Runs: keep}, "")
		if err != nil {
			t.Fatalf("Prune: %v", err)
		}
	}
}

// assertEachPipelineAtItsOwnCap checks that retention bounded every pipeline
// separately. A cap applied globally would leave the file at `keep` runs in
// total rather than `keep` per pipeline, and each pipeline would see a
// fraction of its own history.
func assertEachPipelineAtItsOwnCap(ctx context.Context, t *testing.T, shared []*Store, jobName string, keep int) {
	t.Helper()

	for i, st := range shared {
		runs, err := st.ListRuns(ctx, jobName, keep*len(shared))
		if err != nil {
			t.Fatalf("ListRuns: %v", err)
		}

		if len(runs) != keep {
			t.Errorf("pipeline-%d kept %d runs, want %d — retention is not per pipeline", i, len(runs), keep)
		}
	}

	want := keep * len(shared)
	if got := countRows(ctx, t, shared[0], "runs"); got != want {
		t.Errorf("the file holds %d runs, want %d — one pipeline's prune reached another's", got, want)
	}
}

// TestRetiringAJobSweepsTheContentOnlyItNamed: node_content is shared, so no cascade reaches it; the retire has to sweep what its cascade orphaned, and must leave what another job still names.
func TestRetiringAJobSweepsTheContentOnlyItNamed(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st := mustOpenStore(t, filepath.Join(t.TempDir(), "state.db"))

	defer func() { _ = st.Close() }()

	for job, content := range map[string]string{"drop": "only drop runs this", "keep": "keep runs this"} {
		err := st.RecordNode(ctx, store.NodeRecord{Hash: "hash-" + job, Kind: "task", Content: map[string]any{"run": content}}, job, store.NodeSucceeded, nil, nil)
		if err != nil {
			t.Fatalf("RecordNode(%s): %v", job, err)
		}
	}

	err := st.RetireAbsent(ctx, []string{"keep"}, nil)
	if err != nil {
		t.Fatalf("RetireAbsent: %v", err)
	}

	if got := countRows(ctx, t, st, "node_content"); got != 1 {
		t.Errorf("node_content holds %d rows after the retire, want only the declared job's", got)
	}

	if got := countRows(ctx, t, st, "jobs"); got != 1 {
		t.Errorf("jobs holds %d rows after the retire, want only the declared job", got)
	}
}
