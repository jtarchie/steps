package venue

// fly:// against a fake of Fly's two APIs and the repo's test sshd, set up as Fly's own ssh server behaves: it admits only a certificate the fake's authority signed, refuses unix-socket forwards, and offers a new host key on every boot.

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/jtarchie/steps/internal/shell"
	"github.com/jtarchie/steps/internal/testsshd"
	"github.com/jtarchie/steps/internal/venue/flydial"
)

type fakeFlyApp struct {
	org, network string
	volumes      []map[string]any
	machine      *flyMachineInfo
	sshd         *testSSHD
	gets         int
}

type fakeFly struct {
	t  *testing.T
	mu sync.Mutex

	authority ssh.Signer
	apps      map[string]*fakeFlyApp
	deletes   []string
	certs     []map[string]any
	// startingPolls is how many GETs answer starting before the Machine is started.
	startingPolls int
	// state, when set, is what every GET reports in place of the boot sequence.
	state string
	// machineStatus fails POST …/machines with that HTTP status.
	machineStatus int
	// dockerSocket is where a Machine's loopback daemon port really leads.
	dockerSocket string
	// noBoot skips the sshd, for the tests that never dial.
	noBoot bool

	tunnels []flydial.Options
	// silent makes every dial through a tunnel opened so far fail, as a tunnel whose path died does.
	silent map[*fakeFlyTunnel]bool
	dialed []string
}

type fakeFlyTunnel struct {
	fake *fakeFly
	dead chan struct{}
	once sync.Once
}

func (f *fakeFlyTunnel) Dead() <-chan struct{} { return f.dead }

func (f *fakeFlyTunnel) Close() error {
	f.once.Do(func() { close(f.dead) })

	return nil
}

var errFakeTunnelSilent = errors.New("fake tunnel: no answer")

func (f *fakeFlyTunnel) DialContext(ctx context.Context, _, address string) (net.Conn, error) {
	f.fake.mu.Lock()

	f.fake.dialed = append(f.fake.dialed, address)
	silent := f.fake.silent[f]

	var sshd *testSSHD

	for _, app := range f.fake.apps {
		if app.machine != nil && net.JoinHostPort(app.machine.PrivateIP, "22") == address {
			sshd = app.sshd
		}
	}

	f.fake.mu.Unlock()

	if silent || sshd == nil {
		return nil, errFakeTunnelSilent
	}

	return (&net.Dialer{}).DialContext(ctx, "tcp", sshd.Addr()) //nolint:wrapcheck // a test double's dial
}

func newFakeFly(t *testing.T) *fakeFly {
	t.Helper()

	authority, _, _ := testsshd.GenerateKey(t)
	fake := &fakeFly{t: t, authority: authority, apps: map[string]*fakeFlyApp{}, silent: map[*fakeFlyTunnel]bool{}}
	server := httptest.NewServer(fake.handler())
	t.Cleanup(server.Close)

	shrinkAcquireWaits(t)

	t.Setenv("FLY_API_TOKEN", "fm2_test")
	t.Setenv("FLY_ACCESS_TOKEN", "")

	previousBase, previousGraphQL, previousOpen := flyBaseURL, flyGraphQLURL, flyOpenTunnel
	previousTimeout, previousPoll, previousDial := flyReadyTimeout, flyReadyPoll, flyDialTimeout
	flyBaseURL, flyGraphQLURL = server.URL+"/", server.URL+"/graphql"
	flyReadyTimeout, flyReadyPoll, flyDialTimeout = 5*time.Second, 20*time.Millisecond, 2*time.Second
	flyOpenTunnel = func(_ context.Context, opts flydial.Options) (flyTunnel, error) {
		fake.mu.Lock()
		defer fake.mu.Unlock()

		fake.tunnels = append(fake.tunnels, opts)

		return &fakeFlyTunnel{fake: fake, dead: make(chan struct{})}, nil
	}

	t.Cleanup(func() {
		flyBaseURL, flyGraphQLURL, flyOpenTunnel = previousBase, previousGraphQL, previousOpen
		flyReadyTimeout, flyReadyPoll, flyDialTimeout = previousTimeout, previousPoll, previousDial
	})

	return fake
}

