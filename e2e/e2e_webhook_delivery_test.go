package e2e

// type: webhook — a delivery that reaches the daemon IS a version, and the job it triggers reads the payload.

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/cli"
	"github.com/jtarchie/steps/internal/store"
)

const githubSecret = "It's a Secret to Everybody"

// deliveryPipeline publishes what its build fetched into out whole, by one rename: a test that waits for a file there then reads all three, where a cp watched mid-copy handed one back empty.
func deliveryPipeline(out string) string {
	return `
resources:
- name: push
  type: webhook
  source:
    provider: github
    secret_env: STEPS_TEST_GITHUB_SECRET
jobs:
- name: build
  plan:
  - get: push
    trigger: true
  - task: build
    inputs: [push]
    run: |
      mkdir -p ` + out + `.tmp
      cp push/body push/version.json push/headers.json ` + out + `.tmp/
      mv ` + out + `.tmp ` + out + `
`
}

// githubDelivery is what GitHub sends: the body signed with the shared secret in X-Hub-Signature-256, the event and a delivery id in headers of their own.
func githubDelivery(secret, event, id string, body []byte) http.Header {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)

	return http.Header{
		"Content-Type":        {"application/json"},
		"X-GitHub-Event":      {event},
		"X-GitHub-Delivery":   {id},
		"X-Hub-Signature-256": {"sha256=" + hex.EncodeToString(mac.Sum(nil))},
	}
}

// postEmpty POSTs nothing, the way a UI control or a sender with no body does, and returns the status.
func postEmpty(t *testing.T, url string) int {
	t.Helper()

	return postDelivery(t, url, http.Header{}, nil)
}

// postDelivery sends one webhook delivery and returns its status; keep-alives off and the body drained, because a pooled connection is one http.Server.Shutdown waits its whole grace period for.
func postDelivery(t *testing.T, url string, header http.Header, body []byte) int {
	t.Helper()

	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}

	req.Header = header

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}

	defer func() { _ = resp.Body.Close() }()

	_, _ = io.Copy(io.Discard, resp.Body)

	return resp.StatusCode
}

func TestWebhookDeliveryIsTheVersionTheJobBuilds(t *testing.T) {
	t.Setenv("STEPS_TEST_GITHUB_SECRET", githubSecret)

	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	path := writePipeline(t, dir, deliveryPipeline(out))

	served := startWebFor(t, path, "--interval", "1h")
	defer served.stop(t)

	body := []byte(`{"ref":"refs/heads/main","after":"6113728f27ae82c7b1a177c8d03f9e96e0adf246"}`)
	url := fmt.Sprintf("http://%s/p/%s/hooks/push", served.addr, cli.PipelineName(path))

	status := postDelivery(t, url, githubDelivery(githubSecret, "push", "72d3162e-cc78-11e3-81ab-4c9367dc0958", body), body)
	if status != http.StatusOK {
		t.Fatalf("delivery answered %d, want 200", status)
	}

	waitForFile(t, filepath.Join(out, "headers.json"))

	if got := readFileString(t, filepath.Join(out, "body")); got != string(body) {
		t.Errorf("push/body = %s, want the delivery's body byte for byte", got)
	}

	var version map[string]string

	err := json.Unmarshal([]byte(readFileString(t, filepath.Join(out, "version.json"))), &version)
	if err != nil {
		t.Fatalf("version.json: %v", err)
	}

	if version["id"] != "72d3162e-cc78-11e3-81ab-4c9367dc0958" || version["event"] != "push" {
		t.Errorf("version = %v, want the delivery id and event", version)
	}

	headers := readFileString(t, filepath.Join(out, "headers.json"))
	if strings.Contains(headers, "x-hub-signature-256") || !strings.Contains(headers, "x-github-event") {
		t.Errorf("headers.json = %s, want the event header kept and the signature stripped", headers)
	}
}

// TestWebhookDeliveryWorksUnderReadOnly: --read-only withholds the browser's controls, not a sender's signed delivery — a read-only box that could not be notified is most of what a read-only build box is for.
// Linear signs when it sent a delivery inside the body it signs, and nothing else about one is fresh: a captured delivery read without that check is good forever, under any delivery id.
func TestALinearDeliveryIsRefusedOnceItsSignedTimeIsStale(t *testing.T) {
	t.Setenv("STEPS_TEST_GITHUB_SECRET", githubSecret)

	dir := t.TempDir()
	path := writePipeline(t, dir, strings.Replace(deliveryPipeline(filepath.Join(dir, "out")), "provider: github", "provider: linear", 1))

	served := startWebFor(t, path, "--interval", "1h")
	defer served.stop(t)

	url := fmt.Sprintf("http://%s/p/%s/hooks/push", served.addr, cli.PipelineName(path))

	deliver := func(sent time.Time, id string) int {
		body := fmt.Appendf(nil, `{"action":"create","type":"Issue","webhookTimestamp":%d}`, sent.UnixMilli())

		mac := hmac.New(sha256.New, []byte(githubSecret))
		mac.Write(body)

		return postDelivery(t, url, http.Header{"Linear-Event": {"Issue"}, "Linear-Delivery": {id}, "Linear-Signature": {hex.EncodeToString(mac.Sum(nil))}}, body)
	}

	if status := deliver(time.Now(), "fresh"); status != http.StatusOK {
		t.Fatalf("a delivery sent now answered %d, want 200", status)
	}

	if status := deliver(time.Now().Add(-time.Hour), "replayed"); status != http.StatusUnauthorized {
		t.Errorf("a correctly signed delivery sent an hour ago answered %d, want 401", status)
	}
}

