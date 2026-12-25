// Package venue runs a step's commands somewhere other than this machine.
//
// It sits one tier above internal/shell and answers a different question.
// shell decides how a command runs — on the host or in a container. venue
// decides WHERE, and when the answer is "here" it hands the decision straight
// back to shell unchanged. That split is why an SSH client lives in this
// package and not in the leaf every execution path imports.
//
// A venue is an execution venue and nothing more. A worker gets a tree, runs
// a command against it, and gives back what was asked for; a docker+ worker
// may also keep an output as a content-addressed volume, which a later step
// reads where it is or which is piped through this process to another
// worker. There is no worker registration and no daemon of steps' own on the
// far end.
package venue

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Scheme names how to reach a worker.
type Scheme string

const (
	// SchemeLocal is a docker+ worker on this machine's own daemon.
	//
	// It is not a test seam. It is how a tagged pipeline runs on a laptop with
	// no worker to reach, and how the docker+ data plane gets exercised end to
	// end without a network — which also makes it the thing the docs corpus
	// can execute.
	SchemeLocal Scheme = "local"
	// SchemeSSH runs a step bare over SSH: the tree goes in as a tar, the command runs in the worker's sh, and the outputs come back as a tar.
	SchemeSSH Scheme = "ssh"
	// SchemeAWS reaches an EC2 instance through SSM: no inbound port, no
	// sshd, no host key. The instance dials the control plane outward, which
	// is what makes a NAT-hidden worker reachable at all.
	SchemeAWS Scheme = "aws"
	// SchemeGCP reaches a Compute Engine instance through IAP TCP forwarding
	// to its sshd: no public address, and the only ingress is Google's own
	// relay range. GCP has no SSM-shaped exec channel, so the SSH contract is
	// the transport — the tunnel is just how the connection gets there.
	SchemeGCP Scheme = "gcp"
	// SchemeDO launches a DigitalOcean droplet for the job and reaches its docker daemon over ssh to its public address.
	SchemeDO Scheme = "do"
	// SchemeFly launches a Fly Machine running dockerd for the job and reaches it by a TCP forward over Fly's ssh, inside a WireGuard tunnel.
	SchemeFly Scheme = "fly"
	// SchemeDockerSSH drives the worker's docker daemon through its socket, forwarded over ssh: every placed step is a container, and nothing but the step's files reaches the machine (steps#206).
	SchemeDockerSSH Scheme = "docker+ssh"
)

// defaultDockerSocket is where dockerd listens unless ?sock= says otherwise.
const defaultDockerSocket = "/var/run/docker.sock"

