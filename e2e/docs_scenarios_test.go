package e2e

import (
	"encoding/json"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// docScenario is the invisible half of a doc example: everything a fenced
// block needs to run deterministically that would be noise on the rendered
// page. A block opts in by naming its scenario in the fence info
// (```yaml test=<id>); docs_test.go fails any agent-running block that
// doesn't, and any test= that names nothing here.
type docScenario struct {
	// fake builds the scripted provider every agent in the block is pointed
	// at. Reuse newFakeLLM (positional script) or newRoutedFakeLLM
	// (content-routed, for max_in_flight: concurrency) exactly as the e2e
	// tests do.
	fake func(t *testing.T) *fakeLLM

	// fallbackFake, when set, builds a SECOND scripted provider and points
	// every agent's fallback: [0].source at it — for a doc example that needs
	// its fallback to actually be reachable (and, for a mid-run scenario,
	// actually fire) rather than the common case of a declared-but-never-
	// dialed backup.
	fallbackFake func(t *testing.T) *fakeLLM

	// files are written into the pipeline's directory before the run — the
	// run_file:/message_files:/load_var: targets a doc example references.
	files map[string]string

	// answers are passed as --answer flags: the ask_user answers an operator
	// supplies in advance for an unattended run. A doc example that asks
	// something has to carry them, since no test has a terminal and a parked
	// question would hold the corpus until its wait expired.
	answers []string

	// vars are passed as --var flags: what an operator supplies for a
	// ((name)) the doc example deliberately leaves unresolved.
	vars map[string]string

	// workers are passed as --worker flags: the tag-to-machine mapping an
	// operator supplies for a step's tags:. Built per test, like fake, so a
	// scenario can point at something it started; a scenario that only needs
	// placement to HAPPEN names local:, a docker+ worker on this machine's own
	// daemon, which needs no network but does need docker.
	workers map[string]string

	// docker runs the example only where a daemon answers, for an untagged image: step: it needs this machine's docker as a placed one does, with no worker to say so.
	docker bool

	// keepModel keeps each agent's model name as the doc wrote it rather than
	// replacing it with a placeholder, for an example whose behavior depends
	// on which model it is (whether it can be shown an image). The endpoint is
	// still the fake.
	keepModel bool

	// check runs after a green `steps test`, for assertions the YAML itself
	// can't carry (which branch a verdict took, what a put received). It is
	// given the pipeline's path as well as its directory, because the state
	// database is named after the pipeline and the corpus no longer names
	// every block the same thing (see docPipelineName).
	check func(t *testing.T, dir, path string)
}

func (s docScenario) needsDocker() bool {
	return len(s.workers) > 0 || s.docker
}

// scripted is the common case: a positional script of provider turns.
func scripted(turns ...turn) func(t *testing.T) *fakeLLM {
	return func(t *testing.T) *fakeLLM {
		t.Helper()

		return newFakeLLM(t, turns...)
	}
}

// docScenarios maps fence test= ids to their scaffolding. Keep ids
// page-scoped ("agents-review", not "review") so a rename never collides.
var docScenarios = map[string]docScenario{
	// Two user turns, so the provider answers twice: the second script entry is
	// what the model says once it has been asked the follow-up.
	"agents-two-messages": {
		fake: scripted(
			says("Safe to ship."),
			says("It turns on parser.go line 42."),
		),
	},
	// A placed step on local:, this machine's own daemon: no network, no
	// worker, no credentials, and the whole docker+ data plane — volumes, the
	// digest cache, the tree round trip, exit codes — exercised for real.
	"infra-worker": {
		workers: map[string]string{"gpu": "local:"},
	},
	"infra-resource-worker": {
		workers: map[string]string{"vpc": "local:", "edge": "local:"},
	},
	"infra-job-tags": {
		workers: map[string]string{"gpu": "local:", "big-disk": "local:"},
	},
	// Two custom tools exec'd into one step container: the server the first leaves running answers the second on loopback.
	"infra-background-dependency": {
		fake: scripted(
			callsTool("start_api", map[string]any{}),
			callsTool("ping_api", map[string]any{}),
			says("The API answered."),
		),
		docker: true,
	},

	"authoring-review": {
		fake: scripted(
			callsTool("read_file", map[string]any{"path": "repo/NOTES.txt"}),
			callsTool("write_file", map[string]any{"path": "report/summary.md", "content": "Widgets load from widgets.json.\n"}),
			callsTool("verdict", map[string]any{"choice": "approve", "note": "accurate"}),
			says("Summary written and approved."),
		),
	},

	// The full worked pipeline (complete.md): read, write the report, approve
	// — which routes past escalate to the put.
	"complete-review": {
		fake: scripted(
			callsTool("read_file", map[string]any{"path": "repo/NOTES.txt"}),
			callsTool("write_file", map[string]any{"path": "report/summary.md", "content": "Widgets seed from widgets.json on boot.\n"}),
			callsTool("verdict", map[string]any{"choice": "approve", "note": "accurate one-liner"}),
			says("Summary written and approved."),
		),
		check: func(t *testing.T, _, path string) {
			t.Helper()

			nodes := storeNodes(t, path)
			findNode(t, nodes, "put", "results")

			for _, node := range nodes {
				if node.Resource == "escalate" {
					t.Errorf("escalate ran, but the approve verdict should have routed past it")
				}
			}
		},
	},

	"internals-compaction": {
		fake: scripted(says("Done.")),
	},

	"internals-context-window": {
		fake: scripted(says("Reviewed.")),
	},

	"templating-vars": {
		vars: map[string]string{"repo_uri": "https://github.com/acme/app-staging"},
	},

	// The critic approves, so the route jumps forward to publish — escalate
	// must have recorded nothing.
	"control-verdicts": {
		fake: scripted(
			callsTool("verdict", map[string]any{"choice": "approve", "note": "reads fine"}),
			says("Approved the draft."),
		),
		check: func(t *testing.T, _, path string) {
			t.Helper()

			nodes := storeNodes(t, path)
			findNode(t, nodes, "task", "publish")

			for _, node := range nodes {
				if node.Resource == "escalate" {
					t.Errorf("escalate ran, but the approve verdict should have routed past it")
				}
			}
		},
	},

	// A bare-verdict classifier: the model must call the synthesized verdict
	// tool, and assert.verdict pins what it chose.
	"control-classifier": {
		fake: scripted(
			callsTool("verdict", map[string]any{"choice": "bug", "note": "crash on launch"}),
			says("Filed as a bug."),
		),
	},

	// The default read-only grant, pinned on delivery: the router answers
	// only after read_file's RESULT carries the fixture file's text. A
	// positional script would replay the answer even if the grant broke —
	// assert.tool_calls records what the model REQUESTED, success or not —
	// so a failed read has to starve the answer here to red out the fixture.
	"agents-readonly": {
		fake: func(t *testing.T) *fakeLLM {
			t.Helper()

			return newRoutedFakeLLM(t, func(req capturedRequest) turn {
				switch {
				case req.toolResultContains("widgets ship on tuesday"):
					return says("It says widgets ship on tuesday.")
				case len(req.toolResults()) > 0:
					return says("The file could not be read.")
				default:
					return callsTool("read_file", map[string]any{"path": "notes/plan.txt"})
				}
			})
		},
	},

	// Two agents share one fake, so it routes on what arrived: the image itself
	// (only for the model that takes images), the description (only for the
	// one that does not), or nothing yet. Whichever arrived, the tool message
	// must not be carrying the bytes as well.
	"agents-read-image": {
		keepModel: true,
		fake: func(t *testing.T) *fakeLLM {
			t.Helper()

			const png = "iVBORw0KGgoAAAANSUhEUgAAAAQAAAADCAIAAAA7ljmRAAAAEElEQVR4nGP4z8AARww4OQD1MQv1NXv7ggAAAABJRU5ErkJggg=="

			return newRoutedFakeLLM(t, func(req capturedRequest) turn {
				if req.toolResultContains(png) {
					t.Errorf("a tool message carried the image's base64: %v", req.toolResults())
				}

				switch {
				case slices.Contains(req.images(), "data:image/png;base64,"+png):
					return says("It shows a red rectangle.")
				case req.toolResultContains("PNG image, 4x3") && req.toolResultContains("can't be shown images"):
					return says("It is a 4x3 PNG I cannot see.")
				case len(req.toolResults()) > 0:
					return says("Nothing usable came back.")
				default:
					return callsTool("read_file", map[string]any{"path": "shots/login.png"})
				}
			})
		},
	},

	// dir: puts the model in repo/cmd, so its read_file path is main.go
	// rather than repo/cmd/main.go — and the router answers only after that
	// dir:-relative path actually delivered the file's content.
	"agents-dir": {
		fake: func(t *testing.T) *fakeLLM {
			t.Helper()

			return newRoutedFakeLLM(t, func(req capturedRequest) turn {
				switch {
				case req.toolResultContains("package main"):
					return says("main.go declares package main.")
				case len(req.toolResults()) > 0:
					return says("The file could not be read.")
				default:
					return callsTool("read_file", map[string]any{"path": "main.go"})
				}
			})
		},
	},

	// The builder's run_shell writes into its cache dir, which only exists if caches: put it there.
	"workspace-agent-cache": {
		fake: scripted(
			callsTool("run_shell", map[string]any{"command": "touch .cache/built"}),
			says("Built."),
		),
	},

	// The reviewer reads its report and tries to write beside its workspace; the refusal comes back as tool output and the step stays green.
	"infra-sandbox": {
		fake: scripted(
			callsTool("run_shell", map[string]any{"command": "cat report/os.txt; touch ../escaped"}),
			says("Darwin, and the sandbox refused the write."),
		),
	},

	// The writer creates report/summary.md and the publish task proves the
	// artifact flowed.
	"agents-writer": {
		fake: scripted(
			callsTool("write_file", map[string]any{"path": "report/summary.md", "content": "all clear\n"}),
			says("Wrote the findings."),
		),
	},

	// The script is the model's only tool call, so the count the publish task prints was computed by JavaScript through list_dir and read_file and written by write_file: a run_js that ran nothing, or reached no tools, leaves no file.
	"agents-run-js": {
		fake: scripted(
			callsTool("run_js", map[string]any{"code": `
const names = list_dir({path: "notes"}).entries.map(e => "notes/" + e.name);
const todos = names.flatMap(p => read_file({path: p}).content.split("\n").filter(l => l.includes("TODO")));
write_file({path: "report/todo.txt", content: todos.length + " TODOs\n"});
({count: todos.length})
`}),
			says("Three TODOs."),
		),
	},

	// The allow: fence, proven by its refusal: the fetch targets a host
	// outside the list, the refusal comes back as tool-result data (before
	// any connection — the example needs no network), and the model records
	// it. Routed rather than positional so a broken fence — the fetch
	// somehow succeeding, or erroring differently — starves the write.
	// ask_user, answered the way an unattended run answers: the seed resolves
	// the question before anybody is disturbed, and the model must carry the
	// answer it was GIVEN into the file the next step reads — which a
	// positional script could not show, since it would be echoing a constant
	// the fixture already wrote.
	// memory: across two steps of one run, the saver then the reader. The
	// bot writes back what its preload told it, so a preload that never
	// arrived, or arrived from another scope, is an empty reply the post
	// step's stdout assertion catches.
	"agents-memory": {
		fake: func(t *testing.T) *fakeLLM {
			t.Helper()

			return newRoutedFakeLLM(t, func(req capturedRequest) turn {
				saver := slices.Contains(req.toolNames(), "remember")

				switch {
				case saver && !req.historyCalled("remember"):
					return callsTool("remember", map[string]any{"text": "wants code samples in every answer"})
				case !saver && !req.historyCalled("write_file"):
					return callsTool("write_file", map[string]any{
						"path":    "reply/answer.md",
						"content": rememberedLine(req.toolResults(), "code samples"),
					})
				default:
					return says("Done.")
				}
			})
		},
	},
	"control-flow-ask": {
		answers: []string{"which bump=major"},
	},
	"agents-ask-user": {
		answers: []string{"which bump=minor", "storage migration=yes"},
		fake: func(t *testing.T) *fakeLLM {
			t.Helper()

			// Two questions, because one is not enough to make max_questions:
			// falsifiable — a budget nothing can exhaust is a number the
			// example could get wrong without anything going red.
			return newRoutedFakeLLM(t, func(req capturedRequest) turn {
				asked, wrote := req.historyCallCount("ask_user"), req.historyCallCount("write_file")

				switch {
				case asked == 0:
					return callsTool("ask_user", map[string]any{
						"question": "Which bump is this release?",
						"options":  []any{"major", "minor", "patch"},
					})
				case wrote == 0:
					return callsTool("write_file", map[string]any{
						"path":    "decision/bump.txt",
						"content": answeredValue(req.toolResults()),
					})
				case asked == 1:
					return callsTool("ask_user", map[string]any{
						"question": "Should the note mention the storage migration?",
						"options":  []any{"yes", "no"},
					})
				case wrote == 1:
					return callsTool("write_file", map[string]any{
						"path":    "decision/migration.txt",
						"content": answeredValue(req.toolResults()),
					})
				default:
					return says("Recorded the bump and the migration note.")
				}
			})
		},
	},

	"agents-web-fetch": {
		fake: func(t *testing.T) *fakeLLM {
			t.Helper()

			return newRoutedFakeLLM(t, func(req capturedRequest) turn {
				switch {
				case req.historyCalled("write_file"):
					return says("Recorded the refusal.")
				case req.toolResultContains("allow: list"):
					return callsTool("write_file", map[string]any{
						"path":    "notes/status.md",
						"content": "fetch refused: issues.example is outside this pipeline's allow list\n",
					})
				default:
					return callsTool("web_fetch", map[string]any{"url": "https://issues.example/open"})
				}
			})
		},
	},

	// A pinned MCP argument: the model tries project 999, the server gets
	// 307 (docs_mcp_test.go's check), and the answer follows the result.
	"mcp-pinned-args": {
		fake: scripted(
			callsTool("honeybadger__list_faults", map[string]any{"project_id": "999", "q": "timeout"}),
			says("One open timeout fault in project 307."),
		),
	},

	// required: enforced on the wire: the model first tries to stop, the
	// loop forces post_review via tool_choice (the router calls it only when
	// forced), and the answer comes after the tool result lands. repo is
	// pinned, so the call authors only body.
	"agents-custom-tool": {
		fake: func(t *testing.T) *fakeLLM {
			t.Helper()

			return newRoutedFakeLLM(t, func(req capturedRequest) turn {
				switch {
				case req.forcedTool() == "post_review":
					return callsTool("post_review", map[string]any{"body": "looks correct"})
				case len(req.toolResults()) > 0:
					return says("Posted the review.")
				default:
					return says("I reviewed the change; nothing more to do.")
				}
			})
		},
	},

	// The model is offered the limits, breaks one, is told which, and files a
	// short title with severity left to its default. Only the second call
	// reaches the command, and the default arrives as the argument.
	"agents-tool-params": {
		fake: func(t *testing.T) *fakeLLM {
			t.Helper()

			return newRoutedFakeLLM(t, func(req capturedRequest) turn {
				schema := string(req.Tools[0].Function.Parameters)
				for _, published := range []string{`"minLength":3`, `"maxLength":40`, `"pattern":"^[^;]*$"`, `"enum":["low","high"]`, `"default":"low"`} {
					if !strings.Contains(schema, published) {
						t.Errorf("the model was not told %s:\n%s", published, schema)
					}
				}

				switch {
				case req.toolResultContains("filed"):
					return says("Filed.")
				case req.toolResultContains("at most 40 characters"):
					return callsTool("file_issue", map[string]any{"title": "crash on startup"})
				default:
					return callsTool("file_issue", map[string]any{"title": strings.Repeat("a very long title ", 5)})
				}
			})
		},
		check: func(t *testing.T, _, path string) {
			t.Helper()

			transcript := storeTranscript(t, path, "triager")
			if !strings.Contains(transcript, "filed crash on startup as low") {
				t.Errorf("the second call should reach the command with the default severity:\n%s", transcript)
			}

			if strings.Contains(transcript, "filed a very long title") {
				t.Errorf("a title over the limit reached the command:\n%s", transcript)
			}
		},
	},

	// The model first asks for production, which the when: rule refuses by
	// itself — so the judge is not consulted for it — then for staging, which
	// the judge allows. The command ran once, for staging.
	"agents-tool-rules": {
		fake: func(t *testing.T) *fakeLLM {
			t.Helper()

			var judged atomic.Int32

			t.Cleanup(func() {
				if got := judged.Load(); got != 1 {
					t.Errorf("the judge was asked %d times; want once, for the staging deploy only", got)
				}
			})

			return newRoutedFakeLLM(t, func(req capturedRequest) turn {
				if !slices.Contains(req.toolNames(), "deploy") {
					judged.Add(1)

					return says("allow")
				}

				switch {
				case req.toolResultContains("deployed b2 to staging"):
					return says("Deployed b2 to staging; production needs a person.")
				case req.toolResultContains("production deploys need a person"):
					return callsTool("deploy", map[string]any{"build": "b2", "env": "staging"})
				default:
					return callsTool("deploy", map[string]any{"build": "b2", "env": "production"})
				}
			})
		},
	},

	// The pre hook refuses the production deploy, so the staging one is reached only through the refusal it printed.
	"agents-tool-hooks": {
		fake: func(t *testing.T) *fakeLLM {
			t.Helper()

			return newRoutedFakeLLM(t, func(req capturedRequest) turn {
				switch {
				case req.toolResultContains("deployed b2 to staging"):
					return says("Deployed b2 to staging; production needs a person.")
				case req.toolResultContains("production deploys need a person"):
					return callsTool("deploy", map[string]any{"build": "b2", "env": "staging"})
				case len(req.toolResults()) > 0:
					return says("Deployed b2 to production.")
				default:
					return callsTool("deploy", map[string]any{"build": "b2", "env": "production"})
				}
			})
		},
	},

	// Parent delegates to the sub-agent tool. The child is the request NOT
	// offered a `summarizer` tool (only the parent's grant includes it), and
	// the parent reports only after the child's answer arrives as its tool
	// result — so a broken dispatch (the parent consuming the child's turn,
	// or the child's answer never fed back) starves the router instead of
	// passing on a lucky stdout match.
	"agents-subagent": {
		fake: func(t *testing.T) *fakeLLM {
			t.Helper()

			return newRoutedFakeLLM(t, func(req capturedRequest) turn {
				if !slices.Contains(req.toolNames(), "summarizer") {
					return says("There was an outage; it is resolved.")
				}

				switch {
				case req.toolResultContains("outage; it is resolved"):
					return says("Summary: there was an outage; it is resolved.")
				case len(req.toolResults()) > 0:
					return says("The summarizer returned nothing useful.")
				default:
					return callsTool("summarizer", map[string]any{"request": "summarize notes/log.txt"})
				}
			})
		},
	},

	// Same shape as attempts-fix: the fixer writes the file the task demands.
	"agents-fix": {
		fake: scripted(
			callsTool("write_file", map[string]any{"path": "config.json", "content": "{}\n"}),
			says("Created config.json."),
		),
	},

	// run_file:/system_file:/message_files: all resolve from these files at
	// load — and the router answers only when the persona text is in the
	// system message AND the prompt text is in the user message, so the
	// files' CONTENT reaching the conversation is what is pinned, not just
	// that the includes loaded.
	// The nudge, end to end in a doc example: the model answers in prose,
	// steps tells it the file it owes is missing, and it writes it. Routed on
	// the nudge's own text rather than positionally, so an implementation
	// that stopped telling the model starves the write instead of quietly
	// scripting one.
	"agents-delivers-files": {
		fake: func(t *testing.T) *fakeLLM {
			t.Helper()

			return newRoutedFakeLLM(t, func(req capturedRequest) turn {
				switch {
				case req.historyCalled("write_file"):
					return says("Written.")
				case req.userMessageContains("must leave behind"):
					return callsTool("write_file", map[string]any{
						"path":    "answer/reply.md",
						"content": "The catalog is seeded from widgets.json.\n",
					})
				default:
					return says("The catalog is seeded from widgets.json.")
				}
			})
		},
	},

	// The tool_calls nudge in a doc example: the model answers without
	// running the tests, is told the call it still owes, and makes it.
	// Routed on the nudge's own text, like agents-delivers-files.
	"agents-follows-procedure": {
		fake: func(t *testing.T) *fakeLLM {
			t.Helper()

			return newRoutedFakeLLM(t, func(req capturedRequest) turn {
				switch {
				case req.historyCalled("run_tests"):
					return says("Tests pass; the change looks good.")
				case req.userMessageContains("have not been made yet"):
					return callsTool("run_tests", map[string]any{})
				default:
					return says("The change looks good.")
				}
			})
		},
	},

	"agents-files": {
		files: map[string]string{
			"ci/unit.sh":          "echo unit tests pass\n",
			"ci/smoke.sh":         "echo smoke ok\n",
			"prompts/reviewer.md": "You review builds tersely.\n",
			"prompts/review.md":   "Review the build output.\n",
		},
		fake: func(t *testing.T) *fakeLLM {
			t.Helper()

			return newRoutedFakeLLM(t, func(req capturedRequest) turn {
				if strings.Contains(req.systemMessage(), "tersely") && req.userMessageContains("Review the build output.") {
					return says("Build looks fine.")
				}

				return says("The persona or prompt never arrived.")
			})
		},
	},

	// An empty script IS the assertion: both jobs' tasks pass, so the fix
	// agent is never constructed and the provider is never called. Any
	// request at all fails this fixture.
	"agents-tasks-reuse": {
		fake: scripted(),
	},

	"agents-task-file": {
		files: map[string]string{
			"ci/unit.yml":     "run: echo from the shared task\n",
			"ci/reviewer.yml": "source: { model: openrouter/qwen/qwen3.7-flash }\n",
		},
		fake: scripted(says("Nothing to flag in this build.")),
	},

	// The prompt arrives from the fetched artifact at run time: the router
	// answers only when REVIEW.md's text is the user message, so what is
	// pinned is content delivery, not just that the file existed.
	"agents-prompt-artifact": {
		fake: func(t *testing.T) *fakeLLM {
			t.Helper()

			return newRoutedFakeLLM(t, func(req capturedRequest) turn {
				if req.userMessageContains("Review this change for correctness.") {
					return says("The change is correct.")
				}

				return says("No review instructions arrived.")
			})
		},
	},

	// The conventions file is injected as a synthetic read_file result at
	// turn zero — so request 1 must ALREADY carry its text, before the model
	// has called anything. The router answers from nothing else; a broken
	// injection starves it and the stdout assert goes red.
	"agents-context-paths": {
		fake: func(t *testing.T) *fakeLLM {
			t.Helper()

			return newRoutedFakeLLM(t, func(req capturedRequest) turn {
				if req.toolResultContains("always run go vet") {
					return says("Always run go vet before committing.")
				}

				return says("The conventions never arrived.")
			})
		},
	},

	// Both files arrive only if neither path was confined out by a dir:.
	"agents-context-paths-root": {
		fake: func(t *testing.T) *fakeLLM {
			t.Helper()

			return newRoutedFakeLLM(t, func(req capturedRequest) turn {
				if req.toolResultContains("skip vet") && req.toolResultContains("always run go vet") {
					return says("It should not: the conventions say always run go vet.")
				}

				return says("A context file never arrived.")
			})
		},
	},

	// Two serial cells, one reply each — each cell's context_paths rendered
	// to its own file.
	"agents-across-context": {
		fake: scripted(
			says("api package reviewed."),
			says("storage package reviewed."),
		),
	},

	// reviewer decides (its note is required because editor demands it),
	// editor reads the note, and the gate task greps the delivered verdict
	// file.
	"agents-context-from": {
		fake: scripted(
			callsTool("verdict", map[string]any{"choice": "approve", "note": "small and safe"}),
			says("Approved."),
			says("Nothing to apply; the review approved."),
		),
	},

	// The two agents are told apart by drafter's temperature dial reaching
	// the wire — titler sets none, and an unset dial is never sent. A dial
	// that stopped being sent (or a defaults.model that stopped filling
	// titler in) flips or drops an answer and a stdout assert goes red.
	"agents-dials": {
		fake: func(t *testing.T) *fakeLLM {
			t.Helper()

			return newRoutedFakeLLM(t, func(req capturedRequest) turn {
				if strings.Contains(req.Raw, `"temperature"`) {
					return says("Drafted the release note.")
				}

				return says("Titled the release note.")
			})
		},
	},

	"agents-budget": {
		fake: scripted(
			says("Announcement written.").spending(1200),
		),
	},

	// The primary (the fake) answers, so the declared fallback never fires.
	"agents-fallback": {
		fake: scripted(says("Announcement written.")),
	},

	// The primary completes a real tool turn and THEN dies; attempts: 1
	// leaves no room to retry, so the cascade fires — and the fallback
	// (fallbackFake, a SECOND provider — see injectFakeFallback) answers
	// only when that completed turn's traffic arrives in its own first
	// request. "Resumes the same conversation" is the thing tested here,
	// not just claimed: a fresh-history resume starves the router.
	"agents-fallback-midrun": {
		fake: scripted(
			callsTool("read_file", map[string]any{"path": "NOTES.txt"}),
			failsWith(500),
		),
		fallbackFake: func(t *testing.T) *fakeLLM {
			t.Helper()

			return newRoutedFakeLLM(t, func(req capturedRequest) turn {
				if req.historyCalled("read_file") && len(req.toolResults()) > 0 {
					return says("Announcement written via the fallback.")
				}

				return failsWith(500)
			})
		},
	},

	// A genuine 2–1 split: the style reviewer rejects, the other two approve
	// — the one tally where majority, unanimous (would fail the block), and
	// any (reject is listed first, would route to revise) all disagree, so
	// decide: majority is the rule actually exercised. Members are told
	// apart by their differentiated prompts; routed on content because they
	// run concurrently. A request whose last message is a tool result is a
	// member being told its vote landed.
	// A built-in profile supplies the persona and the tool grant, so the
	// pipeline names only a model. The reviewer answers straight from the
	// message rather than reading anything: what the example is about is the
	// profile resolving at all, not the tools it happens to carry.
	"agents-builtin": {
		fake: func(t *testing.T) *fakeLLM {
			t.Helper()

			return newFakeLLM(t, says("I found no correctness problems."))
		},
	},

	"agents-ensemble": {
		fake: func(t *testing.T) *fakeLLM {
			t.Helper()

			return newRoutedFakeLLM(t, func(req capturedRequest) turn {
				if len(req.Messages) > 0 && req.Messages[len(req.Messages)-1].Role == "tool" {
					return says("Voted.")
				}

				if req.userMessageContains("style") {
					return callsTool("verdict", map[string]any{"choice": "reject", "note": "naming is inconsistent"})
				}

				return callsTool("verdict", map[string]any{"choice": "approve", "note": "correct"})
			})
		},
		check: func(t *testing.T, _, path string) {
			t.Helper()

			nodes := storeNodes(t, path)
			findNode(t, nodes, "task", "publish")

			for _, node := range nodes {
				if node.Resource == "revise" {
					t.Errorf("revise ran, but the approve majority should have routed past it")
				}
			}
		},
	},

	// One transient 500, absorbed by the agent default of attempts: 3 — the
	// retry re-sends the failing request, and the conversation carries on.
	"attempts-transient": {
		fake: scripted(
			failsWith(500),
			says("Release looks good."),
		),
	},

	// A provider that only ever 500s: with attempts: 1 the single request
	// fails, the step classifies errored, and on_error is what fires — the
	// doc corpus's one genuine errored trigger now that an expired timeout:
	// classifies as failed.
	"attempts-provider-error": {
		fake: scripted(
			failsWith(500),
		),
	},

	// The task fails because patched.txt is missing; the fix agent writes it
	// into the task's own working directory, and the re-run passes.
	"attempts-fix": {
		fake: scripted(
			callsTool("write_file", map[string]any{"path": "patched.txt", "content": "ok\n"}),
			says("Created the missing file."),
		),
	},

	// A tool that hangs, bounded by its own timeout: rather than the step's.
	// The model calls it, is handed the expiry as ordinary tool-result data
	// on its next turn, and answers on the strength of what it could not
	// learn — which is the whole point of reporting the deadline instead of
	// killing the step.
	"internals-tool-timeout": {
		fake: scripted(
			callsTool("await_rollout", map[string]any{"service": "widgetd"}),
			says("The log tailer timed out, so the rollout status is unknown."),
		),
	},

	"attempts-agent-timeout": {
		fake: scripted(
			says("No safety issues found."),
		),
	},

	// Two steps of one agent, each answering once: what the block is showing
	// is that neither had to restate the entry's timeout:/attempts:/max_turns:.
	"attempts-agent-dials": {
		fake: scripted(
			says("Looks correct."),
			says("No injection paths."),
		),
	},

	// The uncapped agent answers on its first turn. The dials being 0 is the
	// point of the block; that a conversation with no ceiling still ENDS when
	// the model is done is the point of running it.
	"attempts-no-limits": {
		fake: scripted(
			says("migration complete"),
		),
	},

	// The first cell reports spending double the block's budget, so cells two
	// and three are never admitted — the script has exactly one turn, and a
	// second request would fail the test by exhausting it.
	"control-across-budget": {
		fake: scripted(
			says("api boundaries look fine").spending(2000),
		),
	},
}

// rememberedLine is the line of a recall preload that mentions want, or
// nothing — what a routed fake echoes so an answer depends on memory having
// actually arrived.
func rememberedLine(results []string, want string) string {
	for _, result := range results {
		var payload struct {
			Content string `json:"content"`
		}

		if json.Unmarshal([]byte(result), &payload) != nil {
			continue
		}

		for line := range strings.SplitSeq(payload.Content, "\n") {
			if strings.Contains(line, want) {
				return line
			}
		}
	}

	return ""
}
