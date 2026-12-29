package venue

// fly:// against a fake of Fly's two APIs and the repo's test sshd, set up as Fly's own ssh server behaves: it admits only a certificate the fake's authority signed, refuses unix-socket forwards, and offers a new host key on every boot.

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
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
	// machine is the Machine most recently created; all holds every one, for an app that takes several.
	machine *flyMachineInfo
	all     []*flyMachineInfo
	sshds   map[string]*testSSHD
	stored  []flyVolumeInfo
	gets    int
}

func (a *fakeFlyApp) machines() []*flyMachineInfo {
	if len(a.all) == 0 && a.machine != nil {
		return []*flyMachineInfo{a.machine}
	}

	return a.all
}

func (a *fakeFlyApp) find(id string) *flyMachineInfo {
	for _, machine := range a.machines() {
		if machine.ID == id {
			return machine
		}
	}

	return nil
}

type fakeFly struct {
	t  *testing.T
	mu sync.Mutex

	authority ssh.Signer
	apps      map[string]*fakeFlyApp
	deletes   []string
	// machineDeletes and volumeDeletes are what was given back inside an app that stayed.
	machineDeletes, volumeDeletes []string
	calls                         []string
	// holdVolume is how many volume deletes are refused after its Machine is destroyed, as Fly refuses until the Machine has let go.
	holdVolume int
	certs      []map[string]any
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

	// ghosts are apps listed under the org whose Machines list answers 404, as an app another daemon deleted between the two calls.
	ghosts []string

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
		for _, machine := range app.machines() {
			if net.JoinHostPort(machine.PrivateIP, "22") == address {
				sshd = app.sshds[machine.ID]
			}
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

	// Each fake signs with an authority of its own, and a certificate cached under an app name another test also used would be refused here.
	flyCerts.Clear()

	t.Setenv("FLY_API_TOKEN", "fm2_test")
	t.Setenv("FLY_ACCESS_TOKEN", "")

	previousBase, previousGraphQL, previousOpen := flyBaseURL, flyGraphQLURL, flyOpenTunnel
	previousTimeout, previousPoll, previousDial := flyReadyTimeout, flyReadyPoll, flyDialTimeout
	previousWait, previousRetry := flyVolumeWait, flyVolumeRetry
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
		flyVolumeWait, flyVolumeRetry = previousWait, previousRetry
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
	mux.HandleFunc("GET /v1/apps/{app}", locked(f.getApp))
	mux.HandleFunc("POST /v1/apps/{app}/machines/{id}/start", locked(f.startMachine))
	mux.HandleFunc("POST /v1/apps/{app}/machines/{id}/stop", locked(f.stopMachine))
	mux.HandleFunc("POST /v1/apps/{app}/machines/{id}/metadata/{key}", locked(f.setMetadata))
	mux.HandleFunc("DELETE /v1/apps/{app}/machines/{id}/metadata/{key}", locked(f.setMetadata))
	mux.HandleFunc("GET /v1/apps/{app}/volumes", locked(f.listVolumes))
	mux.HandleFunc("DELETE /v1/apps/{app}/volumes/{id}", locked(f.deleteVolume))
	mux.HandleFunc("DELETE /v1/apps/{app}/machines/{id}", locked(f.deleteMachine))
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

	for _, name := range f.ghosts {
		apps = append(apps, map[string]any{"name": name})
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

	name, _ := body["name"].(string)
	region, _ := body["region"].(string)
	volume := flyVolumeInfo{ID: "vol_" + strconv.Itoa(len(app.volumes)), Name: name, Region: region}
	app.stored = append(app.stored, volume)
	writeJSON(w, http.StatusOK, map[string]any{"id": volume.ID})
}

// parkedOf answers 404 for a Machine the app does not hold.
func (f *fakeFly) parkedOf(w http.ResponseWriter, r *http.Request) (*fakeFlyApp, *flyMachineInfo) {
	app, ok := f.apps[r.PathValue("app")]
	if !ok || app.find(r.PathValue("id")) == nil {
		http.Error(w, `{"error":"machine not found"}`, http.StatusNotFound)

		return nil, nil
	}

	return app, app.find(r.PathValue("id"))
}

// startMachine boots a new sshd, because a Machine's ssh host key changes on every start.
func (f *fakeFly) startMachine(w http.ResponseWriter, r *http.Request) {
	app, machine := f.parkedOf(w, r)
	if machine == nil {
		return
	}

	if machine.State != "stopped" {
		http.Error(w, `{"error":"machine still active, refusing to start"}`, http.StatusPreconditionFailed)

		return
	}

	machine.State = "started"
	machine.Events = append([]flyEvent{{Type: "start", Timestamp: time.Now().UnixMilli()}}, machine.Events...)
	f.calls = append(f.calls, "start")

	if !f.noBoot {
		if app.sshds == nil {
			app.sshds = map[string]*testSSHD{}
		}

		app.sshds[machine.ID] = f.boot() //nolint:contextcheck // the sshd lives as long as the test, not the request
	}

	writeJSON(w, http.StatusOK, map[string]any{"previous_state": "stopped"})
}

func (f *fakeFly) stopMachine(w http.ResponseWriter, r *http.Request) {
	_, machine := f.parkedOf(w, r)
	if machine == nil {
		return
	}

	machine.State = "stopping"
	f.calls = append(f.calls, "stop")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (f *fakeFly) setMetadata(w http.ResponseWriter, r *http.Request) {
	_, machine := f.parkedOf(w, r)
	if machine == nil {
		return
	}

	if r.Method == http.MethodDelete {
		delete(machine.Config.Metadata, r.PathValue("key"))
		f.calls = append(f.calls, "unstamp")
		w.WriteHeader(http.StatusNoContent)

		return
	}

	var body struct {
		Value string `json:"value"`
	}

	_ = json.NewDecoder(r.Body).Decode(&body)

	if machine.Config.Metadata == nil {
		machine.Config.Metadata = map[string]string{}
	}

	machine.Config.Metadata[r.PathValue("key")] = body.Value
	f.calls = append(f.calls, "stamp")
	w.WriteHeader(http.StatusNoContent)
}

func (f *fakeFly) getApp(w http.ResponseWriter, r *http.Request) {
	app, ok := f.apps[r.PathValue("app")]
	if !ok {
		http.Error(w, `{"error":"app not found"}`, http.StatusNotFound)

		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"name": r.PathValue("app"), "network": app.network, "organization": map[string]any{"slug": app.org}})
}

func (f *fakeFly) listVolumes(w http.ResponseWriter, r *http.Request) {
	app, ok := f.apps[r.PathValue("app")]
	if !ok {
		http.Error(w, `{"error":"app not found"}`, http.StatusNotFound)

		return
	}

	writeJSON(w, http.StatusOK, append([]flyVolumeInfo{}, app.stored...))
}

func (f *fakeFly) deleteVolume(w http.ResponseWriter, r *http.Request) {
	app, ok := f.apps[r.PathValue("app")]
	if !ok {
		http.Error(w, `{"error":"app not found"}`, http.StatusNotFound)

		return
	}

	for i, volume := range app.stored {
		if volume.ID != r.PathValue("id") {
			continue
		}

		if (volume.Attached != nil && *volume.Attached != "") || f.holdVolume > 0 || volume.State != "" {
			f.holdVolume = max(f.holdVolume-1, 0)

			http.Error(w, `{"error":"volume is currently in use"}`, http.StatusBadRequest)

			return
		}

		app.stored = slices.Delete(app.stored, i, i+1)
		f.volumeDeletes = append(f.volumeDeletes, volume.ID)
		w.WriteHeader(http.StatusOK)

		return
	}

	http.Error(w, `{"error":"volume not found"}`, http.StatusNotFound)
}

func (f *fakeFly) deleteMachine(w http.ResponseWriter, r *http.Request) {
	app, ok := f.apps[r.PathValue("app")]
	if !ok || app.find(r.PathValue("id")) == nil {
		http.Error(w, `{"error":"machine not found"}`, http.StatusNotFound)

		return
	}

	id := r.PathValue("id")
	app.all = slices.DeleteFunc(app.machines(), func(machine *flyMachineInfo) bool { return machine.ID == id })

	for i := range app.stored {
		if app.stored[i].Attached != nil && *app.stored[i].Attached == id {
			app.stored[i].Attached = nil
		}
	}

	f.machineDeletes = append(f.machineDeletes, id)
	w.WriteHeader(http.StatusOK)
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

	id := "mach" + strconv.Itoa(len(app.all)+1)
	app.machine = &flyMachineInfo{
		ID: id, State: "created", Region: body.Region, PrivateIP: "fdaa:0:1::" + strings.TrimPrefix(r.PathValue("app"), flyAppPrefix)[:4] + ":" + strconv.Itoa(len(app.all)+1),
		Created: time.Now().UTC().Format(time.RFC3339), Config: &body.Config,
	}
	app.all = append(app.all, app.machine)

	for i := range app.stored {
		if len(body.Config.Mounts) > 0 && app.stored[i].ID == body.Config.Mounts[0].Volume {
			app.stored[i].Attached = &id
		}
	}

	if !f.noBoot {
		if app.sshds == nil {
			app.sshds = map[string]*testSSHD{}
		}

		app.sshds[id] = f.boot() //nolint:contextcheck // the sshd lives as long as the test, not the request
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

	writeJSON(w, http.StatusOK, append([]*flyMachineInfo{}, app.machines()...))
}

func (f *fakeFly) getMachine(w http.ResponseWriter, r *http.Request) {
	app, ok := f.apps[r.PathValue("app")]
	if !ok || app.find(r.PathValue("id")) == nil {
		http.Error(w, `{"error":"machine not found"}`, http.StatusNotFound)

		return
	}

	machine := app.find(r.PathValue("id"))
	app.gets++

	switch {
	case f.state != "":
		machine.State = f.state
	case machine.State == "stopping":
		// One read of stopping, as a stop in flight gives, and then it has landed.
		writeJSON(w, http.StatusOK, machine)

		machine.State = "stopped"

		return
	case machine.State == "stopped":
	case app.gets <= f.startingPolls:
		machine.State = "starting"
	default:
		machine.State = "started"
	}

	writeJSON(w, http.StatusOK, machine)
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
		app.sshds[app.machine.ID] = fake.boot()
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
		"steps-0000000000000001": {org: "acme-real", machine: machine("docker:dind", stamped, "started")},
		"steps-0000000000000002": {org: "acme-real", machine: machine("nginx", stamped, "started")},
		"steps-0000000000000003": {org: "acme-real", machine: machine("docker:dind", map[string]string{labelOwner: stamp("someone", RungLaunch, time.Now())}, "started")},
		"steps-0000000000000004": {org: "acme-real", machine: machine("docker:dind", stamped, "stopped")},
		"website":                {org: "acme-real", machine: machine("docker:dind", stamped, "started")},
		// An operator's shared app named with the prefix alone, holding a Machine of ours: the issue's collision.
		"steps-workers": {org: "acme-real", machine: machine("docker:dind", stamped, "started")},
		"steps-0123":    {org: "acme-real", machine: machine("docker:dind", stamped, "started")},
		// The generated shape, but more Machines than steps ever puts in an app it creates.
		"steps-00000000000000aa": {org: "acme-real", all: []*flyMachineInfo{machine("docker:dind", stamped, "started"), machine("docker:dind", stamped, "started")}},
	}
	fake.ghosts = []string{"steps-00000000000000ff"}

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

	if !slices.Equal(fake.deletes, []string{"steps-0000000000000001"}) {
		t.Errorf("deleted %v, want only steps-0000000000000001", fake.deletes)
	}
}

// sharedFlyApp is an app the operator created once, which ?app= launches into and never deletes.
func sharedFlyApp(fake *fakeFly) *fakeFlyApp {
	fake.mu.Lock()
	defer fake.mu.Unlock()

	app := &fakeFlyApp{org: "acme-real", network: "workers-net"}
	fake.apps["workers"] = app

	return app
}

// TestFlyRunsAStepInASharedAppAndGivesBackOnlyItsOwn: under ?app= the app is the operator's, so the Machine and its volume are what a release owes, in that order, and Fly refuses the volume until the Machine has let go.
func TestFlyRunsAStepInASharedAppAndGivesBackOnlyItsOwn(t *testing.T) {
	fake := newFakeFly(t)
	fake.dockerSocket = hostDockerSocket(t)
	fake.holdVolume = 2
	app := sharedFlyApp(fake)

	leases, resolved := resolveFly(t, "fly://launch/?app=workers&idle=0s")

	if got := runOnFly(t, resolved, "cat data/seed.txt > out/report.txt"); got != "seed\n" {
		t.Fatalf("out/report.txt = %q, want %q", got, "seed\n")
	}

	fake.mu.Lock()
	tunnels, volumes := slices.Clone(fake.tunnels), slices.Clone(app.volumes)
	fake.mu.Unlock()

	if resolved.Instance != "mach1" || len(tunnels) != 1 || tunnels[0].NetworkName != "workers-net" || tunnels[0].OrgSlug != "acme-real" {
		t.Errorf("resolved to %s through %+v, want Machine mach1 through the app's own network", resolved.Instance, tunnels)
	}

	if len(volumes) != 1 || volumes[0]["name"] != flyVolumeName("ownerid") {
		t.Errorf("volumes = %v, want one named for this daemon, %s", volumes, flyVolumeName("ownerid"))
	}

	fake.assertCertificatesFor(t, "workers")

	err := leases.ReleaseAll(context.Background())
	if err != nil {
		t.Fatalf("ReleaseAll: %v", err)
	}

	fake.assertGaveBack(t, []string{"mach1"}, []string{"vol_1"})
}

// TestFlyADaemonRetriesAVolumeFlyWouldNotLetGo: past flyVolumeWait the job is told, and the daemon goes on trying, because one that launches nothing more would otherwise pay for the volume until its next start (steps#435).
func TestFlyADaemonRetriesAVolumeFlyWouldNotLetGo(t *testing.T) {
	fake := newFakeFly(t)
	flyVolumeWait, flyVolumeRetry = 50*time.Millisecond, 20*time.Millisecond
	fake.holdVolume = 1 << 30

	sharedFlyApp(fake)

	registry := NewRegistry("ownerid")
	t.Cleanup(func() { _ = registry.Close(context.Background()) })

	leases := registry.Leases(map[string]Worker{"box": mustParse(t, "fly://launch/?app=workers&idle=0s")})

	_, err := leases.Resolve(context.Background(), "box")
	if err != nil {
		t.Fatal(err)
	}

	err = leases.ReleaseAll(context.Background())
	if err == nil || !strings.Contains(err.Error(), "deleting volume vol_1 in workers, which bills until it is gone") || !strings.Contains(err.Error(), "currently in use") {
		t.Fatalf("ReleaseAll = %v, want the volume left billing and why", err)
	}

	fake.assertGaveBack(t, []string{"mach1"}, nil)

	fake.mu.Lock()
	fake.holdVolume = 2
	fake.mu.Unlock()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		fake.mu.Lock()
		gone := len(fake.volumeDeletes) > 0
		fake.mu.Unlock()

		if gone {
			break
		}

		time.Sleep(10 * time.Millisecond)
	}

	fake.assertGaveBack(t, []string{"mach1"}, []string{"vol_1"})
}

func (f *fakeFly) assertCertificatesFor(t *testing.T, app string) {
	t.Helper()

	f.mu.Lock()
	defer f.mu.Unlock()

	assertFlyCertificates(t, f.certs, app)
}

// assertGaveBack holds a shared app to exactly these deletes, and to still existing.
func (f *fakeFly) assertGaveBack(t *testing.T, machines, volumes []string) {
	t.Helper()

	f.mu.Lock()
	defer f.mu.Unlock()

	slices.Sort(f.machineDeletes)
	slices.Sort(f.volumeDeletes)

	if !slices.Equal(f.machineDeletes, machines) || !slices.Equal(f.volumeDeletes, volumes) {
		t.Errorf("gave back Machines %v and volumes %v, want %v and %v", f.machineDeletes, f.volumeDeletes, machines, volumes)
	}

	if len(f.deletes) != 0 || f.apps["workers"] == nil {
		t.Errorf("app deletes = %v, want the operator's app left alone", f.deletes)
	}
}

// TestFlySharedAppGivesBackTheVolumeOfARefusedMachine: nothing deletes the app here, so a volume made before a refused Machine would bill until somebody noticed.
func TestFlySharedAppGivesBackTheVolumeOfARefusedMachine(t *testing.T) {
	fake := newFakeFly(t)
	fake.noBoot = true
	fake.machineStatus = http.StatusUnprocessableEntity
	sharedFlyApp(fake)

	worker, err := ParseWorker("fly://launch/?app=workers")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	_, _, err = acquireFly(context.Background(), worker)
	if err == nil || !strings.Contains(err.Error(), "insufficient capacity") {
		t.Fatalf("acquireFly = %v, want Fly's refusal", err)
	}

	fake.assertGaveBack(t, nil, []string{"vol_1"})
}

func TestFlySharedAppHasToExist(t *testing.T) {
	newFakeFly(t)

	worker, err := ParseWorker("fly://launch/?app=workers")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	_, _, err = acquireFly(context.Background(), worker)
	if !errors.Is(err, ErrWorker) || !strings.Contains(err.Error(), "fly apps create workers --network workers") {
		t.Fatalf("acquireFly = %v, want the command that creates the app", err)
	}
}

// TestFlySweepOfASharedAppDeletesOnlyWhatThisDaemonLeft: the app holds other daemons' Machines too, and a volume a crash left with no Machine carries nothing but its name.
func TestFlySweepOfASharedAppDeletesOnlyWhatThisDaemonLeft(t *testing.T) {
	fake := newFakeFly(t)
	fake.noBoot = true
	app := sharedFlyApp(fake)

	guest := flyGuestFor(flyDefaultSize)
	machine := func(id, image, owner, volume string) *flyMachineInfo {
		return &flyMachineInfo{ID: id, State: "started", Region: "iad", Created: time.Now().UTC().Format(time.RFC3339), Config: &flyConfig{
			Image: image, Guest: guest, Mounts: []flyMount{{Volume: volume}}, Metadata: map[string]string{labelOwner: stamp(owner, RungLaunch, time.Now())},
		}}
	}
	held := func(id string) *string { return &id }

	app.all = []*flyMachineInfo{
		machine("ours", "docker:dind", "ownerid", "vol_ours"),
		machine("other-image", "nginx", "ownerid", "vol_image"),
		machine("other-owner", "docker:dind", "someone", "vol_owner"),
	}
	app.stored = []flyVolumeInfo{
		{ID: "vol_ours", Name: flyVolumeName("ownerid"), Region: "iad", Attached: held("ours")},
		{ID: "vol_image", Name: flyVolumeName("ownerid"), Region: "iad", Attached: held("other-image")},
		{ID: "vol_owner", Name: flyVolumeName("someone"), Region: "iad", Attached: held("other-owner")},
		{ID: "vol_orphan", Name: flyVolumeName("ownerid"), Region: "iad"},
		{ID: "vol_their_orphan", Name: flyVolumeName("someone"), Region: "iad"},
		{ID: "vol_elsewhere", Name: flyVolumeName("ownerid"), Region: "sjc"},
		{ID: "vol_data", Name: "pgdata", Region: "iad"},
		{ID: "vol_going", Name: flyVolumeName("ownerid"), Region: "iad", State: "scheduling_destroy"},
	}

	worker, err := ParseWorker("fly://launch/?app=workers")
	if err != nil {
		t.Fatalf("ParseWorker: %v", err)
	}

	err = sweepFly(context.Background(), "ownerid", worker, []Worker{worker})
	if err != nil {
		t.Fatalf("sweepFly: %v", err)
	}

	fake.assertGaveBack(t, []string{"ours"}, []string{"vol_orphan", "vol_ours"})
}

// TestFlySweepCoversEveryPlaceInARegion: mappings in one region are swept together, and each names its own organization or app.
func TestFlySweepCoversEveryPlaceInARegion(t *testing.T) {
	fake := newFakeFly(t)
	fake.noBoot = true
	app := sharedFlyApp(fake)

	stamped := map[string]string{labelOwner: stamp("ownerid", RungLaunch, time.Now())}
	config := &flyConfig{Image: "docker:dind", Guest: flyGuestFor(flyDefaultSize), Metadata: stamped}
	now := time.Now().UTC().Format(time.RFC3339)

	fake.mu.Lock()
	app.all = []*flyMachineInfo{{ID: "shared", State: "started", Region: "iad", Created: now, Config: config}}
	fake.apps["steps-00000000000000ee"] = &fakeFlyApp{org: "acme-real", machine: &flyMachineInfo{ID: "m", State: "started", Region: "iad", Created: now, Config: config}}
	fake.mu.Unlock()

	workers := make([]Worker, 0, 2)

	for _, mapping := range []string{"fly://launch/?app=workers", "fly://launch/"} {
		worker, err := ParseWorker(mapping)
		if err != nil {
			t.Fatalf("ParseWorker: %v", err)
		}

		workers = append(workers, worker)
	}

	err := sweepFly(context.Background(), "ownerid", workers[0], workers)
	if err != nil {
		t.Fatalf("sweepFly: %v", err)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if !slices.Equal(fake.machineDeletes, []string{"shared"}) || !slices.Equal(fake.deletes, []string{"steps-00000000000000ee"}) {
		t.Errorf("gave back Machines %v and apps %v, want shared and steps-00000000000000ee", fake.machineDeletes, fake.deletes)
	}
}

const parkedFlyMachine = "0123456789abcd"

// parkFlyMachine puts a Machine the operator created into the shared app, in the given state.
func parkFlyMachine(fake *fakeFly, state string, metadata map[string]string, started time.Time) *flyMachineInfo {
	app := sharedFlyApp(fake)

	fake.mu.Lock()
	defer fake.mu.Unlock()

	machine := &flyMachineInfo{
		ID: parkedFlyMachine, State: state, Region: "iad", PrivateIP: "fdaa:0:9::2", Created: time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339),
		Config: &flyConfig{Image: "docker:dind", Guest: flyGuestFor(flyDefaultSize), Metadata: metadata},
	}
	if !started.IsZero() {
		machine.Events = []flyEvent{{Type: "start", Timestamp: started.UnixMilli()}}
	}

	app.all = []*flyMachineInfo{machine}

	return machine
}

func (f *fakeFly) assertCalls(t *testing.T, want ...string) {
	t.Helper()

	f.mu.Lock()
	defer f.mu.Unlock()

	if !slices.Equal(f.calls, want) {
		t.Errorf("calls on the parked Machine = %v, want %v", f.calls, want)
	}

	if len(f.machineDeletes)+len(f.volumeDeletes)+len(f.deletes) != 0 {
		t.Errorf("deleted Machines %v, volumes %v, apps %v: a parked Machine is the operator's to delete", f.machineDeletes, f.volumeDeletes, f.deletes)
	}
}

// TestFlyStartsAParkedMachineAndStopsItAfter runs two jobs on one parked Machine: stamped before it is started, stopped and unstamped after, and started again while the first stop is still landing, with the new ssh host key every boot brings.
func TestFlyStartsAParkedMachineAndStopsItAfter(t *testing.T) {
	fake := newFakeFly(t)
	fake.dockerSocket = hostDockerSocket(t)
	parkFlyMachine(fake, "stopped", nil, time.Time{})

	mapping := "fly://stopped/" + parkedFlyMachine + "?app=workers&idle=0s"

	for _, want := range [][]string{{"stamp", "start", "unstamp", "stop"}, {"stamp", "start", "unstamp", "stop", "stamp", "start", "unstamp", "stop"}} {
		leases, resolved := resolveFly(t, mapping)

		if got := runOnFly(t, resolved, "cat data/seed.txt > out/report.txt"); got != "seed\n" {
			t.Fatalf("out/report.txt = %q, want %q", got, "seed\n")
		}

		if resolved.Instance != parkedFlyMachine || resolved.URL != "fly://"+parkedFlyMachine {
			t.Errorf("resolved to %q, want the parked Machine", resolved.URL)
		}

		err := leases.ReleaseAll(context.Background())
		if err != nil {
			t.Fatalf("ReleaseAll: %v", err)
		}

		fake.assertCalls(t, want...)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if len(fake.tunnels) != 2 || fake.tunnels[1].NetworkName != "workers-net" {
		t.Errorf("tunnels = %+v, want one for each life, into the app's network", fake.tunnels)
	}
}

// TestFlyStopsARunningParkedMachineOnlyWhenItStartedIt: a Machine found running may be anybody's work in progress, and only this daemon's stamp, set at the start the Machine itself reports, makes it this daemon's to stop.
func TestFlyStopsARunningParkedMachineOnlyWhenItStartedIt(t *testing.T) {
	now := time.Now()
	ours := map[string]string{labelOwner: stamp("ownerid", RungStopped, now)}

	for name, tc := range map[string]struct {
		metadata map[string]string
		started  time.Time
		want     []string
	}{
		"no stamp":                         {nil, now, nil},
		"this daemon's stamp and start":    {ours, now, []string{"unstamp", "stop"}},
		"another daemon's stamp":           {map[string]string{labelOwner: stamp("someone", RungStopped, now)}, now, nil},
		"a start long after its own stamp": {ours, now.Add(time.Hour), nil},
	} {
		t.Run(name, func(t *testing.T) {
			fake := newFakeFly(t)
			fake.noBoot = true
			parkFlyMachine(fake, "started", maps.Clone(tc.metadata), tc.started)

			leases, _ := resolveFly(t, "fly://stopped/"+parkedFlyMachine+"?app=workers&idle=0s")

			err := leases.ReleaseAll(context.Background())
			if err != nil {
				t.Fatalf("ReleaseAll: %v", err)
			}

			fake.assertCalls(t, tc.want...)
		})
	}
}

// TestFlySweepParksOnlyTheMachinesItsMappingsName: a stamp is writable by anyone holding the token, so it stops a Machine only when a mapping also names that Machine.
func TestFlySweepParksOnlyTheMachinesItsMappingsName(t *testing.T) {
	fake := newFakeFly(t)
	fake.noBoot = true

	now := time.Now()
	stamped := func() map[string]string { return map[string]string{labelOwner: stamp("ownerid", RungStopped, now)} }
	named := parkFlyMachine(fake, "started", stamped(), now)

	fake.mu.Lock()
	app := fake.apps["workers"]
	unnamed := &flyMachineInfo{ID: "ffffffffffffff", State: "started", Region: "iad", Config: &flyConfig{Image: "docker:dind", Metadata: stamped()}, Events: named.Events}
	app.all = append(app.all, unnamed)
	app.stored = []flyVolumeInfo{{ID: "vol_old", Name: flyVolumePrefix + "run", Region: "iad", Created: now.Add(-time.Hour).UTC().Format(time.RFC3339)}}
	fake.mu.Unlock()

	worker := mustParse(t, "fly://stopped/"+parkedFlyMachine+"?app=workers")

	err := sweepFly(context.Background(), "ownerid", worker, []Worker{worker})
	if err != nil {
		t.Fatalf("sweepFly: %v", err)
	}

	fake.assertCalls(t, "unstamp", "stop")

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if named.State != "stopping" || unnamed.State != "started" {
		t.Errorf("the named Machine is %s and the unnamed one %s, want only the named one stopped", named.State, unnamed.State)
	}
}

// TestFlyLaunchIntoASharedAppClearsOldLeftovers: a one-shot run that was killed has no daemon to come back for its volume, so the next launch into the app deletes it, and leaves one young enough to be a launch still under way.
func TestFlyLaunchIntoASharedAppClearsOldLeftovers(t *testing.T) {
	fake := newFakeFly(t)
	fake.noBoot = true
	app := sharedFlyApp(fake)

	at := func(age time.Duration) string { return time.Now().Add(-age).UTC().Format(time.RFC3339) }

	fake.mu.Lock()
	app.stored = []flyVolumeInfo{
		{ID: "vol_old_run", Name: flyVolumeName(""), Region: "iad", Created: at(time.Hour)},
		{ID: "vol_old_daemon", Name: flyVolumeName("someone"), Region: "iad", Created: at(time.Hour)},
		{ID: "vol_young", Name: flyVolumeName(""), Region: "iad", Created: at(time.Minute)},
		{ID: "vol_old_data", Name: "pgdata", Region: "iad", Created: at(time.Hour)},
	}
	fake.mu.Unlock()

	_, release, err := acquireFly(context.Background(), mustParse(t, "fly://launch/?app=workers"))
	if err != nil {
		t.Fatalf("acquireFly: %v", err)
	}

	err = release(context.Background())
	if err != nil {
		t.Fatalf("release: %v", err)
	}

	fake.assertGaveBack(t, []string{"mach1"}, []string{"vol_1", "vol_old_daemon", "vol_old_run"})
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
		"fly://launch/?region=":                             "cannot name a Fly region",
		"fly://launch/?region=us-east":                      "cannot name a Fly region",
		"fly://launch/?size=huge":                           "cannot name a Fly size",
		"fly://launch/?org=Not_A_Slug":                      "cannot name a Fly organization slug",
		"fly://launch/?disk=0":                              "is not a volume size",
		"fly://launch/?disk=big":                            "is not a volume size",
		"fly://launch/-bad":                                 "cannot name a Fly image",
		"fly://root@launch/":                                "a username cannot be chosen",
		"fly://steps-never-launched":                        "one that is already running cannot be named",
		"fly://stopped/148e21ab?app=":                       "is found through its app",
		"fly://stopped/148e21ab":                            "is found through its app",
		"fly://stopped/?app=workers":                        "cannot name a Fly Machine",
		"fly://stopped/Mine?app=workers":                    "cannot name a Fly Machine",
		"fly://stopped/148e21ab?app=w&size=performance-2x":  "already has its shape",
		"fly://stopped/148e21ab?app=w&region=iad":           "already has its shape",
		"fly://launch/?app=w&org=acme":                      "org= cannot be chosen with it",
		"fly://launch/?app=":                                "cannot name a Fly app",
		"fly://launch/?app=Not_An_App":                      "cannot name a Fly app",
		"fly://launch/?capacity=spot":                       "capacity",
		"fly://launch/?hostkey=SHA256:abcd":                 "hostkey",
		"fly://launch/?app=steps-0123456789abcdef":          "deletes such an app whole",
		"fly://stopped/148e21ab?app=steps-0123456789abcdef": "deletes such an app whole",
	} {
		_, err := ParseWorker(mapping)
		if !errors.Is(err, ErrWorker) || !strings.Contains(err.Error(), want) {
			t.Errorf("ParseWorker(%q) = %v, want an invalid worker naming %q", mapping, err, want)
		}
	}
}

// TestFlyAcceptsASharedAppNamedWithThePrefixAlone: only the generated name shape is refused, so an existing steps-workers keeps working.
func TestFlyAcceptsASharedAppNamedWithThePrefixAlone(t *testing.T) {
	t.Parallel()

	for _, mapping := range []string{"fly://launch/?app=steps-workers", "fly://stopped/148e21ab?app=steps-workers"} {
		_, err := ParseWorker(mapping)
		if err != nil {
			t.Errorf("ParseWorker(%q) = %v, want it accepted", mapping, err)
		}
	}
}

// TestFlyLaunchedAppNamesMatchTheSweep: an app name the sweep cannot recognize is an app it never reclaims.
func TestFlyLaunchedAppNamesMatchTheSweep(t *testing.T) {
	t.Parallel()

	for range 100 {
		name, err := flyAppName()
		if err != nil {
			t.Fatalf("flyAppName: %v", err)
		}

		if !flyLaunchedApp.MatchString(name) {
			t.Fatalf("flyAppName() = %q, which the org sweep would never reclaim", name)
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