// Worker is a parsed worker URL: where a tagged step goes.
type Worker struct {
	// URL is the mapping as written, kept for error messages. A red build has
	// to say which machine, spelled the way the operator spelled it.
	URL    string
	Scheme Scheme
	User   string
	Host   string
	// Root overrides where an ssh:// worker keeps the step's scratch (and, for
	// local:, names its cache). Empty takes the worker's own temp directory. It is the
	// URL's path, kept ABSOLUTE: ssh://box/mnt/fast names /mnt/fast, and
	// trimming the leading slash silently moved it under the login user's
	// home instead -- a machine with a fast disk mounted at /mnt would take
	// the mapping, put nothing there, and fill the root filesystem.
	Root string
	// Identity is a private key file to authenticate with, on top of whatever
	// an SSH agent offers. An encrypted key has to go through the agent.
	Identity string
	// KnownHosts overrides ~/.ssh/known_hosts. Host keys are always checked;
	// this only says against which file.
	KnownHosts string
	// SSHConfig overrides ~/.ssh/config, and "none" says to read no config at
	// all -- the spelling OpenSSH's -F uses, and the answer to every refusal
	// the subset raises.
	SSHConfig string
	// Instance is the EC2 instance an aws:// worker names. On the launch
	// rung it is empty until one has been acquired.
	Instance string
	// Rung is how much has to happen before this worker can be dialed: it is
	// already running, it is parked, or it does not exist yet.
	Rung Rung
	// Template is the launch template a launch-rung worker is born from. It
	// owns the entire EC2 vocabulary; steps adds none of its own.
	Template string
	// Capacity is which EC2 capacity a launch-rung worker asks for.
	Capacity Capacity
	// Version is which launch-template version the launch rung asks for,
	// always in EC2's own spelling: $Default, $Latest, or a number. A launch
	// template is a container of numbered immutable versions, so this is the
	// whole of steps' machine-shape surface — disk, instance type, AMI and
	// user data all live in a version, which is why there is no ?disk=.
	Version string
	// Idle is how long an acquired machine is kept after its last user, so the next job, poll or webhook finds it warm.
	Idle time.Duration
	// Exclusive gives each job a launched machine of its own rather than one machine every job shares (#205).
	Exclusive bool
	// Max caps how many machines an exclusive mapping keeps at once; zero is no cap.
	Max int
	// Min is how many machines an exclusive mapping keeps launched under steps web, busy or idle, so a job seldom waits for a boot (#317). A policy on the pool rather than part of its identity: see registryKey.
	Min int
	// TaskCacheMax bounds, in bytes, the task caches a docker+ssh:// worker keeps (#422): past it the least recently mounted go first. Zero is no bound.
	TaskCacheMax int64
	// Region overrides the ambient AWS region for an aws:// worker, and is the region a do:// droplet is created in.
	Region string
	// Size is a do:// droplet's size slug, or a fly:// Machine's preset.
	Size string
	// Org is the Fly organization a fly:// Machine is created in.
	Org string
	// Disk is the size in GB of the volume a fly:// Machine keeps docker's data on.
	Disk int
	// App is the existing Fly app a fly:// Machine is created in; empty gives each Machine an app of its own.
	App string
	// Project is the GCP project a gcp:// worker lives in. Empty falls back
	// to the ambient project — the CLOUDSDK/GOOGLE_CLOUD env vars, then what
	// the application default credentials name.
	Project string
	// Zone is the GCP zone a gcp:// worker lives in. An instance lives in
	// exactly one, and unlike the project there is no credentials file to
	// fall back to — only ?zone= or CLOUDSDK_COMPUTE_ZONE can answer.
	Zone string
	// Query is the mapping's raw query string, kept so a worker that is RESOLVED to another machine (an acquisition rung becoming the instance it started) can carry its connection options into the URL that names it: the holder a docker+ step records for the trees it keeps is that URL, parsed back by whichever step pulls from it. See asStatic.
	Query string
	// Socket is the daemon's unix socket on a docker+ssh worker.
	Socket string
	// HostKey pins the worker's host key by SHA256 fingerprint, for a machine
	// that has no known_hosts entry and never will: one acquired on demand,
	// used, and destroyed. Whatever created it attested its key out of band,
	// and this is where that attestation arrives. Host keys are still always
	// checked -- this says against WHAT rather than against which file.
	HostKey string
	// life is which acquisition of its lease a resolved machine came from, zero for one never resolved: a parked instance started again after its eviction is the same machine in a newer life, which a sibling still holding the old one must not abandon. Not part of SameMachine.
	life int
}

// Here is the zero Worker: the sentinel for "this machine", which NewRunner hands straight to shell. A parsed worker always has a Scheme, so nothing real is mistaken for it.
func (w Worker) Here() bool { return w.Scheme == "" }

// SameMachine reports whether two resolved workers dial the same machine, which is what Abandon is identity-checked against. It compares what a dial reads (scheme, instance, root and every connection option) and none of how the machine was acquired.
func (w Worker) SameMachine(other Worker) bool { return w.dialKey() == other.dialKey() }

type dialKey struct {
	scheme                                           Scheme
	user, host, root, instance                       string
	identity, knownHosts, sshConfig, hostKey, socket string
	region, project, zone                            string
}

func (w Worker) dialKey() dialKey {
	return dialKey{w.Scheme, w.User, w.Host, w.Root, w.Instance, w.Identity, w.KnownHosts, w.SSHConfig, w.HostKey, w.Socket, w.Region, w.Project, w.Zone}
}

// Acquirable reports whether this worker names a machine that steps brings
// into existence — and can therefore bring into existence AGAIN, on another
// instance, after the first one is taken away. A worker that already exists
// has nowhere else to go.
func (w Worker) Acquirable() bool { return w.needsAcquisition() }

// CappedPool names the exclusive pool, capped by ?max=, this worker's jobs wait their turn on; empty for every other worker. Two spellings of one pool name it alike.
func (w Worker) CappedPool() string {
	if !w.Exclusive || w.Max == 0 {
		return ""
	}

	return w.registryKey()
}

