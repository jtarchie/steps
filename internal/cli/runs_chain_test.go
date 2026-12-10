package cli

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/web"
)

// The terminal saw build pass, but the daemon gave up on test anyway (a retry of build failed in between): the terminal must take the daemon's word and end, not wait for a run that will never start.
func TestFollowChainEndsWhenTheDaemonGivesUpOnAJob(t *testing.T) {
	t.Parallel()

	for name, chain := range map[string]func(w http.ResponseWriter){
		"given up": func(w http.ResponseWriter) {
			_, _ = w.Write([]byte(`[{"name":"test","after":["build"],"status":"` + web.ChainNotRun + `","blocked":"build"}]`))
		},
		"no chain any more": func(w http.ResponseWriter) { http.Error(w, "no chain", http.StatusNotFound) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/pipelines/one-off.x/runs":
					_, _ = w.Write([]byte("[]"))
				case "/api/pipelines/one-off.x/chain":
					chain(w)
				default:
					http.NotFound(w, r)
				}
			}))
			defer daemon.Close()

			client, err := newDaemonClient(daemon.URL)
			if err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			var out bytes.Buffer

			err = followChain(ctx, &out, ProgressFlags{Progress: "plain"}, remoteRuns{client: client, pipeline: "one-off.x"}, []web.OneOffJob{{Name: "test", After: []string{"build"}}})

			var skipped notRunError
			if !errors.As(err, &skipped) || ctx.Err() != nil {
				t.Fatalf("following a job the daemon gave up on = %v (context %v), want it reported as not run", err, ctx.Err())
			}

			if !strings.Contains(out.String(), "not run: test") {
				t.Errorf("the terminal never said test would not run:\n%s", out.String())
			}
		})
	}
}

func TestSayOverridesNamesFieldsAndMarksTheAddedOnes(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	sayOverrides(&out, copiedPipeline, map[string]map[string]string{"repo": {"branch": "secret-branch", "depth": "secret-depth"}})

	got := out.String()

	for _, want := range []string{"source: repo.branch replaced", "source: repo.depth ADDED"} {
		if !strings.Contains(got, want) {
			t.Errorf("the overrides said\n%s\nwant %q", got, want)
		}
	}

	if strings.Contains(got, "secret") || strings.Contains(got, "repo.branch ADDED") {
		t.Errorf("the overrides printed a value, or called a field the anchored source sets added:\n%s", got)
	}
}

// copiedPipeline is config's EditOneOffSource fixture: repo's source is an anchor, which an override must see through.
const copiedPipeline = `
resources:
- name: other
  type: git
  source: &shared
    uri: /origin
    branch: main
- name: repo
  type: git
  source: *shared
- name: tools
  type: git
  source: {uri: /tools}

jobs:
- name: prep
  plan:
  - get: tools
  - get: repo
- name: build
  plan:
  - in_parallel:
    - get: tools
      passed: [prep]
    - get: repo
- name: deploy
  plan:
  - get: repo
    passed: [build]
`
