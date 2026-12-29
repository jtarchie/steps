package e2e

// Tags looked up with a login, and by what runs outside any run: a probe, an export's call, a listing (#404).

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"

	"github.com/jtarchie/steps/internal/cli"
	"github.com/jtarchie/steps/internal/pipeline"
	"github.com/jtarchie/steps/internal/testdocker"
)

func askRegistry(ctx context.Context) context.Context {
	return pipeline.WithImageResolver(ctx, pipeline.RegistryImageResolver{})
}

// TestEndToEndAPrivateTypesTagIsCheckedWithItsLogin: an anonymous check of a private tag is always refused, which left the type on whatever its tag first pulled.
func TestEndToEndAPrivateTypesTagIsCheckedWithItsLogin(t *testing.T) {
	requireDockerE2E(t)
	t.Setenv("PRIVATE_TYPE_PASSWORD", testdocker.RegistryPassword)
	t.Setenv("DOCKER_CONFIG", t.TempDir())

	login := &authn.Basic{Username: testdocker.RegistryUsername, Password: testdocker.RegistryPassword}
	repository := testdocker.Registry(t) + "/private/type-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	pushMarkedAs(t, repository+":v1", "one", login)

	path := writePipeline(t, t.TempDir(), `
resource_types:
- name: private-type
  image: `+repository+`:v1
  image_login: {username: `+testdocker.RegistryUsername+`, password_env: PRIVATE_TYPE_PASSWORD}
  config:
    check: echo '[{"n":"1"}]'
    in: cat /marker > said
resources:
- {name: thing, type: private-type, source: {}}
jobs:
- name: build
  plan:
  - get: thing
  - task: show
    inputs: [thing]
    run: cat thing/said
`)

	out := captureStdout(t, func() { runAskingRegistry(t, path) })
	if !strings.Contains(out, "one") {
		t.Fatalf("first run printed %q, want what the private type fetched", out)
	}

	pushMarkedAs(t, repository+":v1", "two", login)

	out = captureStdout(t, func() { runAskingRegistry(t, path) })
	if !strings.Contains(out, "two") {
		t.Errorf("second run printed %q, want the private type run in the image its tag moved to", out)
	}
}

// movedTag is a tag the docker daemon holds at "one" and the registry has since moved to "two".
func movedTag(t *testing.T, name string) string {
	t.Helper()

	image := testdocker.OpenRegistry(t) + "/" + name + "/busybox-" + strconv.FormatInt(time.Now().UnixNano(), 36) + ":v1"
	pushMarked(t, image, "one")

	out := captureStdout(t, func() {
		mustRun(t, "run", writePipeline(t, t.TempDir(), "jobs:\n- name: hold\n  plan:\n  - task: hold\n    image: "+image+"\n    run: cat /marker\n"), "--job", "hold")
	})
	if !strings.Contains(out, "one") {
		t.Fatalf("the daemon was to hold the first image, but the run printed %q", out)
	}

	pushMarked(t, image, "two")

	return image
}

// markedServer is a stdio server in image offering release, which answers with the image's marker, and a tool named after it.
func markedServer(image string) string {
	script := strings.ReplaceAll(shellMCPServer, "/etc/alpine-release", "/marker")
	script = strings.Replace(script, `"tools":[`, `"tools":[{"name":"image_'"$(cat /marker)"'","description":"m","inputSchema":{"type":"object"}},`, 1)

	return "\nmcp_servers:\n- name: boxed\n  image: " + image + "\n  command: sh\n  args:\n    - -c\n    - |" + script
}

// TestEndToEndAnMCPServerReachedOutsideARunRunsTheImageItsTagNames: mcp tools and validate --live look the tag up, so what they report is the server a run would reach.
func TestEndToEndAnMCPServerReachedOutsideARunRunsTheImageItsTagNames(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)

	fake := newFakeLLM(t, says("ok"))

	path := writePipeline(t, t.TempDir(), markedServer(movedTag(t, "probe"))+`
agents:
- name: asker
  source: {model: openai/test-model, endpoint: "`+fake.URL+`/v1/", api_key_env: STEPS_TEST_AGENT_API_KEY}
  tools: [{mcp: boxed, tool: image_two}]
jobs:
- name: build
  plan:
  - agent: asker
    inputs: []
    messages: [hello]
`)

	for name, args := range map[string][]string{
		"mcp tools":       {"mcp", "tools", path, "boxed"},
		"validate --live": {"validate", "--live", path},
	} {
		var out bytes.Buffer

		err := cli.RunContext(askRegistry(t.Context()), cli.Streams{Out: &out, Err: &out}, args)
		if err != nil {
			t.Errorf("steps %s = %v, want the server run in the image its tag names now:\n%s", name, err, out.String())
		}

		if name == "mcp tools" && !strings.Contains(out.String(), "image_two") {
			t.Errorf("steps mcp tools printed %q, want the tools of the image the tag names now", out.String())
		}
	}
}