func (f *fakeFly) handler() http.Handler {
	mux := http.NewServeMux()
	locked := func(handle func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			defer f.mu.Unlock()

			handle(w, r)
		}
	}

	mux.HandleFunc("POST /graphql", locked(f.graphql))
	mux.HandleFunc("GET /v1/apps", locked(f.listApps))
	mux.HandleFunc("POST /v1/apps", locked(f.createApp))
	mux.HandleFunc("DELETE /v1/apps/{app}", locked(f.deleteApp))
	mux.HandleFunc("POST /v1/apps/{app}/volumes", locked(f.createVolume))
	mux.HandleFunc("POST /v1/apps/{app}/machines", locked(f.createMachine))
	mux.HandleFunc("GET /v1/apps/{app}/machines", locked(f.listMachines))
	mux.HandleFunc("GET /v1/apps/{app}/machines/{id}", locked(f.getMachine))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "FlyV1 fm2_test" {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)

			return
		}

		mux.ServeHTTP(w, r)
	})
}

func (f *fakeFly) graphql(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Query     string `json:"query"`
		Variables struct {
			Slug  string         `json:"slug"`
			Input map[string]any `json:"input"`
		} `json:"variables"`
	}

	err := json.NewDecoder(r.Body).Decode(&body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)

		return
	}

	switch {
	case strings.Contains(body.Query, "organization("):
		if body.Variables.Slug == "ghost" {
			writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"organization": nil}})

			return
		}

		if body.Variables.Slug != "personal" && body.Variables.Slug != "acme-real" {
			writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"organization": nil}, "errors": []map[string]any{{"message": "Could not find Organization"}}})

			return
		}

		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"organization": map[string]any{"id": "org-id-1", "rawSlug": "acme-real"}}})
	case strings.Contains(body.Query, "issueCertificate"):
		f.certs = append(f.certs, body.Variables.Input)

		key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(body.Variables.Input["publicKey"].(string))) //nolint:forcetypeassert // the fake's own request shape
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)

			return
		}

		certificate := &ssh.Certificate{
			Key: key, CertType: ssh.UserCert, ValidPrincipals: []string{"root"},
			ValidAfter: uint64(time.Now().Add(-time.Minute).Unix()), ValidBefore: uint64(time.Now().Add(time.Hour).Unix()), //nolint:gosec // a test's clock
		}

		err = certificate.SignCert(strings.NewReader(strings.Repeat("r", 64)), f.authority)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)

			return
		}

		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"issueCertificate": map[string]any{"certificate": string(ssh.MarshalAuthorizedKey(certificate))}}})
	default:
		http.Error(w, `{"error":"unknown document"}`, http.StatusBadRequest)
	}
}

func (f *fakeFly) listApps(w http.ResponseWriter, r *http.Request) {
	apps := []map[string]any{}

	for name, app := range f.apps {
		if app.org == r.URL.Query().Get("org_slug") {
			apps = append(apps, map[string]any{"name": name})
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{"total_apps": len(apps), "apps": apps})
}

func (f *fakeFly) createApp(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name    string `json:"app_name"`
		Org     string `json:"org_slug"`
		Network string `json:"network"`
	}

	err := json.NewDecoder(r.Body).Decode(&body)
	if err != nil || body.Name == "" || body.Org != "acme-real" {
		http.Error(w, `{"error":"org not found"}`, http.StatusUnprocessableEntity)

		return
	}

	f.apps[body.Name] = &fakeFlyApp{org: body.Org, network: body.Network}
	writeJSON(w, http.StatusCreated, map[string]any{})
}

func (f *fakeFly) deleteApp(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("app")
	if _, ok := f.apps[name]; !ok {
		http.Error(w, `{"error":"app not found"}`, http.StatusNotFound)

		return
	}

	delete(f.apps, name)
	f.deletes = append(f.deletes, name)
	w.WriteHeader(http.StatusAccepted)
}

func (f *fakeFly) createVolume(w http.ResponseWriter, r *http.Request) {
	app, ok := f.apps[r.PathValue("app")]
	if !ok {
		http.Error(w, `{"error":"app not found"}`, http.StatusNotFound)

		return
	}

	var body map[string]any

	_ = json.NewDecoder(r.Body).Decode(&body)
	app.volumes = append(app.volumes, body)
	writeJSON(w, http.StatusOK, map[string]any{"id": "vol_1"})
}

