package cli

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// A warm floor (#317) from the --worker URL through the daemon, the registry, the real SDK and EC2's wire format, then changed over HTTP by the command an operator's cron runs; not t.Parallel() because the SDK reads its endpoint and credentials from the environment.
func TestAWarmFloorIsLaunchedAtStartChangedByTheCommandAndGivenBackOnClose(t *testing.T) {
	fake := &fleetEC2{}

	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)

	t.Setenv("AWS_ENDPOINT_URL_EC2", server.URL)
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDEXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "fake")
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "none"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "none"))

	held := poolDaemon(t, State(filepath.Join(t.TempDir(), "steps.db")), map[string]string{
		"box": "aws://launch/lt-0aaa4567890abcde?exclusive&max=3&min=2",
	})
	held.server.SetManager(held)

	daemon := httptest.NewServer(held.server.Handler())
	t.Cleanup(daemon.Close)

	err := held.load(t.Context())
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	waitForEC2(t, fake, "two warm machines launched with nobody asking", func() bool { return len(fake.live()) == 2 })

	if unstamped := fake.unstamped(); len(unstamped) != 0 {
		t.Errorf("launched %v without the daemon's steps-owner tag, so a restart's sweep would never find them", unstamped)
	}

	floor := func(n string) (string, error) { return workersFloor(daemon.URL, "box", n) }

	assertFloorRefusals(t, daemon.URL)

	said, err := floor("0")
	if err != nil {
		t.Fatalf("workers floor box 0: %v (%q)", err, said)
	}

	if !strings.Contains(said, "box") || !strings.Contains(said, "0") {
		t.Errorf("the command said %q, want the tag and the new floor", said)
	}

	waitForEC2(t, fake, "both warm machines terminated once the floor went to 0", func() bool { return len(fake.live()) == 0 })

	_, err = floor("1")
	if err != nil {
		t.Fatalf("workers floor box 1: %v", err)
	}

	waitForEC2(t, fake, "one machine launched for the raised floor", func() bool { return len(fake.live()) == 1 })

	held.Close()

	if live := fake.live(); len(live) != 0 {
		t.Errorf("%v still running after the daemon closed", live)
	}

	if launched := fake.launches(); launched != 3 {
		t.Errorf("%d launches, want two at start and one for the raised floor", launched)
	}
}

func workersFloor(target, tag, n string) (string, error) {
	var out bytes.Buffer

	err := RunWith(Streams{In: strings.NewReader(""), Out: &out, Err: &out}, []string{"workers", "floor", tag, n, "--target", target})

	return out.String(), err
}

func assertFloorRefusals(t *testing.T, target string) {
	t.Helper()

	said, err := workersFloor(target, "box", "4")
	if err == nil || !strings.Contains(err.Error(), "max") {
		t.Errorf("a floor above ?max= = %v (%q), want it refused naming max", err, said)
	}

	_, err = workersFloor(target, "nosuch", "1")
	if err == nil || strings.Count(err.Error(), "no worker is mapped") != 1 || !strings.Contains(err.Error(), "nosuch") {
		t.Errorf("a floor on an unmapped tag = %v, want it refused once, naming the tag", err)
	}
}

func waitForEC2(t *testing.T, fake *fleetEC2, what string, done func() bool) {
	t.Helper()

	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if done() {
			return
		}
	}

	t.Fatalf("%s: never happened; running %v", what, fake.live())
}

// fleetEC2 launches an instance per CreateFleet, reports each running until it is terminated, and remembers whether the launch carried a steps-owner tag.
type fleetEC2 struct {
	mu       sync.Mutex
	running  []string
	stamped  map[string]bool
	launched int
}

func (e *fleetEC2) live() []string {
	e.mu.Lock()
	defer e.mu.Unlock()

	return slices.Clone(e.running)
}

func (e *fleetEC2) launches() int {
	e.mu.Lock()
	defer e.mu.Unlock()

	return e.launched
}

func (e *fleetEC2) unstamped() []string {
	e.mu.Lock()
	defer e.mu.Unlock()

	var missing []string

	for id, stamped := range e.stamped {
		if !stamped {
			missing = append(missing, id)
		}
	}

	return missing
}

func (e *fleetEC2) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	err := r.ParseForm()
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)

		return
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	switch r.Form.Get("Action") {
	case "CreateFleet":
		_, _ = io.WriteString(w, e.launch(r.Form))
	case "TerminateInstances":
		e.running = slices.DeleteFunc(e.running, func(id string) bool { return id == r.Form.Get("InstanceId.1") })

		_, _ = io.WriteString(w, "<TerminateInstancesResponse><requestId>r</requestId></TerminateInstancesResponse>")
	case "DescribeInstances":
		_, _ = io.WriteString(w, e.describe(r.Form.Get("InstanceId.1")))
	default:
		_, _ = io.WriteString(w, "<Response><requestId>r</requestId><return>true</return></Response>")
	}
}

// launch is one CreateFleet; the caller holds e.mu.
func (e *fleetEC2) launch(form url.Values) string {
	e.launched++
	id := fmt.Sprintf("i-0000000000000%04d", e.launched)
	e.running = append(e.running, id)

	if e.stamped == nil {
		e.stamped = map[string]bool{}
	}

	for key, values := range form {
		if strings.HasSuffix(key, ".Key") && slices.Contains(values, "steps-owner") {
			e.stamped[id] = true
		}
	}

	if !e.stamped[id] {
		e.stamped[id] = false
	}

	return "<CreateFleetResponse><requestId>r</requestId><fleetId>fleet-1</fleetId><fleetInstanceSet><item><instanceIds><item>" + id +
		"</item></instanceIds><lifecycle>on-demand</lifecycle></item></fleetInstanceSet></CreateFleetResponse>"
}

// describe answers every running instance, or the one asked for; the caller holds e.mu.
func (e *fleetEC2) describe(want string) string {
	var body strings.Builder

	body.WriteString("<DescribeInstancesResponse><requestId>r</requestId><reservationSet><item><instancesSet>")

	for _, id := range e.running {
		if want != "" && want != id {
			continue
		}

		body.WriteString("<item><instanceId>" + id + "</instanceId><instanceState><code>16</code><name>running</name></instanceState></item>")
	}

	body.WriteString("</instancesSet></item></reservationSet></DescribeInstancesResponse>")

	return body.String()
}