func TestWebhookDeliveryWorksUnderReadOnly(t *testing.T) {
	t.Setenv("STEPS_TEST_GITHUB_SECRET", githubSecret)

	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	path := writePipeline(t, dir, deliveryPipeline(out))

	served := startWebFor(t, path, "--read-only", "--interval", "1h")
	defer served.stop(t)

	name := cli.PipelineName(path)

	trigger := fmt.Sprintf("http://%s/p/%s/jobs/build/trigger", served.addr, name)
	if status := postEmpty(t, trigger); status != http.StatusForbidden {
		t.Errorf("the UI trigger answered %d under --read-only, want 403", status)
	}

	body := []byte(`{}`)
	url := fmt.Sprintf("http://%s/p/%s/hooks/push", served.addr, name)

	if status := postDelivery(t, url, githubDelivery("wrong", "push", "d1", body), body); status != http.StatusUnauthorized {
		t.Errorf("a bad signature answered %d under --read-only, want 401", status)
	}

	// An Origin a sender chose, which the UI's same-origin check would refuse: a delivery is authenticated by its signature instead.
	signedDelivery := githubDelivery(githubSecret, "push", "d1", body)
	signedDelivery.Set("Origin", "https://sender.example")

	if status := postDelivery(t, url, signedDelivery, body); status != http.StatusOK {
		t.Fatalf("delivery answered %d under --read-only, want 200", status)
	}

	waitForFile(t, filepath.Join(out, "headers.json"))
}

// TestWebhookExpressionsAreThePipelines: filter: keeps only what the pipeline cares about, id: makes the same commit one version however many deliveries carry it, and version: puts what matters where the UI shows it.
func TestWebhookExpressionsAreThePipelines(t *testing.T) {
	t.Setenv("STEPS_TEST_GITHUB_SECRET", githubSecret)

	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	path := writePipeline(t, dir, `
resources:
- name: push
  type: webhook
  source:
    provider: github
    secret_env: STEPS_TEST_GITHUB_SECRET
    filter: 'event == "push" && payload.ref == "refs/heads/main"'
    id: 'payload.after'
    version:
      branch: 'trimPrefix(payload.ref, "refs/heads/")'
jobs:
- name: build
  plan:
  - get: push
    trigger: true
  - task: build
    inputs: [push]
    run: |
      mkdir -p `+out+`
      cp push/version.json `+out+`/
`)

	served := startWebFor(t, path, "--interval", "1h")
	defer served.stop(t)

	name := cli.PipelineName(path)
	url := fmt.Sprintf("http://%s/p/%s/hooks/push", served.addr, name)

	deliveries := []struct {
		event, id, body string
	}{
		{"ping", "d1", `{"zen":"Keep it logically awesome."}`},
		{"push", "d2", `{"ref":"refs/heads/feature","after":"bbb"}`},
		{"push", "d3", `{"ref":"refs/heads/main","after":"aaa"}`},
		{"push", "d4", `{"ref":"refs/heads/main","after":"aaa"}`},
	}

	for _, d := range deliveries {
		body := []byte(d.body)
		if status := postDelivery(t, url, githubDelivery(githubSecret, d.event, d.id, body), body); status != http.StatusOK {
			t.Fatalf("delivery %s answered %d, want 200: a filtered delivery and a repeat are both the sender doing nothing wrong", d.id, status)
		}
	}

	st := waitForStore(t, served.state, name)
	defer func() { _ = st.Close() }()

	versions, err := st.ResourceVersionsJSON(t.Context(), "push")
	if err != nil {
		t.Fatal(err)
	}

	want := store.VersionKey(`{"branch":"main","id":"aaa"}`)
	if len(versions) != 1 || versions[0] != want {
		t.Errorf("versions = %v, want only %s: the ping and the feature push filtered out, the second delivery of aaa the same version", versions, want)
	}

	waitForFile(t, filepath.Join(out, "version.json"))
}