// registryKey keys a machine on what decides it — a parked instance by where it lives, a launched one by the template, version, capacity and location it is born from — so every mapping of it, a root, an ?idle= or a parameter order apart, is one machine rather than one each. ?min= is left out as ?idle= is: a floor is how long machines are kept, not which machines they are, and two tags a floor apart sharing one pool keep the larger.
//
// ponytail: an ambient region, project or zone and the same one spelled out are two keys, so two machines again; resolve the ambient location here, and carry it into each spelling's dial, if mappings ever mix the two.
func (w Worker) registryKey() string {
	location := string(w.Scheme) + "://" + string(w.Rung) + "/" + w.Region + "/" + w.Project + "/" + w.Zone + "/"

	switch w.Rung {
	case RungStopped:
		return location + w.Instance
	case RungLaunch:
		// An absent capacity is on-demand, the same fleet request fleetRequest builds for od.
		capacity := cmp.Or(w.Capacity, CapacityOnDemand)

		key := location + w.Template + "?version=" + w.Version + "&capacity=" + string(capacity)
		if w.Exclusive {
			key += "&exclusive&max=" + strconv.Itoa(w.Max)
		}

		if w.Size != "" {
			key += "&size=" + w.Size
		}

		if w.Scheme == SchemeFly {
			key += "&org=" + w.Org + "&app=" + w.App + "&disk=" + strconv.Itoa(w.Disk)
		}

		return key
	case RungStatic:
		return w.URL
	default:
		return w.URL
	}
}

// The labels every launched machine carries. Dashes rather than the dotted
// steps.host/steps.pid Docker containers use, because a GCE label key cannot
// contain a dot, and one spelling on both clouds keeps the cleanup filter the
// same on each.
const (
	labelWorker = "steps-worker"
	labelHost   = "steps-host"
	labelPid    = "steps-pid"
)

// launchLabels are what a launched machine is stamped with at create, so one a
// crash leaves behind can be found: which machine it is, and which process made
// it. The machine is a HASH of registryKey because nothing of the URL leaves
// this process.
//
// host+pid repeat across restarts of a pid-1 daemon with a stable hostname — fine for listing leftovers; the labels are listing-only and the owner-stamp sweep (owner.go) does not depend on them.
func (w Worker) launchLabels() map[string]string {
	sum := sha256.Sum256([]byte(w.registryKey()))

	// Read per call rather than cached: cheap, and right if a long-running daemon's hostname changes.
	host, err := os.Hostname()
	if err != nil {
		host = ""
	}

	return map[string]string{
		labelWorker: hex.EncodeToString(sum[:])[:12],
		labelHost:   labelValue(host),
		labelPid:    strconv.Itoa(os.Getpid()),
	}
}

// labelValue fits a string to GCE's label-value rules — lowercase, [a-z0-9_-],
// at most 63 characters — because GCE refuses the whole insert over one bad
// value, and EC2 takes the same spelling.
func labelValue(s string) string {
	mapped := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_', r == '-':
			return r
		case r >= 'A' && r <= 'Z':
			return r + ('a' - 'A')
		default:
			return '-'
		}
	}, s)

	if len(mapped) > maxLabelValue {
		mapped = mapped[:maxLabelValue]
	}

	if mapped == "" {
		return "unknown"
	}

	return mapped
}

const maxLabelValue = 63

// ErrWorker is a worker mapping that cannot be reached as written.
var ErrWorker = errors.New("invalid worker")

// ErrUnreachable is a worker whose mapping is sound that could not be reached or stopped answering: a refused or timed-out dial, a dropped handshake, a docker daemon that did not answer. Disjoint from ErrWorker so neither a person nor a span reads an overloaded machine as a mistyped one.
var ErrUnreachable = errors.New("unreachable worker")

// noAnswer marks a failure to reach the worker at all: its dial, its handshake, its daemon's first ping. Only that counts toward a stall (#358): what fails once the worker has answered is the step's setup, and another worker's outage reached through this one is not this one's.
type noAnswer struct{ error }

func (n noAnswer) Unwrap() error { return n.error }

// notAnswering marks err as noAnswer, unless the mapping is at fault.
func notAnswering(err error) error {
	if err == nil || errors.Is(err, ErrWorker) {
		return err
	}

	return noAnswer{err}
}

