package venue

// The fly:// venue, launch only: a Fly Machine running dockerd, created for a job in an app and private network of its own and deleted with them. Fly's ssh server refuses unix-socket forwards, so the daemon listens on the Machine's loopback and is reached by a TCP forward, through a WireGuard tunnel the API token alone opens.

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/httpspan"
	"github.com/jtarchie/steps/internal/venue/flydial"
)

// The defaults come from measurement (jtarchie/steps#426): below performance-8x a volume writes slowly enough to halve image pulls.
const (
	flyDefaultImage  = "docker:dind"
	flyDefaultRegion = "iad"
	flyDefaultSize   = "performance-8x"
	flyDefaultDisk   = 50
	flyDefaultOrg    = "personal"
	// flyUser is one of the two principals Fly's ssh certificates carry.
	flyUser = "root"
	// flyDaemon is loopback because dockerd sleeps 15s at start for a TLS-less listener on any other address.
	flyDaemon    = "127.0.0.1:2375"
	flyAppPrefix = "steps-"
	flyVolume    = "docker"
	flyCertHours = 1
)

var (
	flySizeShape = regexp.MustCompile(`^(shared-cpu|performance)-([0-9]{1,2})x$`)
	flyRegion    = regexp.MustCompile(`^[a-z]{3}$`)
	flyOrgSlug   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	flyImageRef  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._/:@-]{0,254}$`)
)

//nolint:gochecknoglobals // test seams: the two APIs' addresses, the tunnel, and a boot wait measured in minutes
var (
	flyBaseURL    = "https://api.machines.dev/"
	flyGraphQLURL = "https://api.fly.io/graphql"
	flyGateway    = flydial.DefaultGateway
	flyOpenTunnel = func(ctx context.Context, opts flydial.Options) (flyTunnel, error) {
		return flydial.Open(ctx, opts)
	}
	flyReadyTimeout = 3 * time.Minute
	flyReadyPoll    = time.Second
	// flyDialTimeout is short because a dial into a dead tunnel never answers, and waiting it out is what delays opening a new one.
	flyDialTimeout = 10 * time.Second
)

// flyTunnel is the slice of flydial.Tunnel the venue uses, so a test dials a local sshd instead.
type flyTunnel interface {
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
	Dead() <-chan struct{}
	Close() error
}

// flyMachine is what this process knows about a Machine it launched: Fly keeps none of the connection state, and the ssh host key changes on every boot.
type flyMachine struct {
	app, id, org string
	address      string

	mu      sync.Mutex
	tunnel  flyTunnel
	hostKey ssh.PublicKey
	ready   atomic.Bool
}

// flyMachines maps a launched Machine's app name to its flyMachine, from create until the app is deleted.
var flyMachines sync.Map //nolint:gochecknoglobals // per-process memory of the Machines this process launched

// applyFly reads fly://launch/[image]. Anything else is the URL a launched Machine resolved to, which checkFly admits only for one this process launched.
func applyFly(worker Worker, parsed *url.URL) (Worker, error) {
	if parsed.User != nil {
		return Worker{}, fmt.Errorf("%w %q: fly:// logs in as %s with a certificate Fly issues, so a username cannot be chosen", ErrWorker, worker.URL, flyUser)
	}

	if parsed.Host != string(RungLaunch) {
		if parsed.Path != "" {
			return Worker{}, errFlyLaunchOnly(worker)
		}

		worker.Instance = parsed.Host

		return worker, nil
	}

	worker.Rung = RungLaunch
	worker.Template = cmp.Or(strings.TrimPrefix(parsed.Path, "/"), flyDefaultImage)

	return worker, nil
}

// flyDefaults fills only what is absent: an empty ?region= is an unset shell variable, refused by checkFly rather than read as the default.
func flyDefaults(worker Worker, query url.Values) (Worker, error) {
	if worker.Rung != RungLaunch {
		return worker, nil
	}

	worker.Org = query.Get("org")

	if !query.Has("org") {
		worker.Org = flyDefaultOrg
	}

	if !query.Has("region") {
		worker.Region = flyDefaultRegion
	}

	if !query.Has("size") {
		worker.Size = flyDefaultSize
	}

	worker.Disk = flyDefaultDisk

	if query.Has("disk") {
		disk, err := strconv.Atoi(query.Get("disk"))
		if err != nil || disk < 1 || disk > 500 {
			return Worker{}, fmt.Errorf("%w %q: disk=%q is not a volume size — a whole number of GB, 1 to 500", ErrWorker, worker.URL, query.Get("disk"))
		}

		worker.Disk = disk
	}

	return worker, nil
}

func errFlyLaunchOnly(worker Worker) error {
	return fmt.Errorf("%w %q: fly:// only launches Machines, as fly://launch/[image] — the address and ssh host key of a Machine live in the process that launched it, so one cannot be named from outside", ErrWorker, worker.URL)
}

// checkFly refuses a fly:// mapping that can never create a Machine, or a static one this process did not launch.
func checkFly(worker Worker) error {
	if worker.Rung != RungLaunch {
		if _, ours := flyMachines.Load(worker.Instance); !ours {
			return errFlyLaunchOnly(worker)
		}

		return nil
	}

	for _, field := range []struct {
		what, value string
		shape       *regexp.Regexp
	}{
		{"image", worker.Template, flyImageRef},
		{"region (three letters, as iad)", worker.Region, flyRegion},
		{"size (shared-cpu-Nx or performance-Nx)", worker.Size, flySizeShape},
		{"organization slug", worker.Org, flyOrgSlug},
	} {
		if !field.shape.MatchString(field.value) {
			return fmt.Errorf("%w %q: %q cannot name a Fly %s", ErrWorker, worker.URL, field.value, field.what)
		}
	}

	return nil
}

// flyGuest is the shape Fly's API takes; the preset names are flyctl's own table, which follows this rule.
type flyGuest struct {
	CPUKind  string `json:"cpu_kind"`
	CPUs     int    `json:"cpus"`
	MemoryMB int    `json:"memory_mb"`
}

func flyGuestFor(size string) flyGuest {
	parts := flySizeShape.FindStringSubmatch(size)
	if parts == nil {
		return flyGuest{}
	}

	cpus, _ := strconv.Atoi(parts[2])
	if parts[1] == "performance" {
		return flyGuest{CPUKind: "performance", CPUs: cpus, MemoryMB: cpus * 2048}
	}

	return flyGuest{CPUKind: "shared", CPUs: cpus, MemoryMB: cpus * 256}
}

// flyClient is Fly's Machines REST API plus the two GraphQL calls REST has no equal for: an organization's real slug, and an ssh certificate.
type flyClient struct {
	http          *http.Client
	base, graphql string
	authorization string
}

// flyAuthorization spells a token the way both APIs and the gateway read it: a macaroon is FlyV1, anything older is Bearer.
func flyAuthorization(token string) string {
	token = strings.TrimSpace(token)
	if strings.HasPrefix(token, "FlyV1 ") || strings.HasPrefix(token, "Bearer ") {
		return token
	}

	if strings.HasPrefix(token, "fm1") || strings.HasPrefix(token, "fm2_") {
		return "FlyV1 " + token
	}

	return "Bearer " + token
}

func flyFor(worker Worker) (*flyClient, error) {
	token := cmp.Or(os.Getenv("FLY_API_TOKEN"), os.Getenv("FLY_ACCESS_TOKEN"))
	if token == "" {
		return nil, fmt.Errorf("%w %q: no Fly token — set FLY_API_TOKEN to an organization token (fly tokens create org), since a deploy token cannot create the app each Machine lives in", ErrWorker, worker.URL)
	}

	// Its own bound, since a daemon's step may have no deadline.
	return &flyClient{
		http:          &http.Client{Timeout: dialTimeout, Transport: httpspan.Transport(nil, httpspan.Path)},
		base:          strings.TrimSuffix(flyBaseURL, "/"),
		graphql:       flyGraphQLURL,
		authorization: flyAuthorization(token),
	}, nil
}

// flyAPIError is a non-2xx answer, with the message Fly put in its body.
type flyAPIError struct {
	method, path string
	status       int
	message      string
}

func (e *flyAPIError) Error() string {
	return fmt.Sprintf("%s %s: %d %s", e.method, e.path, e.status, e.message)
}

func flyStatus(err error, status int) bool {
	var apiErr *flyAPIError

	return errors.As(err, &apiErr) && apiErr.status == status
}

func (c *flyClient) send(ctx context.Context, method, address, path string, in, out any) error {
	var body io.Reader

	if in != nil {
		encoded, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("encoding %s %s: %w", method, path, err)
		}

		body = bytes.NewReader(encoded)
	}

	request, err := http.NewRequestWithContext(ctx, method, address, body)
	if err != nil {
		return fmt.Errorf("building %s %s: %w", method, path, err)
	}

	request.Header.Set("Authorization", c.authorization)
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "steps")

	if in != nil {
		request.Header.Set("Content-Type", "application/json")
	}

	response, err := c.http.Do(request)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}

	defer func() { _ = response.Body.Close() }()

	if response.StatusCode/100 != 2 {
		var refusal struct {
			Error string `json:"error"`
		}

		_ = json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&refusal)

		return &flyAPIError{method: method, path: path, status: response.StatusCode, message: cmp.Or(refusal.Error, http.StatusText(response.StatusCode))}
	}

	if out == nil {
		return nil
	}

	err = json.NewDecoder(response.Body).Decode(out)
	if err != nil {
		return fmt.Errorf("reading %s %s: %w", method, path, err)
	}

	return nil
}

func (c *flyClient) call(ctx context.Context, method, path string, in, out any) error {
	return c.send(ctx, method, c.base+path, path, in, out)
}

var errFlyGraphQL = errors.New("the Fly GraphQL API refused")

// query runs one GraphQL document; a refusal there is a 200 with errors, so the status alone proves nothing.
func (c *flyClient) query(ctx context.Context, document string, variables map[string]any, out any) error {
	var answer struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}

	err := c.send(ctx, http.MethodPost, c.graphql, "/graphql", map[string]any{"query": document, "variables": variables}, &answer)
	if err != nil {
		return err
	}

	if len(answer.Errors) > 0 {
		return fmt.Errorf("%w: %s", errFlyGraphQL, answer.Errors[0].Message)
	}

	err = json.Unmarshal(answer.Data, out)
	if err != nil {
		return fmt.Errorf("reading the GraphQL answer: %w", err)
	}

	return nil
}

// flyOrg is an organization as the two APIs name it: GraphQL wants the id, and the gateway and REST want the real slug, which "personal" is only an alias for.
type flyOrg struct {
	ID      string `json:"id"`
	RawSlug string `json:"rawSlug"`
}

func (c *flyClient) org(ctx context.Context, slug string) (flyOrg, error) {
	var answer struct {
		Organization *flyOrg `json:"organization"`
	}

	err := c.query(ctx, `query($slug: String!) { organization(slug: $slug) { id rawSlug } }`, map[string]any{"slug": slug}, &answer)
	if err != nil {
		return flyOrg{}, fmt.Errorf("asking Fly about organization %q: %w", slug, err)
	}

	if answer.Organization == nil || answer.Organization.ID == "" || answer.Organization.RawSlug == "" {
		return flyOrg{}, fmt.Errorf("%w: the token cannot see an organization named %q", errFlyGraphQL, slug)
	}

	return *answer.Organization, nil
}

// certificate has Fly sign this process's ssh key for one app, the only login its built-in ssh server accepts.
func (c *flyClient) certificate(ctx context.Context, org flyOrg, app string, key ssh.PublicKey) (*ssh.Certificate, error) {
	var answer struct {
		Issue struct {
			Certificate string `json:"certificate"`
		} `json:"issueCertificate"`
	}

	err := c.query(ctx, `mutation($input: IssueCertificateInput!) { issueCertificate(input: $input) { certificate } }`, map[string]any{"input": map[string]any{
		"organizationId": org.ID,
		"principals":     []string{flyUser},
		"appNames":       []string{app},
		"publicKey":      strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))),
		"validHours":     flyCertHours,
	}}, &answer)
	if err != nil {
		return nil, fmt.Errorf("asking Fly for an ssh certificate for %s: %w", app, err)
	}

	parsed, _, _, _, err := ssh.ParseAuthorizedKey([]byte(answer.Issue.Certificate))
	if err != nil {
		return nil, fmt.Errorf("reading Fly's ssh certificate for %s: %w", app, err)
	}

	certificate, ok := parsed.(*ssh.Certificate)
	if !ok {
		return nil, fmt.Errorf("%w: issueCertificate answered with a %s, not a certificate", errFlyGraphQL, parsed.Type())
	}

	return certificate, nil
}

type flyMount struct {
	Volume string `json:"volume"`
	Path   string `json:"path"`
}

type flyConfig struct {
	Image string `json:"image"`
	Init  struct {
		Cmd []string `json:"cmd"`
	} `json:"init"`
	Guest   flyGuest   `json:"guest"`
	Mounts  []flyMount `json:"mounts"`
	Restart struct {
		Policy string `json:"policy"`
	} `json:"restart"`
	Metadata map[string]string `json:"metadata"`
}

// flyMachineInfo is the slice of the API's Machine object steps reads.
type flyMachineInfo struct {
	ID        string     `json:"id"`
	State     string     `json:"state"`
	Region    string     `json:"region"`
	PrivateIP string     `json:"private_ip"`
	Created   string     `json:"created_at"`
	Config    *flyConfig `json:"config"`
}

func (c *flyClient) createApp(ctx context.Context, name, org string) error {
	return c.call(ctx, http.MethodPost, "/v1/apps", map[string]any{"app_name": name, "org_slug": org, "network": name}, nil)
}

// deleteApp takes the Machine and its volume with it, which is why each launch gets an app of its own: one call gives everything back. A 404 is the outcome it wanted.
func (c *flyClient) deleteApp(name string) func(context.Context) error {
	return func(ctx context.Context) error {
		err := c.call(ctx, http.MethodDelete, "/v1/apps/"+name+"?force=true", nil, nil)
		if err != nil && !flyStatus(err, http.StatusNotFound) {
			return fmt.Errorf("deleting app %s: %w", name, err)
		}

		return nil
	}
}

func (c *flyClient) createVolume(ctx context.Context, app, region string, sizeGB int, guest flyGuest) (string, error) {
	var answer struct {
		ID string `json:"id"`
	}

	// A Machine is pinned to the host its volume lands on, so the volume has to be asked for where that Machine's shape still fits.
	err := c.call(ctx, http.MethodPost, "/v1/apps/"+app+"/volumes", map[string]any{
		"name": flyVolume, "region": region, "size_gb": sizeGB, "compute": guest, "auto_backup_enabled": false,
	}, &answer)
	if err != nil {
		return "", err
	}

	if answer.ID == "" {
		return "", errors.New("the API answered with no volume id")
	}

	return answer.ID, nil
}

func (c *flyClient) createMachine(ctx context.Context, app, region string, config flyConfig) (*flyMachineInfo, error) {
	var machine flyMachineInfo

	err := c.call(ctx, http.MethodPost, "/v1/apps/"+app+"/machines", map[string]any{"region": region, "config": config}, &machine)
	if err != nil {
		return nil, err
	}

	if machine.ID == "" || machine.PrivateIP == "" {
		return nil, errors.New("the API answered with no Machine id or private address")
	}

	return &machine, nil
}

func (c *flyClient) machine(ctx context.Context, app, id string) (*flyMachineInfo, error) {
	var machine flyMachineInfo

	err := c.call(ctx, http.MethodGet, "/v1/apps/"+app+"/machines/"+id, nil, &machine)
	if err != nil {
		return nil, err
	}

	return &machine, nil
}

func flyAppName() (string, error) {
	suffix := make([]byte, 8)

	_, err := rand.Read(suffix)
	if err != nil {
		return "", fmt.Errorf("naming a Fly app: %w", err)
	}

	return flyAppPrefix + hex.EncodeToString(suffix), nil
}

// flyMetadata are launchLabels and the owner stamp, which Fly keeps on the Machine as plain metadata.
func flyMetadata(ctx context.Context, worker Worker) map[string]string {
	labels := worker.launchLabels()
	if owner := ownerOf(ctx); owner != "" {
		labels[labelOwner] = stamp(owner, RungLaunch, time.Now())
	}

	return labels
}

// acquireFly creates an app, a volume and a Machine, waits for the Machine to start, and deletes the app at release.
func acquireFly(ctx context.Context, worker Worker) (Worker, func(context.Context) error, error) {
	if !worker.needsAcquisition() {
		return worker, nil, nil
	}

	api, err := flyFor(worker)
	if err != nil {
		return Worker{}, nil, err
	}

	org, err := api.org(ctx, worker.Org)
	if err != nil {
		return Worker{}, nil, fmt.Errorf("%w %q: %w", ErrWorker, worker.URL, err)
	}

	app, err := flyAppName()
	if err != nil {
		return Worker{}, nil, err
	}

	guest := flyGuestFor(worker.Size)

	// Named before the money is spent.
	events.Note(ctx, events.NoteInfo, fmt.Sprintf("worker %s: creating Fly app %s (%s, %s with %d GB in %s)", worker.URL, app, worker.Template, worker.Size, worker.Disk, worker.Region))

	// Not the caller's context: cancelled once Fly has accepted, a create errors with nothing to name what it made. Bounded instead, and every failure deletes the app by the name chosen here.
	createCtx, cancelCreate := context.WithTimeout(context.WithoutCancel(ctx), acquireTimeout)
	defer cancelCreate()

	remove := api.deleteApp(app)

	machine, err := flyCreate(createCtx, api, worker, app, org.RawSlug, guest, flyMetadata(ctx, worker))
	if err == nil {
		err = flyWaitStarted(ctx, api, worker, app, machine.ID)
	}

	if err != nil {
		//nolint:contextcheck // as cleanupAfterFailure: the caller's context may be the problem
		cleanupAfterFailure(worker, app, "venue.delete_failed", remove)

		return Worker{}, nil, err
	}

	held := &flyMachine{app: app, id: machine.ID, org: org.RawSlug, address: net.JoinHostPort(machine.PrivateIP, "22")}
	flyMachines.Store(app, held)

	release := cleanupRelease(worker, app, "deleting", "deleted", func(ctx context.Context) error {
		held.closeTunnel()

		err := remove(ctx)
		if err == nil {
			flyMachines.Delete(app)
		}

		return err
	})

	events.Note(ctx, events.NoteInfo, fmt.Sprintf("worker %s: launched Machine %s in app %s", worker.URL, machine.ID, app))

	return worker.asStatic(app), release, nil
}

func flyCreate(ctx context.Context, api *flyClient, worker Worker, app, org string, guest flyGuest, metadata map[string]string) (*flyMachineInfo, error) {
	err := api.createApp(ctx, app, org)
	if err != nil {
		return nil, fmt.Errorf("creating a Fly app for %q: %w", worker.URL, err)
	}

	volume, err := api.createVolume(ctx, app, worker.Region, worker.Disk, guest)
	if err != nil {
		return nil, fmt.Errorf("creating a %d GB volume in %s for %q: %w", worker.Disk, worker.Region, worker.URL, err)
	}

	config := flyConfig{Image: worker.Template, Guest: guest, Mounts: []flyMount{{Volume: volume, Path: "/var/lib/docker"}}, Metadata: metadata}
	config.Init.Cmd = []string{"dockerd", "--host=unix:///var/run/docker.sock", "--host=tcp://" + flyDaemon}
	config.Restart.Policy = "no"

	machine, err := api.createMachine(ctx, app, worker.Region, config)
	if err != nil {
		return nil, fmt.Errorf("creating a %s Machine in %s for %q: %w", worker.Size, worker.Region, worker.URL, err)
	}

	return machine, nil
}

// flyWaitStarted polls, because Fly's own wait call is cut off at 60 seconds whatever is asked.
func flyWaitStarted(ctx context.Context, api *flyClient, worker Worker, app, id string) error {
	err := pollUntil(ctx, acquireTimeout, flyReadyPoll, func(ctx context.Context) (bool, error) {
		machine, err := api.machine(ctx, app, id)
		if err != nil {
			return false, fmt.Errorf("waiting for Machine %s for %q: %w", id, worker.URL, err)
		}

		switch machine.State {
		case "created", "starting":
			return false, nil
		case "started":
			return true, nil
		default:
			return false, fmt.Errorf("%w %q: Machine %s went to %s while being acquired", ErrWorker, worker.URL, id, machine.State)
		}
	})

	return waitingFor(err, worker, "Machine "+id)
}

func (m *flyMachine) closeTunnel() {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.tunnel != nil {
		_ = m.tunnel.Close()
		m.tunnel = nil
	}
}

// drop discards a tunnel a dial just failed through, unless another dial already replaced it, so the next one opens afresh: a tunnel whose path died says nothing until its next refresh.
func (m *flyMachine) drop(failed flyTunnel) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.tunnel == failed {
		_ = failed.Close()
		m.tunnel = nil
	}
}

// live hands back the Machine's tunnel, opened on first use and again once the gateway has let the old one lapse.
func (m *flyMachine) live(ctx context.Context, api *flyClient) (flyTunnel, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.tunnel != nil {
		select {
		case <-m.tunnel.Dead():
			_ = m.tunnel.Close()
			m.tunnel = nil
		default:
			return m.tunnel, nil
		}
	}

	tunnel, err := flyOpenTunnel(ctx, flydial.Options{Gateway: flyGateway, Authorization: api.authorization, OrgSlug: m.org, NetworkName: m.app})
	if err != nil {
		return nil, fmt.Errorf("opening a tunnel into app %s: %w", m.app, err)
	}

	m.tunnel = tunnel

	return tunnel, nil
}

// trust pins whichever host key the Machine first offers. Fly attests none, so what vouches for the first one is the tunnel: only this organization's token reaches that private address.
func (m *flyMachine) trust(_ string, remote net.Addr, key ssh.PublicKey) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.hostKey == nil {
		m.hostKey = key

		return nil
	}

	if !bytes.Equal(m.hostKey.Marshal(), key.Marshal()) {
		return fmt.Errorf("%w: %s offered %s, and this Machine first offered %s", errHostKeyMismatch, remote, ssh.FingerprintSHA256(key), ssh.FingerprintSHA256(m.hostKey))
	}

	return nil
}

// flySSHClient reaches a launched Machine's ssh server. Until docker has answered once, every failure is waited out inside flyReadyTimeout: a Machine reports started before its ssh server and dockerd listen.
func flySSHClient(ctx context.Context, worker Worker) (*ssh.Client, error) {
	value, ok := flyMachines.Load(worker.Instance)
	if !ok {
		return nil, errFlyLaunchOnly(worker)
	}

	machine := value.(*flyMachine) //nolint:forcetypeassert // this map holds one type

	api, err := flyFor(worker)
	if err != nil {
		return nil, err
	}

	if machine.ready.Load() {
		return flyConnect(ctx, api, worker, machine)
	}

	return flyAwaitDocker(ctx, api, worker, machine)
}

func flyAwaitDocker(ctx context.Context, api *flyClient, worker Worker, machine *flyMachine) (*ssh.Client, error) {
	deadline := time.Now().Add(flyReadyTimeout)

	for {
		client, err := flyConnect(ctx, api, worker, machine)
		if err == nil {
			err = flyDockerAnswers(client)
			if err == nil {
				machine.ready.Store(true)

				return client, nil
			}

			_ = client.Close()
		}

		if ctx.Err() != nil {
			return nil, fmt.Errorf("waiting for docker on Machine %s for %q: %w", machine.id, worker.URL, context.Cause(ctx))
		}

		if errors.Is(err, errHostKeyMismatch) || errors.Is(err, errFlyGraphQL) || time.Now().After(deadline) {
			return nil, fmt.Errorf("%w %q: docker never answered on Machine %s in app %s — the image must run dockerd, as the default %s does: %w", ErrWorker, worker.URL, machine.id, machine.app, flyDefaultImage, err)
		}

		select {
		case <-time.After(flyReadyPoll):
		case <-ctx.Done():
		}
	}
}

func flyConnect(ctx context.Context, api *flyClient, worker Worker, machine *flyMachine) (*ssh.Client, error) {
	signer, err := flySigner(ctx, api, machine)
	if err != nil {
		return nil, err
	}

	tunnel, err := machine.live(ctx, api)
	if err != nil {
		return nil, err
	}

	dialCtx, cancel := context.WithTimeout(ctx, flyDialTimeout)
	defer cancel()

	conn, err := tunnel.DialContext(dialCtx, "tcp", machine.address)
	if err != nil {
		// A booting Machine refuses at once, through a working tunnel; only silence, or a refusal from one that has answered before, blames the tunnel.
		if machine.ready.Load() || dialCtx.Err() != nil {
			machine.drop(tunnel)
		}

		return nil, fmt.Errorf("worker %q: reaching Machine %s in app %s: %w", worker.URL, machine.id, machine.app, err)
	}

	client, err := sshHandshake(conn, machine.address, &ssh.ClientConfig{
		User:            flyUser,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: machine.trust,
		Timeout:         dialTimeout,
	})
	if err != nil {
		return nil, fmt.Errorf("connecting to Machine %s in app %s for %q: %w", machine.id, machine.app, worker.URL, err)
	}

	return client, nil
}

// flyCerts caches one certificate per app, because each is a GraphQL call and a job redials many times.
var flyCerts sync.Map //nolint:gochecknoglobals // per-process cache of short-lived certificates

type flyCert struct {
	signer  ssh.Signer
	expires time.Time
}

func flySigner(ctx context.Context, api *flyClient, machine *flyMachine) (ssh.Signer, error) {
	if cached, ok := flyCerts.Load(machine.app); ok {
		cert := cached.(flyCert) //nolint:forcetypeassert // this map holds one type
		if time.Until(cert.expires) > 5*time.Minute {
			return cert.signer, nil
		}
	}

	identity, err := sshIdentity()
	if err != nil {
		return nil, err
	}

	org, err := api.org(ctx, machine.org)
	if err != nil {
		return nil, err
	}

	certificate, err := api.certificate(ctx, org, machine.app, identity.PublicKey())
	if err != nil {
		return nil, err
	}

	signer, err := ssh.NewCertSigner(certificate, identity)
	if err != nil {
		return nil, fmt.Errorf("pairing Fly's certificate with this process's key: %w", err)
	}

	flyCerts.Store(machine.app, flyCert{signer: signer, expires: time.Unix(int64(certificate.ValidBefore), 0)}) //nolint:gosec // a certificate's expiry fits an int64 for the next 290 billion years

	return signer, nil
}

var errFlyDockerSilent = errors.New("dockerd did not answer its ping")

// flyDockerAnswers pings the daemon over the same TCP forward the engine API will ride.
func flyDockerAnswers(client *ssh.Client) error {
	conn, err := client.Dial("tcp", flyDaemon)
	if err != nil {
		return fmt.Errorf("%w: %w", errFlyDockerSilent, err)
	}

	defer func() { _ = conn.Close() }()

	_ = conn.SetDeadline(time.Now().Add(dialTimeout))

	_, err = io.WriteString(conn, "GET /_ping HTTP/1.0\r\n\r\n")
	if err != nil {
		return fmt.Errorf("%w: %w", errFlyDockerSilent, err)
	}

	answer, err := io.ReadAll(io.LimitReader(conn, 4<<10))
	if err != nil && len(answer) == 0 {
		return fmt.Errorf("%w: %w", errFlyDockerSilent, err)
	}

	if !bytes.HasPrefix(answer, []byte("HTTP/1.0 200")) && !bytes.HasPrefix(answer, []byte("HTTP/1.1 200")) {
		return fmt.Errorf("%w: %q", errFlyDockerSilent, string(bytes.SplitN(answer, []byte("\r\n"), 2)[0]))
	}

	return nil
}

// flySizeOf is flyGuestFor backwards, so a Machine found at a sweep is compared with a mapping by the name the mapping used.
func flySizeOf(guest flyGuest) string {
	if guest.CPUKind == "performance" {
		return "performance-" + strconv.Itoa(guest.CPUs) + "x"
	}

	return "shared-cpu-" + strconv.Itoa(guest.CPUs) + "x"
}

func (c *flyClient) apps(ctx context.Context, org string) ([]string, error) {
	var answer struct {
		Apps []struct {
			Name string `json:"name"`
		} `json:"apps"`
	}

	err := c.call(ctx, http.MethodGet, "/v1/apps?org_slug="+url.QueryEscape(org), nil, &answer)
	if err != nil {
		return nil, fmt.Errorf("listing apps in %s: %w", org, err)
	}

	names := make([]string, 0, len(answer.Apps))
	for _, app := range answer.Apps {
		names = append(names, app.Name)
	}

	return names, nil
}

// flySweepable are the states a Machine bills compute in.
var flySweepable = map[string]bool{"created": true, "starting": true, "started": true} //nolint:gochecknoglobals // a constant set

// sweepFly is the startup sweep in one organization and region. Metadata is writable by anyone holding the token, so an app is this daemon's only when its Machine also has the image and size a mapping here launches.
func sweepFly(ctx context.Context, owner string, worker Worker, workers []Worker) error {
	api, err := flyFor(worker)
	if err != nil {
		return err
	}

	org, err := api.org(ctx, worker.Org)
	if err != nil {
		return err
	}

	shapes := map[string]bool{}

	for _, one := range workers {
		if one.Rung == RungLaunch {
			shapes[one.Template+"/"+one.Size] = true
		}
	}

	return sweep(ctx, owner, sweepTarget{
		worker:   worker,
		parked:   map[string]bool{},
		launched: func(one ownedInstance) bool { return shapes[one.template] },
		list: func(ctx context.Context) ([]ownedInstance, error) {
			return api.stamped(ctx, org.RawSlug, worker.Region)
		},
		park:   api.deleteApp,
		remove: api.deleteApp,
	})
}

// stamped lists the stamped Machines of every steps- app in one organization and region.
func (c *flyClient) stamped(ctx context.Context, org, region string) ([]ownedInstance, error) {
	names, err := c.apps(ctx, org)
	if err != nil {
		return nil, err
	}

	var owned []ownedInstance

	for _, name := range names {
		if !strings.HasPrefix(name, flyAppPrefix) {
			continue
		}

		var machines []flyMachineInfo

		err := c.call(ctx, http.MethodGet, "/v1/apps/"+name+"/machines", nil, &machines)
		if err != nil {
			return nil, fmt.Errorf("listing Machines in %s: %w", name, err)
		}

		for _, machine := range machines {
			if one, ok := flyOwned(name, machine, region); ok {
				owned = append(owned, one)
			}
		}
	}

	return owned, nil
}

// flyOwned reads a Machine's stamp, creation and shape, named by its app because the app is what gets deleted. Created is its start: steps never stops a Machine.
func flyOwned(app string, machine flyMachineInfo, region string) (ownedInstance, bool) {
	if !flySweepable[machine.State] || machine.Region != region || machine.Config == nil {
		return ownedInstance{}, false
	}

	value, stamped := machine.Config.Metadata[labelOwner]
	if !stamped {
		return ownedInstance{}, false
	}

	// Unparseable is the zero time, which no stamp owns.
	created, _ := time.Parse(time.RFC3339, machine.Created)

	return ownedInstance{name: app, stamp: value, started: created, template: machine.Config.Image + "/" + flySizeOf(machine.Config.Guest)}, true
}
