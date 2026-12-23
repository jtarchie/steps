package config

import (
	"strings"
	"testing"
)

// githubPipeline is a pipeline with one github-prs resource, one of each
// publishing type, and a job that gets and puts; extra is spliced into the
// pull request resource's source:, and plan replaces the job's plan when set.
func githubPipeline(extra, plan string) string {
	if plan == "" {
		plan = `
  - get: pr
  - task: write
    outputs: [out]
    run: echo hi > out/body.md
  - put: comment
    inputs: [pr, out]
    params: {body_file: out/body.md}`
	}

	return `
resources:
- name: pr
  type: github-prs
  source:
    repo: acme/app` + extra + `
- name: comment
  type: github-pr-comment
  source: {repo: acme/app}
- name: review
  type: github-pr-review
  source: {repo: acme/app}
- name: said
  type: github-comments
  source: {repo: acme/app}
- name: mark
  type: github-reaction
  source: {repo: acme/app}
jobs:
- name: build
  plan:` + plan + `
`
}

func TestGitHubTypesAreBuiltIn(t *testing.T) {
	t.Parallel()

	cfg, err := LoadConfig(writeConfig(t, githubPipeline("", "")))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}

	for _, name := range GitHubTypes() {
		resourceType, err := cfg.FindResourceType(name)
		if err != nil {
			t.Fatal(err)
		}

		if resourceType.Config.Backend() != BackendGitHub || resourceType.Config.GitHub != name {
			t.Errorf("%s: backend %s, kind %q", name, resourceType.Config.Backend(), resourceType.Config.GitHub)
		}
	}
}