// Unanswered is err a failure to reach its worker at all, rather than one after it answered.
func Unanswered(err error) bool {
	var marked noAnswer

	return errors.As(err, &marked)
}

// writtenWrong marks a failure only the dial can find that is still the mapping's fault (an unreadable key, a host key it does not match), so reachFailure keeps calling it invalid.
type writtenWrong struct{ error }

func (w writtenWrong) Unwrap() error { return w.error }

func (writtenWrong) Is(target error) bool { return target == ErrWorker }

// reachFailure names why worker could not be used: invalid when the mapping is at fault, unreachable otherwise. By address, never the URL, since this text lands on spans and its query carries ?identity= and ?hostkey=.
func reachFailure(worker Worker, err error) error {
	if errors.Is(err, ErrWorker) {
		return fmt.Errorf("%w %q: %w", ErrWorker, worker.Address(), err)
	}

	return fmt.Errorf("%w %q: %w", ErrUnreachable, worker.Address(), err)
}

// ParseWorker reads one --worker mapping.
//
// The grammar is deliberately small: a scheme, a host, and a couple of
// options. Anything that describes the MACHINE rather than the connection —
// which image, how much memory, which region — belongs to whatever provisioned
// it, not to a pipeline runner dialing in.
func ParseWorker(raw string) (Worker, error) {
	if raw == "" {
		return Worker{}, fmt.Errorf("%w: empty", ErrWorker)
	}

	// local: has no authority, so url.Parse's opaque form is the honest read
	// of it rather than a host that happens to be empty.
	if raw == "local:" || raw == "local://" {
		return Worker{URL: raw, Scheme: SchemeLocal}, nil
	}

	parsed, err := url.Parse(raw)
	if err != nil {
		return Worker{}, unparsedWorker(raw, err)
	}

	err = refusePassword(parsed)
	if err != nil {
		return Worker{}, err
	}

	worker, err := applyScheme(Worker{URL: raw, Scheme: Scheme(parsed.Scheme)}, parsed)
	if err != nil {
		return Worker{}, err
	}

	worker, err = applyQuery(worker, parsed)
	if err != nil {
		return Worker{}, err
	}

	err = checkHostKey(worker)
	if err != nil {
		return Worker{}, err
	}

	err = checkScheme(worker)
	if err != nil {
		return Worker{}, err
	}

	return worker, nil
}

// unparsedWorker does not repeat a URL carrying userinfo, since url.Parse's error quotes it and a password with a # or / is exactly what fails to parse.
func unparsedWorker(raw string, err error) error {
	if strings.Contains(raw, "@") {
		return fmt.Errorf("%w: a URL with userinfo does not parse (not repeated here, as it may carry a password)", ErrWorker)
	}

	return fmt.Errorf("%w %q: %w", ErrWorker, raw, err)
}

// refusePassword refuses rather than ignores a password: the URL is logged and drawn wherever the worker is named, so the refusal shows it redacted.
func refusePassword(parsed *url.URL) error {
	if parsed.User == nil {
		return nil
	}

	if _, ok := parsed.User.Password(); ok {
		return fmt.Errorf("%w %q: a worker URL carries no password — ssh authenticates with a key (?identity=) or the agent", ErrWorker, parsed.Redacted())
	}

	return nil
}

// checkScheme runs whichever scheme-specific refusals the mapping's scheme
// carries.
func checkScheme(worker Worker) error {
	switch worker.Scheme {
	case SchemeAWS:
		return checkAWS(worker)
	case SchemeGCP:
		return checkGCP(worker)
	case SchemeDO:
		return checkDO(worker)
	case SchemeFly:
		return checkFly(worker)
	case SchemeLocal, SchemeSSH, SchemeDockerSSH:
		return nil
	default:
		return nil
	}
}

