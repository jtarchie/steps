package config

import (
	"strings"
	"testing"
)

func loadUnderDefault(t *testing.T, pipeline string) (*Config, error) {
	t.Helper()

	return Load(writeConfig(t, pipeline), "p", nil, WithDefaultTag("box"))
}

// The default is the lowest rung: every nearer tag beats it, it reaches a placeable resource only after the steps resolved, and an in-process get ignores it while its hook does not.
func TestTheDefaultTagIsTheLowestRung(t *testing.T) {
	t.Parallel()

	cfg, err := loadUnderDefault(t, taggedResourceTypes+`
resources:
- name: plain
  type: probe
  source: {}
- name: vpc
  type: probe
  tags: [vpc]
  source: {}
- name: tick
  type: cron
  source: {expression: "0 2 * * *"}
jobs:
- name: untagged
  plan:
  - get: plain
  - get: vpc
  - task: t
    run: "true"
  - task: own
    tags: [gpu]
    run: "true"
  - do:
    - task: inner
      run: "true"
    tags: [blk]
  - get: tick
    on_failure:
      task: hook
      run: "true"
  - approval: {message: ship?}
- name: tagged
  tags: [gpu]
  plan:
  - get: plain
`)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	plan := cfg.Jobs[0].Plan
	resource := func(name string) []string {
		found, err := cfg.FindResource(name)
		if err != nil {
			t.Fatal(err)
		}

		return found.Tags
	}

	for _, tc := range []struct {
		what string
		got  []string
		want string
	}{
		{"a get of an untagged resource", plan[0].Tags, "box"},
		{"a get of a tagged resource", plan[1].Tags, "vpc"},
		{"an untagged task", plan[2].Tags, "box"},
		{"a task's own tag", plan[3].Tags, "gpu"},
		{"a step in a tagged do:", plan[4].Do[0].Tags, "blk"},
		{"a cron get, in-process", plan[5].Tags, ""},
		{"the cron get's hook task", plan[5].Hooks.OnFailure.Tags, "box"},
		{"an approval, which runs no command", plan[6].Tags, ""},
		{"a job-tagged get of an untagged resource", cfg.Jobs[1].Plan[0].Tags, "gpu"},
		{"an untagged resource", resource("plain"), "box"},
		{"a tagged resource", resource("vpc"), "vpc"},
		{"a cron resource", resource("tick"), ""},
	} {
		if got := strings.Join(tc.got, ","); got != tc.want {
			t.Errorf("%s has tags %q, want %q", tc.what, got, tc.want)
		}
	}
}

// A pull request's tree laid down in this process is refused under a default tag, unless the get lays none or clones it in the type's image, on the worker.
func TestTheDefaultTagRefusesACheckoutOnTheDaemon(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, kind, source, types string
		refused                   bool
	}{
		{"prs, the default tree", "github-prs", "{repo: acme/app}", "", true},
		{"prs, git", "github-prs", "{repo: acme/app, checkout: git}", "", true},
		{"prs, none", "github-prs", "{repo: acme/app, checkout: false}", "", false},
		{"prs, git in an image", "github-prs", "{repo: acme/app, checkout: git}", "resource_types:\n- {name: github-prs, image: alpine/git}\n", false},
		{"prs, the default tree in an image", "github-prs", "{repo: acme/app}", "resource_types:\n- {name: github-prs, image: alpine/git}\n", true},
		{"comments, the default kinds", "github-comments", "{repo: acme/app}", "", true},
		{"comments, git in an image", "github-comments", "{repo: acme/app, checkout: git}", "resource_types:\n- {name: github-comments, image: alpine/git}\n", false},
		{"comments, issues only", "github-comments", "{repo: acme/app, kinds: [issue]}", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			pipeline := tc.types + `
resources:
- name: pr
  type: ` + tc.kind + `
  source: ` + tc.source + `
jobs:
- name: review
  plan:
  - get: pr
`

			_, err := loadUnderDefault(t, pipeline)
			if refused := err != nil && strings.Contains(err.Error(), "checkout: false") && strings.Contains(err.Error(), "image:"); refused != tc.refused {
				t.Errorf("refused = %v (%v), want %v", refused, err, tc.refused)
			}

			if !tc.refused && err != nil {
				t.Errorf("a get that lays no tree is refused: %v", err)
			}

			_, err = LoadConfig(writeConfig(t, pipeline))
			if err != nil {
				t.Errorf("without a default the get loads: %v", err)
			}
		})
	}
}

// A refusal under the default names it rather than a job, and does not advise moving a tag the pipeline never wrote.
func TestTheDefaultTagRefusalNamesTheOption(t *testing.T) {
	t.Parallel()

	for _, step := range []string{"agent: bare\n    messages: [hi]", "task: fenced\n    sandbox: true\n    run: \"true\""} {
		_, err := loadUnderDefault(t, inheritedTagAgents+`
jobs:
- name: review
  plan:
  - `+step+`
`)
		if err == nil || !strings.Contains(err.Error(), "inherited from the daemon's default-tag") || strings.Contains(err.Error(), "move tags:") {
			t.Errorf("%s: got %v, want a refusal naming the default-tag and not the do: advice", step, err)
		}
	}
}

// Under the default a clone in the type's image is placed and its check is not: the get carries the default, the resource does not, so a poll dials no worker for a request this process makes itself.
func TestTheDefaultTagPlacesOnlyTheClone(t *testing.T) {
	t.Parallel()

	cfg, err := loadUnderDefault(t, `
resource_types:
- {name: github-prs, image: alpine/git}
resources:
- name: pr
  type: github-prs
  source: {repo: acme/app, checkout: git}
jobs:
- name: review
  plan:
  - get: pr
`)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if got := strings.Join(cfg.Jobs[0].Plan[0].Tags, ","); got != "box" {
		t.Errorf("the get has tags %q, want the default box: its clone runs on the worker", got)
	}

	resource, err := cfg.FindResource("pr")
	if err != nil {
		t.Fatal(err)
	}

	if len(resource.Tags) != 0 || cfg.PlaceableCheck("pr") {
		t.Errorf("the resource has tags %v and a placeable check %v; its check runs in this process", resource.Tags, cfg.PlaceableCheck("pr"))
	}
}