// TestEndToEndAnExportRunsTheImagesItsTagsName: a served call's own command, and the server another of its tools reaches, both run the digest the tag names now.
func TestEndToEndAnExportRunsTheImagesItsTagsName(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)

	image := movedTag(t, "export")
	dir := t.TempDir()
	path := filepath.Join(dir, "ops.yml")
	writePipelineFile(t, path, "defaults: {preflight: {disabled: true}}\n"+markedServer(image)+`
mcp_exports:
- name: shell
  access: "true"
  image: `+image+`
  tools:
  - {name: marker, description: The image's marker, run: cat /marker}
  - {mcp: boxed, tool: release}
jobs:
- name: build
  plan:
  - {task: say, run: echo hi}
`)

	web := startWebIn(t, askRegistry, "--db", filepath.Join(dir, "daemon.db"), "--local-user", "alex:"+hashed(t, "a"))
	t.Cleanup(func() { web.stopIfRunning(t) })

	mustRun(t, "pipeline", "set", "-p", "ops", "-c", path, "-n", "--target", authTarget(web.addr, "alex", "a"))

	session := servedPipeline{addr: web.addr, dir: dir}.connect(t, "shell")

	var ran struct {
		Stdout string `json:"stdout"`
	}

	_ = json.Unmarshal([]byte(textOf(callTool(t, session, "marker", nil))), &ran)

	if ran.Stdout != "two" {
		t.Errorf("the export's command read %q, want the marker of the image its tag names now", ran.Stdout)
	}

	if got := textOf(callTool(t, session, "boxed__release", nil)); !strings.Contains(got, "alpine two") {
		t.Errorf("the exported server answered %q, want it run in the image its tag names now", got)
	}
}

// TestEndToEndResourcesListNamesTheImageATypeRuns: the listing shows the digest a type's tag last named, in the form that pins it.
func TestEndToEndResourcesListNamesTheImageATypeRuns(t *testing.T) {
	t.Parallel()
	dockerSlot(t)
	requireDockerE2E(t)

	image := testdocker.OpenRegistry(t) + "/listed/busybox-" + strconv.FormatInt(time.Now().UnixNano(), 36) + ":v1"
	digest := pushMarked(t, image, "one")

	path := writePipeline(t, t.TempDir(), `
resource_types:
- name: marked
  image: `+image+`
  config: {check: "echo '[{\"n\":\"1\"}]'"}
- name: plain
  config: {check: "echo '[{\"n\":\"2\"}]'"}
resources:
- {name: src, type: marked, source: {}}
- {name: host, type: plain, source: {}}
jobs:
- name: build
  plan:
  - {get: src, trigger: true}
  - {get: host}
`)

	served := startWebForIn(t, askRegistry, path, "--interval", "200ms")
	defer served.stopIfRunning(t)

	name := cli.PipelineName(path)
	settle(t, served.state, name, "src")

	out := captureStdout(t, func() { mustRun(t, "resources", "-p", name, "--target", "http://"+served.addr) })

	rows := map[string][]string{}
	for line := range strings.Lines(out) {
		fields := strings.Fields(line)
		rows[fields[0]] = fields[1:]
	}

	if got := strings.Join(rows["src"], " "); got != `marked ok {"n":"1"} `+image+"@"+digest {
		t.Errorf("src's row = %q, want its type, state, version and the image@digest its type runs", got)
	}

	page := func(resource string) string {
		_, body := httpGet(t, "http://"+served.addr+"/p/"+name+"/resources/"+resource)
		_, meta, _ := strings.Cut(body, `id="resource-meta"`)
		meta, _, _ = strings.Cut(meta, "</div>")

		return meta
	}

	if got := page("src"); !strings.Contains(got, "runs in <code>"+image+"@"+digest+"</code>") {
		t.Errorf("src's page says %q, want the image@digest its type runs", got)
	}

	if got := page("host"); strings.Contains(got, "runs in") {
		t.Errorf("host's page says %q, want no image for a type that runs on none", got)
	}

	if got := rows["host"]; len(got) == 0 || got[len(got)-1] != "-" {
		t.Errorf("host's row = %q, want no image for a type that runs on none", got)
	}
}