func (f *fakeFly) createMachine(w http.ResponseWriter, r *http.Request) {
	app, ok := f.apps[r.PathValue("app")]
	if !ok {
		http.Error(w, `{"error":"app not found"}`, http.StatusNotFound)

		return
	}

	if f.machineStatus != 0 {
		http.Error(w, `{"error":"insufficient capacity"}`, f.machineStatus)

		return
	}

	var body struct {
		Region string    `json:"region"`
		Config flyConfig `json:"config"`
	}

	err := json.NewDecoder(r.Body).Decode(&body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)

		return
	}

	app.machine = &flyMachineInfo{
		ID: "mach1", State: "created", Region: body.Region, PrivateIP: "fdaa:0:1::" + strings.TrimPrefix(r.PathValue("app"), flyAppPrefix)[:4],
		Created: time.Now().UTC().Format(time.RFC3339), Config: &body.Config,
	}

	if !f.noBoot {
		app.sshd = f.boot() //nolint:contextcheck // the sshd lives as long as the test, not the request
	}

	writeJSON(w, http.StatusOK, app.machine)
}

// boot starts an sshd as Fly's: any host key, a login only by a certificate the authority signed, and TCP forwards but no socket ones.
func (f *fakeFly) boot() *testSSHD {
	hostSigner, hostPub, _ := testsshd.GenerateKey(f.t)
	checker := &ssh.CertChecker{IsUserAuthority: func(key ssh.PublicKey) bool {
		return string(key.Marshal()) == string(f.authority.PublicKey().Marshal())
	}}

	config := &ssh.ServerConfig{PublicKeyCallback: func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		if _, isCert := key.(*ssh.Certificate); !isCert || conn.User() != "root" {
			return nil, errors.New("only a certificate for root")
		}

		return checker.Authenticate(conn, key)
	}}
	config.AddHostKey(hostSigner)

	sshd := testsshd.NewWithConfig(f.t, config, hostPub)
	sshd.RefuseStreamLocal = true
	socket := f.dockerSocket
	sshd.TCPForward = func(ctx context.Context, address string) (net.Conn, error) {
		if address != flyDaemon || socket == "" {
			return nil, errors.New("nothing listens on " + address)
		}

		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}

	return sshd
}

func (f *fakeFly) listMachines(w http.ResponseWriter, r *http.Request) {
	app, ok := f.apps[r.PathValue("app")]
	if !ok {
		http.Error(w, `{"error":"app not found"}`, http.StatusNotFound)

		return
	}

	machines := []*flyMachineInfo{}
	if app.machine != nil {
		machines = append(machines, app.machine)
	}

	writeJSON(w, http.StatusOK, machines)
}

func (f *fakeFly) getMachine(w http.ResponseWriter, r *http.Request) {
	app, ok := f.apps[r.PathValue("app")]
	if !ok || app.machine == nil || app.machine.ID != r.PathValue("id") {
		http.Error(w, `{"error":"machine not found"}`, http.StatusNotFound)

		return
	}

	app.gets++

	switch {
	case f.state != "":
		app.machine.State = f.state
	case app.gets <= f.startingPolls:
		app.machine.State = "starting"
	default:
		app.machine.State = "started"
	}

	writeJSON(w, http.StatusOK, app.machine)
}

func (f *fakeFly) only(t *testing.T) (string, *fakeFlyApp) {
	t.Helper()

	f.mu.Lock()
	defer f.mu.Unlock()

	if len(f.apps) != 1 {
		t.Fatalf("%d apps exist, want one", len(f.apps))
	}

	for name, app := range f.apps {
		return name, app
	}

	return "", nil
}

func resolveFly(t *testing.T, mapping string) (*Leases, Worker) {
	t.Helper()

	worker, err := ParseWorker(mapping)
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	leases := NewRegistry("ownerid").Leases(map[string]Worker{"fly": worker})

	resolved, err := leases.Resolve(context.Background(), "fly")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	return leases, resolved
}