// applyQuery reads a mapping's options, refusing what the grammar does not
// know.
func applyQuery(worker Worker, parsed *url.URL) (Worker, error) {
	// Not parsed.Query(), which drops a pair it cannot decode: a mistyped key would then dodge the unknown-option refusal, and staticURL would later drop every option along with it.
	query, err := url.ParseQuery(parsed.RawQuery)
	if err != nil {
		return Worker{}, fmt.Errorf("%w %q: %w", ErrWorker, worker.URL, err)
	}

	err = checkQueryKeys(worker, query)
	if err != nil {
		return Worker{}, err
	}

	worker.Query = parsed.RawQuery
	worker.Identity = query.Get("identity")
	worker.KnownHosts = query.Get("known_hosts")
	worker.HostKey = query.Get("hostkey")
	worker.SSHConfig = query.Get("ssh_config")
	worker.Region = query.Get("region")
	worker.Capacity = Capacity(query.Get("capacity"))
	worker.Project = query.Get("project")
	worker.Zone = query.Get("zone")
	worker.Size = query.Get("size")

	worker, err = launchDefaults(worker, query)
	if err != nil {
		return Worker{}, err
	}

	worker, err = daemonOptions(worker, query)
	if err != nil {
		return Worker{}, err
	}

	worker.Version, err = parseTemplateVersion(worker, query)
	if err != nil {
		return Worker{}, err
	}

	worker.Idle, err = parseIdle(worker, query)
	if err != nil {
		return Worker{}, err
	}

	worker.Exclusive, worker.Max, err = parsePool(worker, query)
	if err != nil {
		return Worker{}, err
	}

	worker.Min, err = parseFloor(worker, query)
	if err != nil {
		return Worker{}, err
	}

	return worker, nil
}

// parsePool is scheme-agnostic so every launch rung reads ?exclusive and ?max= the same way. A named machine is refused both because one machine can only become a lock, which serial: and max_in_flight already are; ?max= alone is refused because a shared mapping is always one machine.
func parsePool(worker Worker, query url.Values) (bool, int, error) {
	if !query.Has("exclusive") && !query.Has("max") {
		return false, 0, nil
	}

	if worker.Rung != RungLaunch {
		return false, 0, fmt.Errorf("%w %q: exclusive and max= give each job a launched machine of its own, and this worker names one that already exists — serial: or max_in_flight: limit a named machine",
			ErrWorker, worker.URL)
	}

	if raw := query.Get("exclusive"); raw != "" && raw != "true" {
		return false, 0, fmt.Errorf("%w %q: exclusive takes no value — write ?exclusive, or leave it out for one shared machine: %q", ErrWorker, worker.URL, raw)
	}

	if !query.Has("exclusive") {
		return false, 0, fmt.Errorf("%w %q: max= caps an exclusive pool, and without ?exclusive every job shares one machine — add ?exclusive", ErrWorker, worker.URL)
	}

	if !query.Has("max") {
		return true, 0, nil
	}

	limit, err := strconv.Atoi(query.Get("max"))
	if err != nil || limit < 1 {
		return false, 0, fmt.Errorf("%w %q: max= must be a whole number of machines from 1: %q", ErrWorker, worker.URL, query.Get("max"))
	}

	return true, limit, nil
}

// parseFloor refuses a ?min= that could never be kept: on a machine that already exists, on a shared mapping (always one machine), or above the pool's own cap.
func parseFloor(worker Worker, query url.Values) (int, error) {
	if !query.Has("min") {
		return 0, nil
	}

	if worker.Rung != RungLaunch {
		return 0, fmt.Errorf("%w %q: min= keeps launched machines warm, and this worker names one that already exists", ErrWorker, worker.URL)
	}

	if !worker.Exclusive {
		return 0, fmt.Errorf("%w %q: min= keeps a floor under an exclusive pool, and without ?exclusive every job shares one machine — add ?exclusive, or ?idle= to keep the one machine warm", ErrWorker, worker.URL)
	}

	floor, err := strconv.Atoi(query.Get("min"))
	if err != nil || floor < 0 {
		return 0, fmt.Errorf("%w %q: min= must be a whole number of machines from 0: %q", ErrWorker, worker.URL, query.Get("min"))
	}

	if worker.Max > 0 && floor > worker.Max {
		return 0, fmt.Errorf("%w %q: min=%d is more machines than max=%d lets the pool hold", ErrWorker, worker.URL, floor, worker.Max)
	}

	return floor, nil
}