// TestRunDeliversACapturedRequest: a local command has no daemon to POST to, so --deliver hands it a captured request — through the pipeline's own filter:, id: and version:, with only the signature skipped, which is where a pipeline's mistakes live.
// source.id is the pipeline saying what makes two deliveries one. GitHub signs the body and not the header naming the event, so with the event in the version one captured body was a new version, and a new build, under every event name somebody cared to send it with.
func TestAnIDFromTheSignedBodyIsTheWholeVersion(t *testing.T) {
	t.Setenv("STEPS_TEST_GITHUB_SECRET", githubSecret)

	dir := t.TempDir()
	path := writePipeline(t, dir, strings.Replace(deliveryPipeline(filepath.Join(dir, "out")), "secret_env:", "id: payload.after\n    secret_env:", 1))

	served := startWebFor(t, path, "--interval", "1h")
	defer served.stop(t)

	name := cli.PipelineName(path)
	url := fmt.Sprintf("http://%s/p/%s/hooks/push", served.addr, name)
	body := []byte(`{"ref":"refs/heads/main","after":"aaa"}`)

	for i, event := range []string{"push", "pull_request", "relabelled", "push"} {
		if status := postDelivery(t, url, githubDelivery(githubSecret, event, fmt.Sprintf("d%d", i), body), body); status != http.StatusOK {
			t.Fatalf("delivery as %q answered %d, want 200", event, status)
		}
	}

	st := waitForStore(t, served.state, name)
	defer func() { _ = st.Close() }()

	versions, err := st.ResourceVersionsJSON(t.Context(), "push")
	if err != nil {
		t.Fatal(err)
	}

	if want := store.VersionKey(`{"id":"aaa"}`); len(versions) != 1 || versions[0] != want {
		t.Errorf("versions = %v, want only %s: one signed body is one version whatever its unsigned event header says", versions, want)
	}
}

func TestRunDeliversACapturedRequest(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	path := writePipeline(t, dir, `
resources:
- name: push
  type: webhook
  source:
    provider: github
    secret_env: STEPS_TEST_UNSET_SECRET
    filter: 'event == "push"'
    version:
      sha: 'payload.after'
jobs:
- name: build
  plan:
  - get: push
  - task: build
    inputs: [push]
    run: |
      mkdir -p `+out+`
      cp push/body push/version.json `+out+`/
`)

	captured := filepath.Join(dir, "push.http")
	writeCaptured(t, captured, "POST /p/app/hooks/push HTTP/1.1\nX-GitHub-Event: push\nX-GitHub-Delivery: d1\nContent-Type: application/json\n\n{\"after\":\"aaa\"}\n")

	err := stepsRun(t, []string{"run", path, "--deliver", "push=" + captured})
	if err != nil {
		t.Fatalf("steps run --deliver: %v", err)
	}

	if got := readFileString(t, filepath.Join(out, "version.json")); got != `{"event":"push","id":"d1","sha":"aaa"}` {
		t.Errorf("version.json = %s, want the delivery projected by the pipeline's own expressions", got)
	}

	if got := readFileString(t, filepath.Join(out, "body")); got != "{\"after\":\"aaa\"}\n" {
		t.Errorf("body = %q, want everything after the blank line", got)
	}

	ping := filepath.Join(dir, "ping.http")
	writeCaptured(t, ping, "POST / HTTP/1.1\nX-GitHub-Event: ping\nX-GitHub-Delivery: d2\n\n{}")

	err = stepsRun(t, []string{"run", path, "--deliver", "push=" + ping})
	if err == nil || !strings.Contains(err.Error(), "filter") {
		t.Errorf("err = %v, want the filtered delivery named rather than the last version silently rebuilt", err)
	}
}