func runOnFly(t *testing.T, resolved Worker, line string) string {
	t.Helper()

	cwd := t.TempDir()
	mustWrite(t, filepath.Join(cwd, "data", "seed.txt"), "seed\n")
	mustMkdir(t, filepath.Join(cwd, "out"))

	runner := newRunnerOn(t, resolved, shell.RunnerSpec{Cwd: cwd, Image: "alpine:3", Fetch: []string{"out"}})

	err := shell.Run(context.Background(), runner, line)
	if err != nil {
		t.Fatalf("Run on a fly:// worker: %v", err)
	}

	_ = runner.Close()

	return mustRead(t, filepath.Join(cwd, "out", "report.txt"))
}

// TestVenueRunsAStepOnAFlyLaunchedMachine carries the resolved worker across into the dial: the app, volume and Machine the API was asked for, the tunnel into that app's own network, the certificate login, the daemon over a TCP forward, and the one delete that gives it all back.
func TestVenueRunsAStepOnAFlyLaunchedMachine(t *testing.T) {
	fake := newFakeFly(t)
	fake.dockerSocket = hostDockerSocket(t)
	fake.startingPolls = 2

	leases, resolved := resolveFly(t, "fly://launch/?idle=0s")

	got := runOnFly(t, resolved, "cat data/seed.txt > out/report.txt")
	if got != "seed\n" {
		t.Fatalf("out/report.txt = %q, want %q", got, "seed\n")
	}

	name, app := fake.only(t)
	assertFlyCreate(t, name, app)
	assertFlyMachineConfig(t, app.machine.Config)
	fake.assertReached(t, name, app)

	if resolved.Instance != name || resolved.URL != "fly://"+name {
		t.Errorf("resolved to %q (%s), want the app %s", resolved.URL, resolved.Instance, name)
	}

	err := leases.ReleaseAll(context.Background())
	if err != nil {
		t.Fatalf("ReleaseAll: %v", err)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if len(fake.deletes) != 1 || fake.deletes[0] != name || len(fake.apps) != 0 {
		t.Errorf("deletes = %v with %d apps left, want %s deleted", fake.deletes, len(fake.apps), name)
	}
}

func (f *fakeFly) assertReached(t *testing.T, name string, app *fakeFlyApp) {
	t.Helper()

	f.mu.Lock()
	tunnels, certs, dialed := f.tunnels, f.certs, f.dialed
	f.mu.Unlock()

	if len(tunnels) != 1 || tunnels[0].OrgSlug != "acme-real" || tunnels[0].NetworkName != name || tunnels[0].Authorization != "FlyV1 fm2_test" {
		t.Errorf("tunnels = %+v, want one into %s's own network as the real organization slug", tunnels, name)
	}

	assertFlyCertificates(t, certs, name)

	if want := net.JoinHostPort(app.machine.PrivateIP, "22"); len(dialed) == 0 || dialed[0] != want {
		t.Errorf("dialed %v, want the private address the API reported: %s", dialed, want)
	}
}

func assertFlyCertificates(t *testing.T, certs []map[string]any, name string) {
	t.Helper()

	asked, err := json.Marshal(certs)
	if err != nil {
		t.Fatalf("encoding the certificate requests: %v", err)
	}

	if !strings.Contains(string(asked), `"appNames":["`+name+`"]`) || !strings.Contains(string(asked), `"organizationId":"org-id-1"`) || len(certs) != 1 {
		t.Errorf("certificates = %s, want one for app %s in org-id-1", asked, name)
	}
}

func assertFlyCreate(t *testing.T, name string, app *fakeFlyApp) {
	t.Helper()

	if !strings.HasPrefix(name, flyAppPrefix) || app.org != "acme-real" || app.network != name {
		t.Errorf("app %s in %s on network %s, want a steps- app in the real slug on a network of its own", name, app.org, app.network)
	}

	if len(app.volumes) != 1 || app.volumes[0]["region"] != "iad" || app.volumes[0]["size_gb"] != float64(50) {
		t.Fatalf("volumes = %v, want one of the documented 50 GB in iad", app.volumes)
	}

	if config := app.machine.Config; app.machine.Region != "iad" || config.Image != "docker:dind" || config.Guest != (flyGuest{CPUKind: "performance", CPUs: 8, MemoryMB: 16384}) {
		t.Errorf("Machine %s %s %+v, want the documented defaults iad/docker:dind/performance-8x", app.machine.Region, config.Image, config.Guest)
	}
}

func assertFlyMachineConfig(t *testing.T, config *flyConfig) {
	t.Helper()

	if strings.Join(config.Init.Cmd, " ") != "dockerd --host=unix:///var/run/docker.sock --host=tcp://127.0.0.1:2375" {
		t.Errorf("command = %v, want dockerd on its socket and loopback only", config.Init.Cmd)
	}

	if len(config.Mounts) != 1 || config.Mounts[0] != (flyMount{Volume: "vol_1", Path: "/var/lib/docker"}) || config.Restart.Policy != "no" {
		t.Errorf("mounts = %v, restart = %q, want the volume at /var/lib/docker and no restart", config.Mounts, config.Restart.Policy)
	}

	for _, key := range []string{labelWorker, labelHost, labelPid} {
		if config.Metadata[key] == "" {
			t.Errorf("metadata %v carries no %s", config.Metadata, key)
		}
	}

	if !strings.HasPrefix(config.Metadata[labelOwner], "ownerid-launch-") {
		t.Errorf("metadata %v carries no owner stamp", config.Metadata)
	}
}

// TestFlyOpensANewTunnelWhenOneGoesSilent: a tunnel whose path died answers nothing and says nothing, so the dial that fails through it has to be what replaces it, or every later step fails on a Machine that is fine.
func TestFlyOpensANewTunnelWhenOneGoesSilent(t *testing.T) {
	fake := newFakeFly(t)
	fake.dockerSocket = hostDockerSocket(t)

	leases, resolved := resolveFly(t, "fly://launch/?idle=0s")

	t.Cleanup(func() { _ = leases.ReleaseAll(context.Background()) })

	if got := runOnFly(t, resolved, "echo first > out/report.txt"); got != "first\n" {
		t.Fatalf("first step wrote %q", got)
	}

	value, _ := flyMachines.Load(resolved.Instance)
	machine := value.(*flyMachine) //nolint:forcetypeassert // this map holds one type

	machine.mu.Lock()
	first := machine.tunnel.(*fakeFlyTunnel) //nolint:forcetypeassert // the fake's own tunnel
	machine.mu.Unlock()

	fake.mu.Lock()
	fake.silent[first] = true
	fake.mu.Unlock()

	_, err := flySSHClient(context.Background(), resolved)
	if !errors.Is(err, errFakeTunnelSilent) {
		t.Fatalf("dial through the silent tunnel = %v, want its silence reported", err)
	}

	select {
	case <-first.Dead():
	default:
		t.Fatal("the silent tunnel was left open")
	}

	if got := runOnFly(t, resolved, "echo second > out/report.txt"); got != "second\n" {
		t.Fatalf("step after the tunnel was lost wrote %q", got)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if len(fake.tunnels) != 2 {
		t.Errorf("%d tunnels opened, want the first and its one replacement", len(fake.tunnels))
	}
}

// TestFlyOpensANewTunnelWhenOneIsDead: the gateway letting a session lapse closes Dead, and the next dial must not go through what is left.
func TestFlyOpensANewTunnelWhenOneIsDead(t *testing.T) {
	fake := newFakeFly(t)
	fake.dockerSocket = hostDockerSocket(t)

	leases, resolved := resolveFly(t, "fly://launch/?idle=0s")

	t.Cleanup(func() { _ = leases.ReleaseAll(context.Background()) })

	client, err := flySSHClient(context.Background(), resolved)
	if err != nil {
		t.Fatalf("first dial: %v", err)
	}

	_ = client.Close()

	value, _ := flyMachines.Load(resolved.Instance)
	machine := value.(*flyMachine) //nolint:forcetypeassert // this map holds one type

	machine.mu.Lock()
	_ = machine.tunnel.Close()
	machine.mu.Unlock()

	client, err = flySSHClient(context.Background(), resolved)
	if err != nil {
		t.Fatalf("dial after the tunnel died: %v", err)
	}

	_ = client.Close()

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if len(fake.tunnels) != 2 {
		t.Errorf("%d tunnels opened, want a second after the first died", len(fake.tunnels))
	}
}

// TestFlyRefusesAMachineWhoseHostKeyChanges: Fly attests no host key, so the first one offered is pinned for the Machine's life, and another behind the same address is somebody else.
func TestFlyRefusesAMachineWhoseHostKeyChanges(t *testing.T) {
	fake := newFakeFly(t)
	fake.dockerSocket = hostDockerSocket(t)

	leases, resolved := resolveFly(t, "fly://launch/?idle=0s")

	t.Cleanup(func() { _ = leases.ReleaseAll(context.Background()) })

	client, err := flySSHClient(context.Background(), resolved)
	if err != nil {
		t.Fatalf("first dial: %v", err)
	}

	_ = client.Close()

	fake.mu.Lock()
	for _, app := range fake.apps {
		app.sshd = fake.boot()
	}
	fake.mu.Unlock()

	second, err := flySSHClient(context.Background(), resolved)
	if second != nil {
		// A client left open holds the fake's sshd, and the test would end on its timeout and not on the message below.
		_ = second.Close()
	}

	if !errors.Is(err, errHostKeyMismatch) {
		t.Fatalf("dial to another host key = %v, want a host key mismatch", err)
	}
}

// TestFlyDeletesTheAppWhenTheMachineIsRefused: the app and volume exist by the time a Machine is refused, and both bill until the app goes.
func TestFlyDeletesTheAppWhenTheMachineIsRefused(t *testing.T) {
	fake := newFakeFly(t)
	fake.noBoot = true
	fake.machineStatus = http.StatusUnprocessableEntity

	worker, err := ParseWorker("fly://launch/")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	_, _, err = acquireFly(context.Background(), worker)
	if err == nil || !strings.Contains(err.Error(), "insufficient capacity") {
		t.Fatalf("acquireFly = %v, want Fly's refusal", err)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if len(fake.deletes) != 1 || len(fake.apps) != 0 {
		t.Errorf("deletes = %v with %d apps left, want the app deleted", fake.deletes, len(fake.apps))
	}
}

// TestFlyDeletesTheAppWhenTheMachineNeverStarts: a Machine that goes to failed has still made an app and a volume.
func TestFlyDeletesTheAppWhenTheMachineNeverStarts(t *testing.T) {
	fake := newFakeFly(t)
	fake.noBoot = true
	fake.state = "failed"

	worker, err := ParseWorker("fly://launch/")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	_, _, err = acquireFly(context.Background(), worker)
	if !errors.Is(err, ErrWorker) || !strings.Contains(err.Error(), "went to failed") {
		t.Fatalf("acquireFly = %v, want the failed state named", err)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if len(fake.deletes) != 1 || len(fake.apps) != 0 {
		t.Errorf("deletes = %v with %d apps left, want the app deleted", fake.deletes, len(fake.apps))
	}
}

// TestFlySweepDeletesOnlyWhatThisDaemonLaunched: metadata is writable by anyone holding the token, so the stamp alone must not get an app deleted.
func TestFlySweepDeletesOnlyWhatThisDaemonLaunched(t *testing.T) {
	fake := newFakeFly(t)
	fake.noBoot = true

	stamped := map[string]string{labelOwner: stamp("ownerid", RungLaunch, time.Now())}
	guest := flyGuestFor(flyDefaultSize)
	machine := func(image string, metadata map[string]string, state string) *flyMachineInfo {
		return &flyMachineInfo{ID: "m", State: state, Region: "iad", Created: time.Now().UTC().Format(time.RFC3339), Config: &flyConfig{Image: image, Guest: guest, Metadata: metadata}}
	}

	fake.apps = map[string]*fakeFlyApp{
		"steps-ours":        {org: "acme-real", machine: machine("docker:dind", stamped, "started")},
		"steps-other-image": {org: "acme-real", machine: machine("nginx", stamped, "started")},
		"steps-other-owner": {org: "acme-real", machine: machine("docker:dind", map[string]string{labelOwner: stamp("someone", RungLaunch, time.Now())}, "started")},
		"steps-stopped":     {org: "acme-real", machine: machine("docker:dind", stamped, "stopped")},
		"website":           {org: "acme-real", machine: machine("docker:dind", stamped, "started")},
	}

	worker, err := ParseWorker("fly://launch/")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	err = sweepFly(context.Background(), "ownerid", worker, []Worker{worker})
	if err != nil {
		t.Fatalf("sweepFly: %v", err)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if len(fake.deletes) != 1 || fake.deletes[0] != "steps-ours" {
		t.Errorf("deleted %v, want only steps-ours", fake.deletes)
	}
}

func TestFlyWorkerGrammar(t *testing.T) {
	t.Parallel()

	worker, err := ParseWorker("fly://launch/ghcr.io/acme/dind:1?org=acme&region=sjc&size=shared-cpu-4x&disk=20&exclusive&max=2")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	type shape struct {
		image, org, region, size string
		disk, most               int
		exclusive                bool
	}

	want := shape{image: "ghcr.io/acme/dind:1", org: "acme", region: "sjc", size: "shared-cpu-4x", disk: 20, most: 2, exclusive: true}
	if got := (shape{worker.Template, worker.Org, worker.Region, worker.Size, worker.Disk, worker.Max, worker.Exclusive}); got != want {
		t.Errorf("parsed %+v, want %+v", got, want)
	}

	if got := flyGuestFor("shared-cpu-4x"); got != (flyGuest{CPUKind: "shared", CPUs: 4, MemoryMB: 1024}) {
		t.Errorf("shared-cpu-4x = %+v", got)
	}

	if got := flySizeOf(flyGuestFor("performance-16x")); got != "performance-16x" {
		t.Errorf("performance-16x came back as %s", got)
	}
}

func TestFlyWorkerRefusals(t *testing.T) {
	t.Parallel()

	for mapping, want := range map[string]string{
		"fly://launch/?region=":             "cannot name a Fly region",
		"fly://launch/?region=us-east":      "cannot name a Fly region",
		"fly://launch/?size=huge":           "cannot name a Fly size",
		"fly://launch/?org=Not_A_Slug":      "cannot name a Fly organization slug",
		"fly://launch/?disk=0":              "is not a volume size",
		"fly://launch/?disk=big":            "is not a volume size",
		"fly://launch/-bad":                 "cannot name a Fly image",
		"fly://root@launch/":                "a username cannot be chosen",
		"fly://steps-never-launched":        "only launches Machines",
		"fly://stopped/148e21":              "only launches Machines",
		"fly://launch/?capacity=spot":       "capacity",
		"fly://launch/?hostkey=SHA256:abcd": "hostkey",
	} {
		_, err := ParseWorker(mapping)
		if !errors.Is(err, ErrWorker) || !strings.Contains(err.Error(), want) {
			t.Errorf("ParseWorker(%q) = %v, want an invalid worker naming %q", mapping, err, want)
		}
	}
}

func TestFlyAuthorization(t *testing.T) {
	t.Parallel()

	for token, want := range map[string]string{
		"fm2_abc,fm2_def":  "FlyV1 fm2_abc,fm2_def",
		"fm1r_abc":         "FlyV1 fm1r_abc",
		"FlyV1 fm2_abc\n":  "FlyV1 fm2_abc",
		"Bearer old-token": "Bearer old-token",
		"old-token":        "Bearer old-token",
	} {
		if got := flyAuthorization(token); got != want {
			t.Errorf("flyAuthorization(%q) = %q, want %q", token, got, want)
		}
	}
}

func TestFlyNeedsAToken(t *testing.T) {
	t.Setenv("FLY_API_TOKEN", "")
	t.Setenv("FLY_ACCESS_TOKEN", "")

	worker, err := ParseWorker("fly://launch/")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	_, _, err = acquireFly(context.Background(), worker)
	if !errors.Is(err, ErrWorker) || !strings.Contains(err.Error(), "FLY_API_TOKEN") {
		t.Fatalf("acquireFly with no token = %v, want the variable named", err)
	}
}

// TestFlyNamesAnOrganizationTheTokenCannotSee: GraphQL answers a missing organization with a 200, and creating an app under a slug nobody resolved fails later and worse.
func TestFlyNamesAnOrganizationTheTokenCannotSee(t *testing.T) {
	fake := newFakeFly(t)
	fake.noBoot = true

	for _, slug := range []string{"elsewhere", "ghost"} {
		worker, err := ParseWorker("fly://launch/?org=" + slug)
		if err != nil {
			t.Fatalf("ParseWorker: %v", err)
		}

		_, _, err = acquireFly(context.Background(), worker)
		if !errors.Is(err, ErrWorker) || !strings.Contains(err.Error(), slug) {
			t.Fatalf("acquireFly in %s = %v, want the organization named", slug, err)
		}
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if len(fake.apps) != 0 {
		t.Errorf("%d apps created for an organization that does not resolve", len(fake.apps))
	}
}