// TestGitHubLoadRules: everything wrong with a github-* resource that can be
// known without a request is a load error naming it.
func TestGitHubLoadRules(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct{ extra, plan, want string }{
		"misspelled key":            {extra: "\n    auhtor: alice", want: "auhtor"},
		"a valid filter loads":      {extra: "\n    base: main", plan: "\n  - get: said", want: ""},
		"login with a space":        {extra: "\n    author: 'alice repo:other/repo'", want: `source.author: "alice repo:other/repo"`},
		"reviewer with a space":     {extra: "\n    review_requested: 'a b'", want: "source.review_requested"},
		"label with a quote":        {extra: "\n    labels: ['say \"hi\"']", want: "source.labels"},
		"base with a space":         {extra: "\n    base: 'main is:closed'", want: "source.base"},
		"include reviews":           {extra: "\n    include: [reviews]", plan: "\n  - get: pr", want: ""},
		"include a comment's thing": {extra: "\n    include: [conversation]", want: `source.include: "conversation" is not something a pull request can include`},
		"token as a value":          {extra: "\n    token_env: ghp_abc=123", want: "NAME of an environment variable"},
		"endpoint not a url":        {extra: "\n    endpoint: api.github.com", want: "source.endpoint"},
		"https endpoint any host":   {extra: "\n    endpoint: https://ghe.example.com/api/v3", want: ""},
		"http localhost":            {extra: "\n    endpoint: http://localhost:8080", want: ""},
		"http 127.0.0.1":            {extra: "\n    endpoint: http://127.0.0.1:8080/api/v3", want: ""},
		"http other 127 address":    {extra: "\n    endpoint: http://127.1.2.3:8080", want: ""},
		"http ipv6 loopback":        {extra: "\n    endpoint: \"http://[::1]:8080\"", want: ""},
		"http non-loopback host":    {extra: "\n    endpoint: http://example.com/api/v3", want: "source.endpoint: http is only accepted for a loopback host"},
		"http loopback lookalike":   {extra: "\n    endpoint: http://127.0.0.1.example.com", want: "cleartext"},
		"http localhost userinfo":   {extra: "\n    endpoint: http://localhost@example.com", want: "use an https URL"},
		"http non-loopback address": {extra: "\n    endpoint: http://10.0.0.5", want: "cleartext"},
		"get with params":           {plan: "\n  - get: pr\n    params: {depth: 1}", want: "takes no params"},
		"put to a find":             {plan: "\n  - put: pr", want: "only finds work"},
		"put to comments":           {plan: "\n  - put: said", want: "only finds work"},
		"get of a post":             {plan: "\n  - get: comment", want: "only publishes"},
		"put without a body":        {plan: "\n  - put: comment\n    params: {}", want: "params.body_file is required"},
		"put with both targets":     {plan: "\n  - put: comment\n    params: {body_file: a, from: pr, number: '1'}", want: "name one"},
		"put with unknown params":   {plan: "\n  - put: comment\n    params: {body_file: a, bodyfile: b}", want: "bodyfile"},
		"review with a bad event":   {plan: "\n  - put: review\n    params: {body_file: a, event: merge}", want: `params.event: "merge"`},
		"get of a reaction":         {plan: "\n  - get: mark", want: "only publishes"},
		"put to a reaction loads":   {plan: "\n  - get: said\n  - put: mark\n    inputs: [said]\n    params: {add: rocket, remove: eyes}", want: ""},
		"reaction quoted +1":        {plan: "\n  - get: said\n  - put: mark\n    inputs: [said]\n    params: {add: '+1'}", want: ""},
		"reaction from all":         {plan: "\n  - get: pr\n  - get: said\n  - put: mark\n    inputs: all\n    params: {remove: eyes, from: said}", want: ""},
		"reaction aliased get":      {plan: "\n  - get: asked\n    resource: said\n  - put: mark\n    inputs: [asked]\n    params: {add: eyes}", want: ""},
		"reaction not in the set":   {plan: "\n  - get: said\n  - put: mark\n    inputs: [said]\n    params: {add: white_check_mark}", want: `params.add: "white_check_mark" is not a GitHub reaction (+1, -1, laugh, confused, heart, hooray, rocket, eyes)`},
		"reaction unquoted +1":      {plan: "\n  - get: said\n  - put: mark\n    inputs: [said]\n    params: {add: +1}", want: `quote it`},
		"reaction says nothing":     {plan: "\n  - get: said\n  - put: mark\n    inputs: [said]\n    params: {from: said}", want: "params.add or params.remove is required"},
		"reaction add is remove":    {plan: "\n  - get: said\n  - put: mark\n    inputs: [said]\n    params: {add: eyes, remove: eyes}", want: "same reaction"},
		"reaction no inputs":        {plan: "\n  - get: said\n  - put: mark\n    params: {add: eyes}", want: "no github-comments get among its inputs"},
		"reaction on a pr get":      {plan: "\n  - get: pr\n  - put: mark\n    inputs: [pr]\n    params: {add: eyes}", want: "no github-comments get among its inputs"},
		"reaction from a pr get":    {plan: "\n  - get: pr\n  - get: said\n  - put: mark\n    inputs: [pr, said]\n    params: {add: eyes, from: pr}", want: `params.from: "pr" is not a github-comments get among this put's inputs (said)`},
		"reaction unknown param":    {plan: "\n  - get: said\n  - put: mark\n    inputs: [said]\n    params: {add: eyes, emoji: eyes}", want: "emoji"},
		"in_thread loads":           {plan: "\n  - get: said\n  - put: comment\n    inputs: [said]\n    params: {body_file: a, in_thread: true}", want: ""},
		"in_thread from all":        {plan: "\n  - get: pr\n  - get: said\n  - put: comment\n    inputs: all\n    params: {body_file: a, in_thread: true, from: said}", want: ""},
		"in_thread no comment":      {plan: "\n  - get: pr\n  - put: comment\n    inputs: [pr]\n    params: {body_file: a, in_thread: true}", want: "no github-comments get among its inputs names the comment to answer"},
		"in_thread from a pr get":   {plan: "\n  - get: pr\n  - get: said\n  - put: comment\n    inputs: [pr, said]\n    params: {body_file: a, in_thread: true, from: pr}", want: `params.from: "pr" is not a github-comments get among this put's inputs (said)`},
		"in_thread with number":     {plan: "\n  - get: said\n  - put: comment\n    inputs: [said]\n    params: {body_file: a, in_thread: true, number: '1'}", want: "params.in_thread answers a comment"},
		"in_thread off, pr get":     {plan: "\n  - get: pr\n  - put: comment\n    inputs: [pr]\n    params: {body_file: a, in_thread: false}", want: ""},
		"in_thread on a review":     {plan: "\n  - get: said\n  - put: review\n    inputs: [said]\n    params: {body_file: a, in_thread: true}", want: "in_thread"},
	} {
		_, err := LoadConfig(writeConfig(t, githubPipeline(tc.extra, tc.plan)))

		if tc.want == "" {
			if err != nil {
				t.Errorf("%s: err = %v, want it to load", name, err)
			}

			continue
		}

		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}

func TestGitHubCommentsLoadRules(t *testing.T) {
	t.Parallel()

	pipeline := func(source string) string {
		return `
resources:
- name: said
  type: github-comments
  source:
    repo: acme/app
` + source + `
jobs:
- name: build
  plan:
  - get: said
`
	}

	for name, tc := range map[string]struct{ source, want string }{
		"bad pattern":                 {"    body: '(unclosed'", "source.body"},
		"unknown kind":                {"    kinds: [commit]", `source.kinds: "commit"`},
		"bad author":                  {"    author: 'a b'", "source.author"},
		"author list loads":           {"    author: [alice, '@me', 'dependabot[bot]']", ""},
		"bad author in a list":        {"    author: [alice, 'a b']", `source.author: "a b"`},
		"blank author in a list":      {"    author: [alice, '']", `source.author: ""`},
		"empty author list":           {"    author: []", "source.author: an empty list"},
		"author mapping":              {"    author: {login: alice}", "must be a login or a list of logins"},
		"skip_reacted loads":          {"    skip_reacted: rocket", ""},
		"skip_reacted not a reaction": {"    skip_reacted: white_check_mark", `source.skip_reacted: "white_check_mark" is not a GitHub reaction`},
		"skip_reacted unquoted -1":    {"    skip_reacted: -1", "quote it"},
		"enterprise endpoint loads":   {"    endpoint: https://x.example/api/v3", ""},
		"labels load":                 {"    labels: [factory, 'needs \"review\"']", ""},
		"blank label":                 {"    labels: [factory, ' ']", "source.labels: a blank label"},
		"include loads":               {"    include: [conversation, review_comments, reviews]", ""},
		"include unknown":             {"    include: [thread]", `source.include: "thread" is not something a comment can include`},
	} {
		_, err := LoadConfig(writeConfig(t, pipeline(tc.source)))

		if tc.want == "" {
			if err != nil {
				t.Errorf("%s: err = %v, want it to load", name, err)
			}

			continue
		}

		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}

// TestGitHubIssuesLoadRules: a github-issues source is checked as github-prs' is, and it finds work, so a put to it or a get with params is refused.
func TestGitHubIssuesLoadRules(t *testing.T) {
	t.Parallel()

	pipeline := func(source, plan string) string {
		if plan == "" {
			plan = "\n  - get: issue"
		}

		return `
resources:
- name: issue
  type: github-issues
  source:
    repo: acme/app
` + source + `
jobs:
- name: build
  plan:` + plan + `
`
	}

	for name, tc := range map[string]struct{ source, plan, want string }{
		"every filter loads":      {source: "    author: '@me'\n    assignee: alice\n    labels: [self-build, 'needs plan']", want: ""},
		"misspelled key":          {source: "    lables: [x]", want: "lables"},
		"collaborators' comments": {source: "    comment_authors: collaborators", want: ""},
		"comments by a login":     {source: "    comment_authors: alice", want: `source.comment_authors: "alice" is not collaborators`},
		"a pr-only filter":        {source: "    base: main", want: "base"},
		"login with a space":      {source: "    assignee: 'alice is:closed'", want: `source.assignee: "alice is:closed"`},
		"bad author":              {source: "    author: 'a b'", want: "source.author"},
		"label with a quote":      {source: "    labels: ['say \"hi\"']", want: "source.labels"},
		"blank label":             {source: "    labels: [' ']", want: "source.labels"},
		"get with params":         {plan: "\n  - get: issue\n    params: {depth: 1}", want: "takes no params"},
		"put to the finder":       {plan: "\n  - put: issue", want: "only finds work"},
		"endpoint not a url":      {source: "    endpoint: api.github.com", want: "source.endpoint"},
		"token as a value":        {source: "    token_env: ghp_abc=123", want: "NAME of an environment variable"},
	} {
		_, err := LoadConfig(writeConfig(t, pipeline(tc.source, tc.plan)))

		if tc.want == "" {
			if err != nil {
				t.Errorf("%s: err = %v, want it to load", name, err)
			}

			continue
		}

		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}

func TestGitHubResourceRefusals(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct{ yaml, want string }{
		"repo not owner/name": {`
resources:
- name: pr
  type: github-prs
  source: {repo: app}
jobs:
- name: build
  plan: [{get: pr}]
`, "source.repo must be owner/name"},
		"env on the resource": {`
resources:
- name: pr
  type: github-prs
  env: [OTHER_TOKEN]
  source: {repo: acme/app}
jobs:
- name: build
  plan: [{get: pr}]
`, "env: has no effect"},
		"placed with tags": {`
resources:
- name: pr
  type: github-prs
  tags: [vpc]
  source: {repo: acme/app}
jobs:
- name: build
  plan: [{get: pr}]
`, "tags: is not valid"},
	} {
		_, err := LoadConfig(writeConfig(t, tc.yaml))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}

// TestGitHubTokenIsARequirement: validate names the one variable the type
// cannot run without, and names the one source.token_env asks for.
func TestGitHubTokenIsARequirement(t *testing.T) {
	t.Setenv("GH_TOKEN", "")
	t.Setenv("ACME_TOKEN", "")

	cfg, err := LoadConfig(writeConfig(t, githubPipeline("\n    token_env: ACME_TOKEN", "")))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}

	problems := cfg.CheckEnvironment(t.Context())

	details := make([]string, 0, len(problems))
	for _, problem := range problems {
		details = append(details, problem.Target+" "+problem.Detail)
	}

	joined := strings.Join(details, "\n")
	if !strings.Contains(joined, `resource "pr" $ACME_TOKEN is not set`) || !strings.Contains(joined, `resource "comment" $GH_TOKEN is not set`) {
		t.Errorf("problems = %q, want the pr resource's own variable and the comment resource's default", joined)
	}

	t.Setenv("GH_TOKEN", "set")
	t.Setenv("ACME_TOKEN", "set")

	if problems := cfg.CheckEnvironment(t.Context()); len(problems) != 0 {
		t.Errorf("problems with both set = %v, want none", problems)
	}
}

// TestGitHubCheckoutDefaultsToTheTree: checkout: is the tree unless set false or git, on both resources that can lay a pull request down, and nothing else loads.
func TestGitHubCheckoutDefaultsToTheTree(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		value any
		want  GitHubCheckout
	}{
		"unset": {nil, GitHubCheckoutTree},
		"true":  {true, GitHubCheckoutTree},
		"false": {false, GitHubCheckoutNone},
		"git":   {"git", GitHubCheckoutGit},
	} {
		raw := map[string]any{"repo": "acme/app"}
		if tc.value != nil {
			raw["checkout"] = tc.value
		}

		prs, err := ParseGitHubPRsSource(raw)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		comments, _, err := ParseGitHubCommentsSource(raw)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		if prs.Checkout != tc.want || comments.Checkout != tc.want {
			t.Errorf("%s: prs %q, comments %q; want %q", name, prs.Checkout, comments.Checkout, tc.want)
		}
	}

	for _, bad := range []any{"svn", "true", "none", 1} {
		_, err := ParseGitHubPRsSource(map[string]any{"repo": "acme/app", "checkout": bad})
		if err == nil || !strings.Contains(err.Error(), "must be true (the tree), false (no tree) or git") {
			t.Errorf("checkout: %#v loaded (err %v), want it refused naming the three choices", bad, err)
		}
	}
}

// A token_env naming a secrets: key is the daemon's to resolve when the resource runs, so its absence from the environment is no problem to report.
func TestGitHubTokenFromSecretsIsNoPreflightProblem(t *testing.T) {
	t.Setenv("ACME_TOKEN", "")
	t.Setenv("GH_TOKEN", "set")

	cfg, err := LoadConfig(writeConfig(t, githubPipeline("\n    token_env: ACME_TOKEN\n  secrets: {ACME_TOKEN: ((ci:acme))}", "")))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}

	for _, problem := range cfg.CheckEnvironment(t.Context()) {
		if strings.Contains(problem.Detail, "ACME_TOKEN") {
			t.Errorf("preflight reported a token the resource's secrets: provides: %s %s", problem.Target, problem.Detail)
		}
	}
}

// TestGitHubTypeIsReplacedByAPipelinesOwn: declaring a type under a github-* name is the pipeline's choice; the built-in's source: rules no longer apply to its resources.
func TestGitHubTypeIsReplacedByAPipelinesOwn(t *testing.T) {
	t.Parallel()

	cfg, err := LoadConfig(writeConfig(t, `
resource_types:
- name: github-prs
  config: {check: "echo []"}
resources:
- name: pr
  type: github-prs
  source: {anything: goes}
jobs:
- name: build
  plan: [{get: pr}]
`))
	if err != nil {
		t.Fatalf("redeclaring github-prs: %v, want the pipeline's own type loaded", err)
	}

	resourceType, err := cfg.FindResourceType(GitHubPRsType)
	if err != nil {
		t.Fatal(err)
	}

	if resourceType.Config.Backend() != BackendShell {
		t.Errorf("backend = %s, want the pipeline's shell type", resourceType.Config.Backend())
	}
}
