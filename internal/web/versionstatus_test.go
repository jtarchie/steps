package web

import (
	"strings"
	"testing"

	"github.com/jtarchie/steps/internal/store"
)

// TestRunlessStateSaysWhyThereIsNoRun: an empty cell is four different facts,
// and each must read as its own word.
func TestRunlessStateSaysWhyThereIsNoRun(t *testing.T) {
	t.Parallel()

	every := consumer{Job: "build", mode: "every"}
	latest := consumer{Job: "build", mode: "latest"}
	pinned := consumer{Job: "build", mode: "pinned", pin: map[string]string{"ref": "v1"}}

	for _, tc := range []struct {
		name                string
		c                   consumer
		order, mark, newest int64
		pinned, queued      bool
		want                string
	}{
		{"every, ahead of the mark, queued", every, 5, 4, 0, false, true, "queued"},
		{"every, ahead of the mark, nothing queued", every, 5, 4, 0, false, false, "waiting"},
		{"every, at the mark", every, 4, 4, 0, false, true, "reaped"},
		{"every, below the mark", every, 3, 4, 0, false, false, "reaped"},
		{"latest, the newest version, queued", latest, 6, 0, 6, false, true, "queued"},
		{"latest, the newest version", latest, 6, 0, 6, false, false, "waiting"},
		{"latest, an older version, queued", latest, 5, 0, 6, false, true, "superseded"},
		{"latest, an older version", latest, 2, 0, 6, false, false, "superseded"},
		{"pinned, the pin", pinned, 2, 0, 0, true, false, "waiting"},
		{"pinned, the pin, queued", pinned, 2, 0, 0, true, true, "queued"},
		{"pinned, not the pin", pinned, 9, 0, 0, false, true, "not pinned"},
	} {
		got := runlessState(tc.c, tc.order, tc.mark, tc.newest, tc.pinned, tc.queued, false)
		if got != tc.want {
			t.Errorf("%s: runlessState = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestMatchesPin: a pin names a subset of a version's fields, written as
// text, so a numeric field still matches its YAML spelling.
func TestMatchesPin(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		version store.VersionKey
		pin     map[string]string
		want    bool
	}{
		{`{"ref":"v1","n":3}`, map[string]string{"ref": "v1"}, true},
		{`{"ref":"v1","n":3}`, map[string]string{"n": "3"}, true},
		{`{"ref":"v2"}`, map[string]string{"ref": "v1"}, false},
		{`{"ref":"v1"}`, map[string]string{"ref": "v1", "n": "3"}, false},
		{`{"ref":"v1"}`, nil, false},
	} {
		got := matchesPin(tc.version, tc.pin)
		if got != tc.want {
			t.Errorf("matchesPin(%s, %v) = %v, want %v", tc.version, tc.pin, got, tc.want)
		}
	}
}

// TestResourceDetailSaysWhenNoJobGetsIt: with no consumer there are no job
// columns, and the page says so rather than leaving the reader to wonder
// where they went.
func TestResourceDetailSaysWhenNoJobGetsIt(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)

	cfg := pipeline.Config()
	for i := range cfg.Jobs {
		cfg.Jobs[i].Plan = cfg.Jobs[i].Plan[1:]
	}

	_, body := get(t, server, "/p/demo/resources/repo")

	if !strings.Contains(body, "no job gets this resource") {
		t.Errorf("a resource no job gets does not say so:\n%s", body)
	}
}

// TestAnEveryJobsCellIsReadAgainstWhatItConsumed: a `version: every` job will build every version past its own consumed mark, so one behind the mark with no run is reaped history — not one still waiting its turn.
func TestAnEveryJobsCellIsReadAgainstWhatItConsumed(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)
	ctx := t.Context()

	pipeline.Config().Jobs[0].Plan[0].Version = "every"

	_, err := pipeline.Store.RecordVersions(ctx, "repo", []map[string]any{{"ref": "aaa"}, {"ref": "bbb"}}, 0)
	if err != nil {
		t.Fatalf("RecordVersions: %v", err)
	}

	err = pipeline.Store.RecordConsumedMark(ctx, "build", "repo", 1<<40)
	if err != nil {
		t.Fatalf("RecordConsumedMark: %v", err)
	}

	_, body := get(t, server, "/p/demo/resources/repo")

	if got := strings.Count(body, ">reaped</span>"); got != 2 {
		t.Errorf("%d of build's two cells read as reaped, want both: it consumed past them:\n%s", got, body)
	}
}

// A supersede: job never builds a version a newer one of its group replaced, whether the cursor has passed it or not yet: neither "reaped" nor "waiting" is true of it.
func TestASupersedeJobsReplacedVersionReadsSuperseded(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)
	ctx := t.Context()

	cfg := pipeline.Config()
	cfg.Jobs = cfg.Jobs[:1]
	step := &cfg.Jobs[0].Plan[0]
	step.Version, step.Supersede = "every", "branch"

	_, err := pipeline.Store.RecordVersions(ctx, "repo", []map[string]any{
		{"ref": "aaa", "branch": "fix"}, {"ref": "bbb", "branch": "main"}, {"ref": "ccc", "branch": "fix"}, {"ref": "ddd"},
	}, 0)
	if err != nil {
		t.Fatalf("RecordVersions: %v", err)
	}

	_, body := get(t, server, "/p/demo/resources/repo")

	if got := strings.Count(body, ">superseded</span>"); got != 1 {
		t.Errorf("%d cells read superseded, want only fix@aaa's, which fix@ccc replaced:\n%s", got, body)
	}

	if got := strings.Count(body, ">waiting</span>") + strings.Count(body, ">queued</span>"); got != 3 {
		t.Errorf("%d cells wait, want main@bbb, fix@ccc and the ungrouped ddd:\n%s", got, body)
	}
}

// TestANeverCheckedResourceSpansEveryColumn:the placeholder row is one cell across the version column and one per consuming job, or the table draws it ragged.
func TestANeverCheckedResourceSpansEveryColumn(t *testing.T) {
	t.Parallel()

	server, _ := testPipeline(t)

	_, body := get(t, server, "/p/demo/resources/repo")

	if !strings.Contains(body, `<td class="faint" colspan="3">never checked</td>`) {
		t.Errorf("never-checked row does not span the version column and build's and deploy's:\n%s", body)
	}
}