// queryKeys is every option a worker URL can carry, and which schemes each
// describes. Refusal on anything else is typo protection with money attached:
// ?capactiy=od silently launching spot, or ?identity= silently ignored on a
// scheme that cannot use it, is a mapping that LOOKS configured and is not.
//
//nolint:gochecknoglobals // a fact about the grammar, not state
var queryKeys = map[string][]Scheme{
	"identity":       {SchemeSSH, SchemeDockerSSH},
	"known_hosts":    {SchemeSSH, SchemeDockerSSH},
	"hostkey":        {SchemeSSH, SchemeGCP, SchemeDockerSSH},
	"ssh_config":     {SchemeSSH, SchemeDockerSSH},
	"sock":           {SchemeDockerSSH},
	"task_cache_max": {SchemeDockerSSH},
	"region":         {SchemeAWS, SchemeDO, SchemeFly},
	"size":           {SchemeDO, SchemeFly},
	"org":            {SchemeFly},
	"disk":           {SchemeFly},
	"app":            {SchemeFly},
	"capacity":       {SchemeAWS},
	"idle":           {SchemeAWS, SchemeGCP, SchemeDO, SchemeFly},
	"exclusive":      {SchemeAWS, SchemeGCP, SchemeDO, SchemeFly},
	"max":            {SchemeAWS, SchemeGCP, SchemeDO, SchemeFly},
	"min":            {SchemeAWS, SchemeGCP, SchemeDO, SchemeFly},
	"version":        {SchemeAWS},
	"project":        {SchemeGCP},
	"zone":           {SchemeGCP},
}

// removedKeys were the shim's options, gone with it in steps#206; a mapping still carrying one is told what replaced it rather than that the key is unknown.
//
//nolint:gochecknoglobals // as queryKeys: a fact about the grammar, not state
var removedKeys = map[string]string{
	"binary": "nothing is pushed to a worker any more — ssh:// runs the step with the worker's own sh, and docker+ssh://, aws://, gcp:// and do:// run it in the step's image",
	"shim":   "nothing is pushed to a worker any more — ssh:// runs the step with the worker's own sh, and docker+ssh://, aws://, gcp:// and do:// run it in the step's image",
}

// acquisitionKeys are the options that describe how a machine is BROUGHT INTO
// EXISTENCE rather than how it is reached, which is why a static parse refuses
// every one of them (see checkAWS and parseTemplateVersion).
//
// staticURL strips exactly this set when it rebuilds an acquired worker's URL, and it lives here rather than there so the two facts cannot drift: version= was added to queryKeys without being added to the strip list, and the resulting URL launched a billed instance and then failed to re-parse.
//
//nolint:gochecknoglobals // as queryKeys: a fact about the grammar, not state
var acquisitionKeys = []string{"capacity", "idle", "version", "exclusive", "max", "min", "size", "org", "disk", "app"}

// checkQueryKeys refuses an option the grammar does not know, or one that
// describes a different scheme than the mapping uses.
func checkQueryKeys(worker Worker, query url.Values) error {
	for key := range query {
		if replaced, gone := removedKeys[key]; gone {
			return fmt.Errorf("%w %q: %s= is gone: %s", ErrWorker, worker.URL, key, replaced)
		}

		schemes, known := queryKeys[key]
		if !known {
			return fmt.Errorf("%w %q: unknown option %q", ErrWorker, worker.URL, key)
		}

		if !slices.Contains(schemes, worker.Scheme) {
			return fmt.Errorf("%w %q: %s= does not describe a %s worker", ErrWorker, worker.URL, key, worker.Scheme)
		}
	}

	return nil
}

// versionNumber is a launch-template version as EC2 numbers them: from 1, so
// 0 and negatives can only be a mistake.
var versionNumber = regexp.MustCompile(`^[1-9][0-9]*$`)

// parseTemplateVersion reads which launch-template version to launch from,
// and normalizes it to the spelling EC2 understands.
//
// The bare words are this repo's addition, because a shell eats the real
// ones: unquoted, ?version=$Latest arrives as ?version= — so the empty value
// is refused rather than read as "default", which is exactly the silent
// wrong-machine the bare spellings exist to prevent.
func parseTemplateVersion(worker Worker, query url.Values) (string, error) {
	if !query.Has("version") {
		// Not $Latest: a template someone else edits must not change what a
		// job that named no version runs on.
		return "$Default", nil
	}

	if worker.Rung != RungLaunch {
		return "", fmt.Errorf("%w %q: version= names a launch-template version, and this worker names a machine that already exists",
			ErrWorker, worker.URL)
	}

	switch raw := query.Get("version"); raw {
	case "$Default", "default":
		return "$Default", nil
	case "$Latest", "latest":
		return "$Latest", nil
	default:
		if versionNumber.MatchString(raw) {
			return raw, nil
		}

		return "", fmt.Errorf("%w %q: version= must be $Default, $Latest or a version number from 1 — default and latest spell the first two without the $ a shell eats: %q",
			ErrWorker, worker.URL, raw)
	}
}