func writeCaptured(t *testing.T, path, request string) {
	t.Helper()

	err := os.WriteFile(path, []byte(request), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

// TestWebhookDeliveryWhilePausedBuildsOnUnpause: a paused pipeline records the delivery and queues nothing, and unpausing builds it — answering 200 and dropping it would be a loss the sender could never redeliver, since it believes it succeeded.
func TestWebhookDeliveryWhilePausedBuildsOnUnpause(t *testing.T) {
	t.Setenv("STEPS_TEST_GITHUB_SECRET", githubSecret)

	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	path := writePipeline(t, dir, deliveryPipeline(out))

	served := startWebFor(t, path, "--interval", "100ms")
	defer served.stop(t)

	name := cli.PipelineName(path)
	served.pipeline(t, "pause", "-p", name)

	body := []byte(`{}`)
	url := fmt.Sprintf("http://%s/p/%s/hooks/push", served.addr, name)

	if status := postDelivery(t, url, githubDelivery(githubSecret, "push", "d1", body), body); status != http.StatusOK {
		t.Fatalf("delivery to a paused pipeline answered %d, want 200", status)
	}

	time.Sleep(drainIdleWindow)
	assertNoFile(t, filepath.Join(out, "version.json"))

	served.pipeline(t, "unpause", "-p", name)
	waitForFile(t, filepath.Join(out, "version.json"))
}

const vaultedHookSecret = "hook-value-from-the-vault-2e7b"

// The secret a delivery is verified against comes from the daemon's secret source: the variable is in no environment, a delivery signed with the vault's value builds, one signed with anything else is refused, and the value never reaches the database.
func TestWebhookSecretComesFromASecretSource(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	path := pipelinePath(t, dir)
	name := cli.PipelineName(path)

	writePipelineFile(t, path, `
resources:
- name: push
  type: webhook
  source:
    provider: github
    secret_env: STEPS_TEST_HOOK_ONLY_IN_VAULT
  secrets:
    STEPS_TEST_HOOK_ONLY_IN_VAULT: ((ci:hook_value))
jobs:
- name: build
  plan:
  - get: push
    trigger: true
  - task: build
    inputs: [push]
    run: |
      mkdir -p `+out+`.tmp
      cp push/body `+out+`.tmp/
      mv `+out+`.tmp `+out+`
`)

	served := secretDaemon(t, dir, map[string]string{name + "/hook_value": vaultedHookSecret + "\n"}, "--interval", "1h")
	defer served.stopIfRunning(t)

	err := stepsRun(t, []string{"pipeline", "set", "-p", name, "-c", path, "-n", "--target", authTarget(served.addr, "ops", "pw")})
	if err != nil {
		t.Fatalf("pipeline set: %v", err)
	}

	body := []byte(`{"ref":"refs/heads/main"}`)
	url := fmt.Sprintf("http://%s/p/%s/hooks/push", served.addr, name)

	if status := postDelivery(t, url, githubDelivery("not the vault's value", "push", "d-wrong", body), body); status != http.StatusUnauthorized {
		t.Errorf("a delivery signed with another secret answered %d, want 401", status)
	}

	if status := postDelivery(t, url, githubDelivery(vaultedHookSecret, "push", "d-right", body), body); status != http.StatusOK {
		t.Fatalf("a delivery signed with the vault's value answered %d, want 200", status)
	}

	waitForFile(t, filepath.Join(out, "body"))

	served.stop(t)

	assertNotInDatabase(t, served.state, vaultedHookSecret)
}

// A webhook's secrets: holds the key secret_env names and nothing else, since a delivery runs no command to read another.
func TestAWebhookRefusesASecretNothingWouldRead(t *testing.T) {
	t.Parallel()

	path := pipelinePath(t, t.TempDir())
	writePipelineFile(t, path, `
resources:
- name: push
  type: webhook
  source: { provider: github, secret_env: HOOK }
  secrets: { OTHER: ((ci:x)) }
jobs:
- name: build
  plan:
  - get: push
    trigger: true
`)

	printed, err := runAndCapture(t, "validate", "--syntax-only", path)
	if err == nil || !strings.Contains(printed, "nothing would read OTHER") {
		t.Errorf("validate = %v, want the stray key refused\n%s", err, printed)
	}
}

// A JSON number decoded as float64 holds 53 bits: issue 9007199254740993 read as 9007199254740992, one version, and the second issue's delivery dropped as a redelivery of the first.
func TestWebhookIDsPastFloatPrecisionAreTwoVersions(t *testing.T) {
	t.Setenv("STEPS_TEST_GITHUB_SECRET", githubSecret)

	dir := t.TempDir()
	path := writePipeline(t, dir, strings.Replace(deliveryPipeline(filepath.Join(dir, "out")), "secret_env:", "filter: 'payload.issue.id > 1'\n    id: payload.issue.id\n    secret_env:", 1))

	served := startWebFor(t, path, "--interval", "1h")
	defer served.stop(t)

	name := cli.PipelineName(path)
	url := fmt.Sprintf("http://%s/p/%s/hooks/push", served.addr, name)

	for i, id := range []string{"9007199254740993", "9007199254740992"} {
		body := []byte(`{"issue":{"id":` + id + `}}`)
		if status := postDelivery(t, url, githubDelivery(githubSecret, "issues", fmt.Sprintf("d%d", i), body), body); status != http.StatusOK {
			t.Fatalf("delivery of issue %s answered %d, want 200", id, status)
		}
	}

	st := waitForStore(t, served.state, name)
	defer func() { _ = st.Close() }()

	versions, err := st.ResourceVersionsJSON(t.Context(), "push")
	if err != nil {
		t.Fatal(err)
	}

	want := []store.VersionKey{`{"id":"9007199254740993"}`, `{"id":"9007199254740992"}`}
	if len(versions) != 2 || !slices.Contains(versions, want[0]) || !slices.Contains(versions, want[1]) {
		t.Errorf("versions = %v, want both %v: two issues are two versions however many digits their ids carry", versions, want)
	}
}
