package venue

// The fly:// venue, launch only: a Fly Machine running dockerd, created for a job in an app and private network of its own and deleted with them. Fly's ssh server refuses unix-socket forwards, so the daemon listens on the Machine's loopback and is reached by a TCP forward, through a WireGuard tunnel the API token alone opens.

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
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
	// flyVolumePrefix marks a volume in a shared app as one steps made: a volume has no metadata, so its name is all a sweep can read.
	flyVolumePrefix = "steps_"
	flyCertHours    = 1
)

var (
	flySizeShape = regexp.MustCompile(`^(shared-cpu|performance)-([0-9]{1,2})x$`)
	flyRegion    = regexp.MustCompile(`^[a-z]{3}$`)
	flyOrgSlug   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	flyImageRef  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._/:@-]{0,254}$`)
	flyMachineID = regexp.MustCompile(`^[0-9a-f]{8,32}$`)
	// flyLaunchedApp is exactly what flyAppName produces, and the only app the org sweep may delete.
	flyLaunchedApp = regexp.MustCompile(`^steps-[0-9a-f]{16}$`)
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
	flyVolumeWait  = time.Minute
	// flyVolumeRetry spaces a daemon's later tries at a volume Fly held past flyVolumeWait.
	flyVolumeRetry = 5 * time.Minute
)

// flyOrphanAge is how long a volume may sit with no Machine before it is a leftover: a launch attaches its volume seconds after creating it, and gives up inside acquireTimeout.
const flyOrphanAge = 15 * time.Minute

// flyTunnel is the slice of flydial.Tunnel the venue uses, so a test dials a local sshd instead.
type flyTunnel interface {
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
	Dead() <-chan struct{}
	Close() error
}

// flyMachine is what this process knows about a Machine it launched: Fly keeps none of the connection state, and the ssh host key changes on every boot.
type flyMachine struct {
	app, id, org string
	// network is the private network the app was created on, which the tunnel has to ask for by name.
	network string
	address string

	mu      sync.Mutex
	tunnel  flyTunnel
	hostKey ssh.PublicKey
	ready   atomic.Bool
}

// flyMachines maps a launched Machine's instance name to its flyMachine, from create until it is deleted: its own app's name, or under ?app= its Machine id.
var flyMachines sync.Map //nolint:gochecknoglobals // per-process memory of the Machines this process launched

// applyFly reads fly://launch/[image]. Anything else is the URL a launched Machine resolved to, which checkFly admits only for one this process launched.
func applyFly(worker Worker, parsed *url.URL) (Worker, error) {
	if parsed.User != nil {
		return Worker{}, fmt.Errorf("%w %q: fly:// logs in as %s with a certificate Fly issues, so a username cannot be chosen", ErrWorker, worker.URL, flyUser)
	}

	switch parsed.Host {
	case string(RungLaunch):
		worker.Rung = RungLaunch
		worker.Template = cmp.Or(strings.TrimPrefix(parsed.Path, "/"), flyDefaultImage)
	case string(RungStopped):
		worker.Rung = RungStopped
		worker.Instance = strings.TrimPrefix(parsed.Path, "/")
	default:
		if parsed.Path != "" {
			return Worker{}, errFlyLaunchOnly(worker)
		}

		worker.Instance = parsed.Host
	}

	return worker, nil
}

// flyDefaults fills only what is absent: an empty ?region= is an unset shell variable, refused by checkFly rather than read as the default.
func flyDefaults(worker Worker, query url.Values) (Worker, error) {
	if worker.Rung == RungStopped {
		return flyParked(worker, query)
	}

	if worker.Rung != RungLaunch {
		return worker, nil
	}

	worker, err := flyAppOrOrg(worker, query)
	if err != nil {
		return Worker{}, err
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

// flyAppOrOrg reads where a launch goes: ?app= names an existing app, which already has an organization, and otherwise ?org= names where each Machine's own app is created.
func flyAppOrOrg(worker Worker, query url.Values) (Worker, error) {
	worker.Org, worker.App = query.Get("org"), query.Get("app")

	switch {
	case query.Has("app") && query.Has("org"):
		return Worker{}, fmt.Errorf("%w %q: app= names an app that already belongs to an organization, so org= cannot be chosen with it", ErrWorker, worker.URL)
	case query.Has("app") && !flyOrgSlug.MatchString(worker.App):
		return Worker{}, fmt.Errorf("%w %q: %q cannot name a Fly app", ErrWorker, worker.URL, worker.App)
	case !query.Has("app") && !query.Has("org"):
		worker.Org = flyDefaultOrg
	}

	return worker, nil
}

// flyParked reads fly://stopped/<machine>?app=: the app is how the Machine is found, and its shape was decided when it was created.
func flyParked(worker Worker, query url.Values) (Worker, error) {
	for _, key := range []string{"org", "region", "size", "disk"} {
		if query.Has(key) {
			return Worker{}, fmt.Errorf("%w %q: %s= shapes a Machine steps creates, and a parked one already has its shape and its place", ErrWorker, worker.URL, key)
		}
	}

	worker.App = query.Get("app")

	return worker, nil
}

func errFlyLaunchOnly(worker Worker) error {
	return fmt.Errorf("%w %q: fly:// launches a Machine (fly://launch/[image]) or starts a parked one (fly://stopped/<machine id>?app=<app>) — one that is already running cannot be named, because its address and ssh host key live in the process that started it", ErrWorker, worker.URL)
}

// checkFly refuses a fly:// mapping that can never create a Machine, or a static one this process did not launch.
func checkFly(worker Worker) error {
	if worker.Rung == RungStopped {
		if !flyMachineID.MatchString(worker.Instance) {
			return fmt.Errorf("%w %q: %q cannot name a Fly Machine — its id, as fly machine list prints it", ErrWorker, worker.URL, worker.Instance)
		}

		if !flyOrgSlug.MatchString(worker.App) {
			return fmt.Errorf("%w %q: a parked Machine is found through its app, as fly://stopped/%s?app=<app>", ErrWorker, worker.URL, worker.Instance)
		}

		return errFlyAppNamedLikeOurs(worker)
	}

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
		// The app owns the organization under ?app=, so there is no slug to judge.
		if field.shape == flyOrgSlug && worker.App != "" {
			continue
		}

		if !field.shape.MatchString(field.value) {
			return fmt.Errorf("%w %q: %q cannot name a Fly %s", ErrWorker, worker.URL, field.value, field.what)
		}
	}

	return errFlyAppNamedLikeOurs(worker)
}

// errFlyAppNamedLikeOurs refuses an operator's app that the org sweep would take for one steps created and delete whole.
func errFlyAppNamedLikeOurs(worker Worker) error {
	if !flyLaunchedApp.MatchString(worker.App) {
		return nil
	}

	return fmt.Errorf("%w %q: %q has the name steps gives an app it creates for each Machine, and a daemon's start-up sweep deletes such an app whole — give the shared app another name", ErrWorker, worker.URL, worker.App)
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
		return nil, fmt.Errorf("%w %q: no Fly token — set FLY_API_TOKEN to an organization token (fly tokens create org), or with ?app= to a deploy token for that app (fly tokens create deploy)", ErrWorker, worker.URL)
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

// flyGone is a 404: for a delete, the outcome it wanted.
func flyGone(err error) bool {
	var apiErr *flyAPIError

	return errors.As(err, &apiErr) && apiErr.status == http.StatusNotFound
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

	request, err := http.NewRequestWithContext(ctx, method, address, body) //nolint:gosec // G704: the host is Fly's own, fixed; the path carries only names checkFly has held to a shape
	if err != nil {
		return fmt.Errorf("building %s %s: %w", method, path, err)
	}

	request.Header.Set("Authorization", c.authorization)
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "steps")

	if in != nil {
		request.Header.Set("Content-Type", "application/json")
	}

	response, err := c.http.Do(request) //nolint:gosec // G704: as the request above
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
	Events    []flyEvent `json:"events,omitempty"`
}

type flyEvent struct {
	Type      string `json:"type"`
	Timestamp int64  `json:"timestamp"`
}

// flyStarted is when a Machine last started, which is what an owner stamp is held against; one that reports no start has only its creation.
func flyStarted(machine flyMachineInfo) time.Time {
	var latest int64

	for _, event := range machine.Events {
		if event.Type == "start" {
			latest = max(latest, event.Timestamp)
		}
	}

	if latest != 0 {
		return time.UnixMilli(latest)
	}

	// Unparseable is the zero time, which no stamp owns.
	created, _ := time.Parse(time.RFC3339, machine.Created)

	return created
}

func (c *flyClient) start(ctx context.Context, app, id string) error {
	return c.call(ctx, http.MethodPost, "/v1/apps/"+app+"/machines/"+id+"/start", nil, nil)
}

// setOwner writes the owner stamp into a Machine's metadata, or with no value takes it out.
func (c *flyClient) setOwner(ctx context.Context, app, id, value string) error {
	path := "/v1/apps/" + app + "/machines/" + id + "/metadata/" + labelOwner
	if value == "" {
		return c.call(ctx, http.MethodDelete, path, nil, nil)
	}

	return c.call(ctx, http.MethodPost, path, map[string]string{"value": value}, nil)
}

func (c *flyClient) createApp(ctx context.Context, name, org string) error {
	return c.call(ctx, http.MethodPost, "/v1/apps", map[string]any{"app_name": name, "org_slug": org, "network": name}, nil)
}

// deleteApp takes the Machine and its volume with it, which is why each launch gets an app of its own: one call gives everything back. A 404 is the outcome it wanted.
func (c *flyClient) deleteApp(name string) func(context.Context) error {
	return func(ctx context.Context) error {
		err := c.call(ctx, http.MethodDelete, "/v1/apps/"+name+"?force=true", nil, nil)
		if err != nil && !flyGone(err) {
			return fmt.Errorf("deleting app %s: %w", name, err)
		}

		return nil
	}
}

// flyApp is the slice of the API's app object steps reads for an app it did not create.
type flyApp struct {
	Network      string `json:"network"`
	Organization struct {
		Slug string `json:"slug"`
	} `json:"organization"`
}

func (c *flyClient) app(ctx context.Context, name string) (flyApp, error) {
	var app flyApp

	err := c.call(ctx, http.MethodGet, "/v1/apps/"+name, nil, &app)

	return app, err
}

// flyVolumeInfo is the slice of the API's volume object the sweep reads.
type flyVolumeInfo struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	Created  string  `json:"created_at"`
	State    string  `json:"state"`
	Region   string  `json:"region"`
	Attached *string `json:"attached_machine_id"`
}

func (c *flyClient) volumes(ctx context.Context, app string) ([]flyVolumeInfo, error) {
	var volumes []flyVolumeInfo

	err := c.call(ctx, http.MethodGet, "/v1/apps/"+app+"/volumes", nil, &volumes)
	if err != nil {
		return nil, fmt.Errorf("listing volumes in %s: %w", app, err)
	}

	return volumes, nil
}

// deleteMachine gives back one Machine and its volume in an app that outlives them. Either id may be empty, for a launch that failed partway. A 404 is the outcome it wanted.
func (c *flyClient) deleteMachine(app, id, volume string) func(context.Context) error {
	return func(ctx context.Context) error {
		if id != "" {
			err := c.call(ctx, http.MethodDelete, "/v1/apps/"+app+"/machines/"+id+"?force=true", nil, nil)
			if err != nil && !flyGone(err) {
				return fmt.Errorf("destroying Machine %s in %s: %w", id, app, err)
			}
		}

		if volume == "" {
			return nil
		}

		var refused error

		// Fly answers a forced destroy before the Machine has let go of its volume, and refuses to delete the volume until it has.
		err := pollUntil(ctx, flyVolumeWait, flyReadyPoll, func(ctx context.Context) (bool, error) {
			refused = c.deleteVolume(ctx, app, volume)

			return refused == nil || flyGone(refused), nil
		})
		if err != nil {
			return &leftoverError{
				error: fmt.Errorf("deleting volume %s in %s, which bills until it is gone: %w", volume, app, errors.Join(err, refused)),
				what:  "volume " + volume,
				every: flyVolumeRetry,
				remove: func(ctx context.Context) error {
					err := c.deleteVolume(ctx, app, volume)
					if flyGone(err) {
						return nil
					}

					return err
				},
			}
		}

		return nil
	}
}

func (c *flyClient) deleteVolume(ctx context.Context, app, volume string) error {
	return c.call(ctx, http.MethodDelete, "/v1/apps/"+app+"/volumes/"+volume, nil, nil)
}

// removeMachine is deleteMachine for a Machine found by listing, whose volume has to be read off it first.
func (c *flyClient) removeMachine(app string) func(id string) func(context.Context) error {
	return func(id string) func(context.Context) error {
		return func(ctx context.Context) error {
			machine, err := c.machine(ctx, app, id)
			if flyGone(err) {
				return nil
			}

			if err != nil {
				return fmt.Errorf("reading Machine %s in %s: %w", id, app, err)
			}

			volume := ""
			if machine.Config != nil && len(machine.Config.Mounts) > 0 {
				volume = machine.Config.Mounts[0].Volume
			}

			return c.deleteMachine(app, id, volume)(ctx)
		}
	}
}

// flyVolumeName names a shared app's volumes after the daemon that made them, since a volume carries no metadata and one left without a Machine has nothing else to say whose it is.
func flyVolumeName(owner string) string {
	if owner == "" {
		return flyVolumePrefix + "run"
	}

	sum := sha256.Sum256([]byte(owner))

	return flyVolumePrefix + hex.EncodeToString(sum[:6])
}

func (c *flyClient) createVolume(ctx context.Context, app, name, region string, sizeGB int, guest flyGuest) (string, error) {
	var answer struct {
		ID string `json:"id"`
	}

	// A Machine is pinned to the host its volume lands on, so the volume has to be asked for where that Machine's shape still fits.
	err := c.call(ctx, http.MethodPost, "/v1/apps/"+app+"/volumes", map[string]any{
		"name": name, "region": region, "size_gb": sizeGB, "compute": guest, "auto_backup_enabled": false,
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

// flyPlace is where a launch goes: an app of its own that is deleted with it, or under ?app= one that outlives it.
type flyPlace struct {
	app, org, network string
	shared            bool
}

func (c *flyClient) place(ctx context.Context, worker Worker) (flyPlace, error) {
	if worker.App == "" {
		org, err := c.org(ctx, worker.Org)
		if err != nil {
			return flyPlace{}, fmt.Errorf("%w %q: %w", ErrWorker, worker.URL, err)
		}

		app, err := flyAppName()

		return flyPlace{app: app, org: org.RawSlug, network: app}, err
	}

	app, err := c.app(ctx, worker.App)
	if flyGone(err) {
		return flyPlace{}, fmt.Errorf("%w %q: the token sees no app named %s — create it once, as: fly apps create %s --network %s", ErrWorker, worker.URL, worker.App, worker.App, worker.App)
	}

	if err != nil {
		return flyPlace{}, fmt.Errorf("%w %q: reading app %s: %w", ErrWorker, worker.URL, worker.App, err)
	}

	org, err := c.org(ctx, app.Organization.Slug)
	if err != nil {
		return flyPlace{}, fmt.Errorf("%w %q: %w", ErrWorker, worker.URL, err)
	}

	return flyPlace{app: worker.App, org: org.RawSlug, network: app.Network, shared: true}, nil
}

// flyLaunched is what one launch has made so far, so a failure partway gives back exactly that.
type flyLaunched struct {
	volume  string
	machine *flyMachineInfo
}

func (l *flyLaunched) id() string {
	if l.machine == nil {
		return ""
	}

	return l.machine.ID
}

// acquireFly finds where the mapping puts its Machine, then launches one there or starts the parked one it names.
func acquireFly(ctx context.Context, worker Worker) (Worker, func(context.Context) error, error) {
	if !worker.needsAcquisition() {
		return worker, nil, nil
	}

	api, err := flyFor(worker)
	if err != nil {
		return Worker{}, nil, err
	}

	place, err := api.place(ctx, worker)
	if err != nil {
		return Worker{}, nil, err
	}

	if worker.Rung == RungStopped {
		return flyStartParked(ctx, api, worker, place)
	}

	return flyLaunch(ctx, api, worker, place)
}

// flyLaunch creates a volume and a Machine where place says, waits for the Machine to start, and gives back at release whatever it created.
func flyLaunch(ctx context.Context, api *flyClient, worker Worker, place flyPlace) (Worker, func(context.Context) error, error) {
	if place.shared {
		// Every launch into a shared app clears what earlier ones left, since a one-shot run that was killed has no daemon to come back for it.
		err := api.sweepVolumes(ctx, "", worker, false)
		if err != nil {
			slog.WarnContext(ctx, "worker.orphan_volumes", "worker", worker.URL, "app", place.app, "error", err)
		}
	}

	// Named before the money is spent.
	events.Note(ctx, events.NoteInfo, fmt.Sprintf("worker %s: creating a Machine in Fly app %s (%s, %s with %d GB in %s)", worker.URL, place.app, worker.Template, worker.Size, worker.Disk, worker.Region))

	// Not the caller's context: cancelled once Fly has accepted, a create errors with nothing to name what it made. Bounded instead, and every failure gives back what launched records.
	createCtx, cancelCreate := context.WithTimeout(context.WithoutCancel(ctx), acquireTimeout)
	defer cancelCreate()

	launched := &flyLaunched{}

	remove := api.deleteApp(place.app)
	if place.shared {
		remove = func(ctx context.Context) error {
			return api.deleteMachine(place.app, launched.id(), launched.volume)(ctx)
		}
	}

	err := flyCreate(createCtx, api, worker, place, launched, flyMetadata(ctx, worker), ownerOf(ctx))
	if err == nil {
		err = flyWaitStarted(ctx, api, worker, place.app, launched.id())
	}

	if err != nil {
		//nolint:contextcheck // as cleanupAfterFailure: the caller's context may be the problem
		cleanupAfterFailure(worker, place.app, "venue.delete_failed", remove)

		return Worker{}, nil, err
	}

	instance := place.app
	if place.shared {
		instance = launched.id()
	}

	held := &flyMachine{app: place.app, id: launched.id(), org: place.org, network: place.network, address: net.JoinHostPort(launched.machine.PrivateIP, "22")}
	flyMachines.Store(instance, held)

	release := cleanupRelease(worker, instance, "deleting", "deleted", func(ctx context.Context) error {
		held.closeTunnel()

		err := remove(ctx)
		if err == nil {
			flyMachines.Delete(instance)
		}

		return err
	})

	events.Note(ctx, events.NoteInfo, fmt.Sprintf("worker %s: launched Machine %s in app %s", worker.URL, launched.id(), place.app))

	return worker.asStatic(instance), release, nil
}

// flyStartParked starts a stopped Machine and stops it again when the job is done with it. One already running is used, and stopped only if this daemon's stamp says it started it: see adoptRunning.
func flyStartParked(ctx context.Context, api *flyClient, worker Worker, place flyPlace) (Worker, func(context.Context) error, error) {
	id := worker.Instance

	machine, err := flyAwaitParked(ctx, api, worker, place.app)
	if err != nil {
		return Worker{}, nil, err
	}

	// A new record for every start: each boot brings another ssh host key and a docker to wait for again.
	hold := func() {
		flyMachines.Store(id, &flyMachine{app: place.app, id: id, org: place.org, network: place.network, address: net.JoinHostPort(machine.PrivateIP, "22")})
	}

	switch machine.State {
	case "started", "starting":
		err = flyWaitStarted(ctx, api, worker, place.app, id)
		if err != nil {
			return Worker{}, nil, err
		}

		hold()

		if _, ours := ownedBy(ownerOf(ctx), flyStampOf(*machine), flyStarted(*machine)); ours {
			noteReclaimed(ctx, worker)

			return worker.asStatic(id), cleanupRelease(worker, id, "stopping", "parked", flyPark(api, worker, place.app, id, true)), nil
		}

		noteAdopted(ctx, worker)

		return worker.asStatic(id), nil, nil
	case "stopped", "suspended", "created":
	default:
		return Worker{}, nil, fmt.Errorf("%w %q: Machine %s is %s, which is not a state steps can start it from", ErrWorker, worker.URL, id, machine.State)
	}

	// Stamped before the start, so a crash between the two leaves a stamp with no start to match and never a start nobody owns.
	park := flyPark(api, worker, place.app, id, flyStamp(ctx, api, worker, place.app))

	err = api.start(ctx, place.app, id)
	if err == nil {
		err = flyWaitStarted(ctx, api, worker, place.app, id)
	}

	if err != nil {
		// Fly accepts a start before the Machine is up, so an error here can still be a Machine that is booting.
		//nolint:contextcheck // deliberately not the caller's context: its being cancelled is the likeliest reason to be here
		cleanupAfterFailure(worker, id, "venue.stop_failed", park)

		return Worker{}, nil, fmt.Errorf("starting Machine %s for %q: %w", id, worker.URL, err)
	}

	hold()
	events.Note(ctx, events.NoteInfo, fmt.Sprintf("worker %s: started Machine %s in app %s", worker.URL, id, place.app))

	return worker.asStatic(id), cleanupRelease(worker, id, "stopping", "parked", park), nil
}

// flyAwaitParked reads the Machine once any stop still in flight has finished: Fly refuses to start one that is on its way down.
func flyAwaitParked(ctx context.Context, api *flyClient, worker Worker, app string) (*flyMachineInfo, error) {
	var machine *flyMachineInfo

	err := pollUntil(ctx, acquireTimeout, flyReadyPoll, func(ctx context.Context) (bool, error) {
		var err error

		machine, err = api.machine(ctx, app, worker.Instance)
		if flyGone(err) {
			return false, fmt.Errorf("%w %q: app %s has no Machine %s", ErrWorker, worker.URL, app, worker.Instance)
		}

		if err != nil {
			return false, fmt.Errorf("reading Machine %s for %q: %w", worker.Instance, worker.URL, err)
		}

		return machine.State != "stopping" && machine.State != "suspending", nil
	})

	return machine, waitingFor(err, worker, "Machine "+worker.Instance)
}

func flyStampOf(machine flyMachineInfo) string {
	if machine.Config == nil {
		return ""
	}

	return machine.Config.Metadata[labelOwner]
}

// flyStamp marks a parked Machine as started by this daemon, and reports whether it did: a one-shot run has no owner to name.
func flyStamp(ctx context.Context, api *flyClient, worker Worker, app string) bool {
	owner := ownerOf(ctx)
	if owner == "" {
		return false
	}

	err := api.setOwner(ctx, app, worker.Instance, stamp(owner, RungStopped, time.Now()))
	if err != nil {
		ownerTagFailed(ctx, worker, worker.Instance, "stamping", err, flyDenied(err))

		return false
	}

	return true
}

func flyDenied(err error) bool {
	var apiErr *flyAPIError

	return errors.As(err, &apiErr) && (apiErr.status == http.StatusForbidden || apiErr.status == http.StatusUnauthorized)
}

// flyPark stops a Machine, after taking this daemon's stamp off one that carries it.
func flyPark(api *flyClient, worker Worker, app, id string, stamped bool) func(context.Context) error {
	stop := func(ctx context.Context) error {
		if held, ok := flyMachines.Load(id); ok {
			held.(*flyMachine).closeTunnel() //nolint:forcetypeassert // this map holds one type
		}

		err := api.call(ctx, http.MethodPost, "/v1/apps/"+app+"/machines/"+id+"/stop", map[string]any{}, nil)
		if err != nil {
			return fmt.Errorf("stopping Machine %s in %s: %w", id, app, err)
		}

		return nil
	}

	if !stamped {
		return stop
	}

	return untagThen(func(ctx context.Context) {
		err := api.setOwner(ctx, app, id, "")
		if err != nil {
			ownerTagFailed(ctx, worker, id, "unstamping", err, flyDenied(err))
		}
	}, stop)
}

func flyCreate(ctx context.Context, api *flyClient, worker Worker, place flyPlace, launched *flyLaunched, metadata map[string]string, owner string) error {
	guest, volumeName := flyGuestFor(worker.Size), flyVolume

	if place.shared {
		volumeName = flyVolumeName(owner)
	} else {
		err := api.createApp(ctx, place.app, place.org)
		if err != nil {
			return fmt.Errorf("creating a Fly app for %q: %w", worker.URL, err)
		}
	}

	var err error

	launched.volume, err = api.createVolume(ctx, place.app, volumeName, worker.Region, worker.Disk, guest)
	if err != nil {
		return fmt.Errorf("creating a %d GB volume in %s for %q: %w", worker.Disk, worker.Region, worker.URL, err)
	}

	config := flyConfig{Image: worker.Template, Guest: guest, Mounts: []flyMount{{Volume: launched.volume, Path: "/var/lib/docker"}}, Metadata: metadata}
	config.Init.Cmd = []string{"dockerd", "--host=unix:///var/run/docker.sock", "--host=tcp://" + flyDaemon}
	config.Restart.Policy = "no"

	launched.machine, err = api.createMachine(ctx, place.app, worker.Region, config)
	if err != nil {
		return fmt.Errorf("creating a %s Machine in %s for %q: %w", worker.Size, worker.Region, worker.URL, err)
	}

	return nil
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

	tunnel, err := flyOpenTunnel(ctx, flydial.Options{Gateway: flyGateway, Authorization: api.authorization, OrgSlug: m.org, NetworkName: m.network})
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

// sweepFly is the startup sweep in one region, once for each organization or shared app the mappings there name. Metadata is writable by anyone holding the token, so a Machine is this daemon's only when it also has the image and size a mapping here launches.
func sweepFly(ctx context.Context, owner string, worker Worker, workers []Worker) error {
	api, err := flyFor(worker)
	if err != nil {
		return err
	}

	places := map[string][]Worker{}

	for _, one := range workers {
		if one.needsAcquisition() {
			places[one.App+"/"+one.Org] = append(places[one.App+"/"+one.Org], one)
		}
	}

	var failures []error

	for _, key := range slices.Sorted(maps.Keys(places)) {
		here := places[key]
		if len(here) == 0 {
			continue
		}

		parked, shapes := map[string]bool{}, map[string]bool{}

		for _, one := range here {
			if one.Rung == RungStopped {
				parked[one.Instance] = true

				continue
			}

			shapes[one.Template+"/"+one.Size] = true
		}

		target := sweepTarget{worker: here[0], parked: parked, launched: func(one ownedInstance) bool { return shapes[one.template] }}

		if here[0].App != "" {
			failures = append(failures, api.sweepShared(ctx, owner, target))

			continue
		}

		failures = append(failures, api.sweepOrg(ctx, owner, target))
	}

	return errors.Join(failures...)
}

func (c *flyClient) sweepOrg(ctx context.Context, owner string, target sweepTarget) error {
	org, err := c.org(ctx, target.worker.Org)
	if err != nil {
		return err
	}

	target.list = func(ctx context.Context) ([]ownedInstance, error) {
		return c.stamped(ctx, org.RawSlug, target.worker.Region)
	}
	target.park, target.remove = c.deleteApp, c.deleteApp

	return sweep(ctx, owner, target)
}

// sweepShared gives back this daemon's Machines in an app that outlives them, then the volumes a crash left with no Machine, which nothing else would ever find.
func (c *flyClient) sweepShared(ctx context.Context, owner string, target sweepTarget) error {
	app, region := target.worker.App, target.worker.Region

	target.list = func(ctx context.Context) ([]ownedInstance, error) {
		var machines []flyMachineInfo

		err := c.call(ctx, http.MethodGet, "/v1/apps/"+app+"/machines", nil, &machines)
		if err != nil {
			return nil, fmt.Errorf("listing Machines in %s: %w", app, err)
		}

		var owned []ownedInstance

		for _, machine := range machines {
			if one, ok := flyOwned(machine.ID, machine, region); ok {
				owned = append(owned, one)
			}
		}

		return owned, nil
	}
	target.remove = c.removeMachine(app)
	target.park = func(id string) func(context.Context) error { return flyPark(c, target.worker, app, id, true) }

	return errors.Join(sweep(ctx, owner, target), c.sweepVolumes(ctx, owner, target.worker, true))
}

// flyLeftover is a volume no Machine holds that steps made and nothing will come back for: this daemon's own at its start, when nothing of its is in flight, and anybody's once it is older than any launch could still be attaching.
func flyLeftover(volume flyVolumeInfo, owner, region string, startup bool) bool {
	if volume.Region != region || (volume.Attached != nil && *volume.Attached != "") || strings.Contains(volume.State, "destroy") {
		return false
	}

	if startup && volume.Name == flyVolumeName(owner) {
		return true
	}

	created, err := time.Parse(time.RFC3339, volume.Created)

	return err == nil && strings.HasPrefix(volume.Name, flyVolumePrefix) && time.Since(created) > flyOrphanAge
}

// sweepVolumes deletes the leftover volumes in a shared app. At a daemon's start it waits out a volume Fly still counts attached; before a launch it asks once, so a stuck volume cannot hold up a job.
func (c *flyClient) sweepVolumes(ctx context.Context, owner string, worker Worker, startup bool) error {
	app, region := worker.App, worker.Region

	volumes, err := c.volumes(ctx, app)
	failures := []error{err}

	for _, volume := range volumes {
		// Fly lists a deleted volume for a while, in a state named for its destruction, and refuses to delete it twice.
		if !flyLeftover(volume, owner, region, startup) {
			continue
		}

		remove := c.deleteMachine(app, "", volume.ID)
		if !startup {
			remove = func(ctx context.Context) error { return c.deleteVolume(ctx, app, volume.ID) }
		}

		err := giveBack(ctx, remove)
		if err != nil {
			failures = append(failures, err)

			continue
		}

		slog.InfoContext(ctx, "worker.swept", "volume", volume.ID, "worker", worker.URL, "action", "removed", "why", "steps created it and no Machine holds it")
	}

	return errors.Join(failures...)
}

// stamped lists the one stamped Machine of each app steps named for a launch, in one organization and region.
// Only a name flyAppName could have produced and a single Machine — what flyLaunch creates — make an app a candidate,
// because the sweep deletes the app whole: an operator's app, or one holding more than ours, is never one.
func (c *flyClient) stamped(ctx context.Context, org, region string) ([]ownedInstance, error) {
	names, err := c.apps(ctx, org)
	if err != nil {
		return nil, err
	}

	var owned []ownedInstance

	for _, name := range names {
		if !flyLaunchedApp.MatchString(name) {
			continue
		}

		var machines []flyMachineInfo

		err := c.call(ctx, http.MethodGet, "/v1/apps/"+name+"/machines", nil, &machines)
		if flyGone(err) {
			// Another daemon deleted its own app between the two lists.
			continue
		}

		if err != nil {
			return nil, fmt.Errorf("listing Machines in %s: %w", name, err)
		}

		if len(machines) != 1 {
			slog.DebugContext(ctx, "worker.sweep_skipped", "app", name, "why", "does not hold just the one Machine steps creates in an app of its own")

			continue
		}

		for _, machine := range machines {
			if one, ok := flyOwned(name, machine, region); ok {
				owned = append(owned, one)
			}
		}
	}

	return owned, nil
}

// flyOwned reads a Machine's stamp, creation and shape, under the name of whatever gets deleted: its own app, or in a shared app the Machine.
func flyOwned(name string, machine flyMachineInfo, region string) (ownedInstance, bool) {
	if !flySweepable[machine.State] || (region != "" && machine.Region != region) || machine.Config == nil {
		return ownedInstance{}, false
	}

	value, stamped := machine.Config.Metadata[labelOwner]
	if !stamped {
		return ownedInstance{}, false
	}

	return ownedInstance{name: name, stamp: value, started: flyStarted(machine), template: machine.Config.Image + "/" + flySizeOf(machine.Config.Guest)}, true
}