// parseIdle refuses here, once, rather than per scheme: an idle= that parses clean and silently never applies is the mapping-that-LOOKS-configured the grammar exists to refuse.
func parseIdle(worker Worker, query url.Values) (time.Duration, error) {
	if query.Has("idle") && !worker.needsAcquisition() {
		return 0, fmt.Errorf("%w %q: idle= is how long a machine steps acquired stays warm, and this worker names one that already exists",
			ErrWorker, worker.URL)
	}

	raw := query.Get("idle")
	if raw == "" {
		return defaultIdle, nil
	}

	idle, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%w %q: idle= must be a duration, as in 5m: %w", ErrWorker, worker.URL, err)
	}

	return idle, nil
}

// byteSize is a whole number of MB, GB or TB, each a power of 1024; a bare number is refused so nobody bounds a worker at 100 bytes.
var byteSize = regexp.MustCompile(`^([1-9][0-9]{0,8})(MB|GB|TB)$`)

// daemonOptions reads what a docker+ssh:// mapping says of the daemon it forwards to.
func daemonOptions(worker Worker, query url.Values) (Worker, error) {
	worker.Socket = query.Get("sock")
	if worker.Scheme == SchemeDockerSSH && worker.Socket == "" {
		worker.Socket = defaultDockerSocket
	}

	var err error

	worker.TaskCacheMax, err = parseTaskCacheMax(worker, query)

	return worker, err
}

func parseTaskCacheMax(worker Worker, query url.Values) (int64, error) {
	if !query.Has("task_cache_max") {
		return 0, nil
	}

	parts := byteSize.FindStringSubmatch(query.Get("task_cache_max"))
	if parts == nil {
		return 0, fmt.Errorf("%w %q: task_cache_max=%q is not a size, as in 100GB (a whole number of MB, GB or TB)", ErrWorker, worker.URL, query.Get("task_cache_max"))
	}

	// Cannot fail or overflow: nine digits times at most 2^40.
	count, _ := strconv.ParseInt(parts[1], 10, 64)

	return count << map[string]uint{"MB": 20, "GB": 30, "TB": 40}[parts[2]], nil
}

// fingerprintPattern is OpenSSH's own SHA256 spelling: the prefix, then the
// digest in unpadded base64. Exactly what ssh-keyscan, ssh-keygen -l and the
// EC2 console all print, so an operator pastes rather than converts.
var fingerprintPattern = regexp.MustCompile(`^SHA256:[A-Za-z0-9+/]{43}$`)

// checkHostKey refuses a pin that can never match, and refuses a mapping that
// names two different answers to the same question.
//
// At PARSE time, not at dial time. A typo in a fingerprint that only failed on
// connection looks exactly like the machine having been replaced -- which is
// the alarm this whole feature exists to raise, and a false one teaches
// operators to ignore it.
func checkHostKey(worker Worker) error {
	if worker.HostKey == "" {
		return nil
	}

	if !fingerprintPattern.MatchString(worker.HostKey) {
		return fmt.Errorf("%w %q: hostkey= must be an OpenSSH SHA256 fingerprint, as in SHA256:abc... (ssh-keyscan -t ed25519 host | ssh-keygen -lf - prints one)",
			ErrWorker, worker.URL)
	}

	if worker.KnownHosts != "" {
		return fmt.Errorf("%w %q: hostkey= and known_hosts= are two answers to the same question — pin the key, or name the file that holds it",
			ErrWorker, worker.URL)
	}

	return nil
}

// launchDefaults fills in the shape a do:// or fly:// launch leaves unsaid; the other clouds keep theirs in a template.
func launchDefaults(worker Worker, query url.Values) (Worker, error) {
	switch worker.Scheme {
	case SchemeDO:
		return doDefaults(worker, query), nil
	case SchemeFly:
		return flyDefaults(worker, query)
	case SchemeLocal, SchemeSSH, SchemeDockerSSH, SchemeAWS, SchemeGCP:
		return worker, nil
	}

	return worker, nil
}

// applyScheme fills in whatever a scheme needs from the parsed URL.
func applyScheme(worker Worker, parsed *url.URL) (Worker, error) {
	switch worker.Scheme {
	case SchemeAWS:
		return applyAWS(worker, parsed)
	case SchemeGCP:
		return applyGCP(worker, parsed)
	case SchemeDO:
		return applyDO(worker, parsed)
	case SchemeFly:
		return applyFly(worker, parsed)
	case SchemeSSH:
		return applySSH(worker, parsed)
	case SchemeDockerSSH:
		return applyDockerSSH(worker, parsed)
	case SchemeLocal:
		return applyLocal(worker, parsed)
	default:
		return Worker{}, fmt.Errorf("%w %q: unknown scheme %q, want local:, ssh://, docker+ssh://, aws://, gcp://, do:// or fly://", ErrWorker, worker.URL, parsed.Scheme)
	}
}

func applyLocal(worker Worker, parsed *url.URL) (Worker, error) {
	// local://something looks like it names a machine and does not, and refusing beats running it here while the author believes otherwise.
	if parsed.Host != "" || parsed.Opaque != "" {
		return Worker{}, fmt.Errorf("%w %q: local: takes no host — it means this machine; local:/path names the disk", ErrWorker, worker.URL)
	}

	// The path names the worker, and it is what gives two local: workers separate caches on one daemon — without it any test of "the other worker is cold" proves nothing.
	worker.Root = parsed.Path

	return worker, nil
}

func applySSH(worker Worker, parsed *url.URL) (Worker, error) {
	if parsed.Host == "" {
		return Worker{}, fmt.Errorf("%w %q: ssh needs a host, as in ssh://user@box", ErrWorker, worker.URL)
	}

	worker.Host = parsed.Host
	if parsed.User != nil {
		worker.User = parsed.User.Username()
	}

	worker.Root = parsed.Path

	return worker, nil
}

func applyDockerSSH(worker Worker, parsed *url.URL) (Worker, error) {
	if parsed.Host == "" {
		return Worker{}, fmt.Errorf("%w %q: docker+ssh needs a host, as in docker+ssh://user@box", ErrWorker, worker.URL)
	}

	// Its trees live in volumes the daemon owns, so there is no disk on the worker for a path to name.
	if parsed.Path != "" && parsed.Path != "/" {
		return Worker{}, fmt.Errorf("%w %q: docker+ssh takes no path — its trees live in the daemon's volumes; name a socket with ?sock=", ErrWorker, worker.URL)
	}

	worker.Host = parsed.Host
	if parsed.User != nil {
		worker.User = parsed.User.Username()
	}

	return worker, nil
}

// String is the mapping as the operator wrote it.
func (w Worker) String() string { return w.URL }

// dockerPlus reports a worker whose every step runs in a container on its own daemon: docker+ssh://, and aws://, gcp:// and do://, whose machines have docker.
func (w Worker) dockerPlus() bool {
	return w.Scheme == SchemeDockerSSH || w.Scheme == SchemeAWS || w.Scheme == SchemeGCP || w.Scheme == SchemeDO || w.Scheme == SchemeFly || w.Scheme == SchemeLocal
}

// Address is the machine, without the credentials for reaching it.
//
// The query string is dropped deliberately: ?identity= and ?hostkey= say how
// to authenticate, and this is what gets written to the run record and drawn
// in a browser. What survives is what identifies the machine — the scheme, the
// user, the host, and the disk a step was told to use.
func (w Worker) Address() string {
	if w.Scheme == SchemeLocal {
		return "local:" + w.Root
	}

	if w.Scheme == SchemeAWS || w.Scheme == SchemeGCP || w.Scheme == SchemeDO || w.Scheme == SchemeFly {
		// The rung is part of the address: a machine that was launched for
		// this job is a different fact about where a step ran than one that
		// was already up, and the run record has to be able to say which.
		prefix := string(w.Scheme) + "://"

		switch w.Rung {
		case RungLaunch:
			return prefix + "launch/" + w.Template + w.Root
		case RungStopped:
			return prefix + "stopped/" + w.Instance + w.Root
		case RungStatic:
			return prefix + w.Instance + w.Root
		}
	}

	address := string(w.Scheme) + "://"
	if w.User != "" {
		address += w.User + "@"
	}

	return address + w.Host + w.Root
}
