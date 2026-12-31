package trigger

// POST /p/<name>/hooks/<resource>: a webhook delivery, recorded as a version of the resource it was sent to.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/jtarchie/steps/internal/actor"
	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	rsrc "github.com/jtarchie/steps/internal/resource"
	"github.com/jtarchie/steps/internal/store"
	"github.com/jtarchie/steps/internal/webhook"
)

// HookStore is what a delivery touches: the jobs it may queue, whether the pipeline is paused, and the delivery itself.
type HookStore interface {
	PollStore
	store.Deliveries
}

// HookHandler answers deliveries to one pipeline's webhook resources. The configuration is read per request, as Poll reads it per cycle, because a set swaps it while this stays mounted.
//
// base is the pipeline's own context, the one its poll resolves secrets under, and ttl how long a looked-up secret answers for: a secret_env naming a secrets: key is fetched under base, never under a request a sender can abandon.
func HookHandler(base context.Context, ttl time.Duration, current ConfigSource, st HookStore) func(w http.ResponseWriter, r *http.Request, resource string) {
	return hookHandler(base, ttl, current, st, rsrc.Receiver)
}

func hookHandler(base context.Context, ttl time.Duration, current ConfigSource, st HookStore, compile func(config.Resource) (*webhook.Receiver, error)) func(w http.ResponseWriter, r *http.Request, resource string) {
	compiled := &receivers{compile: compile, base: base, ttl: ttl}

	return func(w http.ResponseWriter, r *http.Request, resource string) {
		cfg := current()
		receive(w, r, cfg, compiled.of(cfg), st, resource)
	}
}

// receivers compiles a configuration's webhook resources once rather than per request: a delivery's expressions are compiled before its signature can be checked, so per request an unsigned POST bought every compile. Keyed by the configuration's identity, as admission is — a set stores a new pointer, and nothing else does.
type receivers struct {
	compile func(config.Resource) (*webhook.Receiver, error)
	base    context.Context //nolint:containedctx // a looked-up secret outlives the delivery that asked for it, and dies with the pipeline
	ttl     time.Duration

	mu     sync.Mutex
	cfg    *config.Config
	byName map[string]compiledReceiver
}

type compiledReceiver struct {
	receiver *webhook.Receiver
	err      error
	// unset gates the unset-secret warning to one per compiled configuration, since an unauthenticated caller controls how many requests there are.
	unset *sync.Once
	// vault is the looked-up secret of a secret_env that names a secrets: key; nil reads the daemon's environment.
	vault *hookVault
}

// errSecretPending is a lookup still running when the sender gave up waiting for it.
var errSecretPending = errors.New("the webhook secret is still being looked up")

// hookVault holds one webhook resource's looked-up secret for ttl, a failure included: the lookup runs before the signature is checked, so without that an unsigned POST could run the source command, and raise its prompt, as often as it liked. Concourse resolves webhook_token per request and never caches an error; its sources do not prompt.
type hookVault struct {
	ttl   time.Duration
	fetch func() (string, error)

	mu      sync.Mutex
	at      time.Time
	value   string
	err     error
	pending chan struct{}
}

// get answers from the held value, or starts the one lookup and waits for it only as long as the sender does: the lookup itself carries on, so a sender that hung up does not cost the next delivery a second one.
func (v *hookVault) get(waiting context.Context) (string, error) {
	v.mu.Lock()

	if !v.at.IsZero() && time.Since(v.at) < v.ttl {
		defer v.mu.Unlock()

		return v.value, v.err
	}

	if v.pending == nil {
		done := make(chan struct{})
		v.pending = done

		go func() {
			value, err := v.fetch()

			v.mu.Lock()
			v.value, v.err, v.at, v.pending = value, err, time.Now(), nil
			v.mu.Unlock()

			close(done)
		}()
	}

	done := v.pending
	v.mu.Unlock()

	select {
	case <-done:
		v.mu.Lock()
		defer v.mu.Unlock()

		return v.value, v.err
	case <-waiting.Done():
		return "", errSecretPending
	}
}

// vaultFor is the lookup of a webhook resource whose secret_env names a key of its secrets: map, under the pipeline's context so it is scoped, masked and bounded as its other lookups are.
func (c *receivers) vaultFor(res config.Resource, receiver *webhook.Receiver) *hookVault {
	if receiver == nil {
		return nil
	}

	ref, held := res.Secrets[receiver.SecretEnv]
	if !held {
		return nil
	}

	name := receiver.SecretEnv

	return &hookVault{ttl: c.ttl, fetch: func() (string, error) {
		env, err := rsrc.LookupSecrets(c.base, res.Name, map[string]string{name: ref})
		if err != nil {
			slog.ErrorContext(c.base, "webhook.secret_lookup", "resource", res.Name, "error", err)
		}

		return env[name], err //nolint:wrapcheck // LookupSecrets names the resource, and the caller answers 503 whatever it says
	}}
}

func (c *receivers) of(cfg *config.Config) map[string]compiledReceiver {
	c.mu.Lock()
	defer c.mu.Unlock()

	if cfg != c.cfg {
		c.cfg = cfg
		c.byName = map[string]compiledReceiver{}

		for _, res := range cfg.Resources {
			if res.Type == config.WebhookType {
				receiver, err := c.compile(res)
				if receiver != nil {
					receiver.CapBody(cfg.WebhookBodyCeiling())
				}

				c.byName[res.Name] = compiledReceiver{receiver: receiver, err: err, unset: &sync.Once{}, vault: c.vaultFor(res, receiver)}
			}
		}
	}

	return c.byName
}

// receive runs a delivery in the order that keeps an unverified one from reaching anything the pipeline wrote: verify, then the pipeline's expressions, then one transaction.
func receive(w http.ResponseWriter, r *http.Request, cfg *config.Config, compiled map[string]compiledReceiver, st HookStore, name string) {
	ctx := events.WithLogAttrs(r.Context(), "pipeline", cfg.Name, "revision", cfg.Revision.SHA)

	entry, found := receiverFor(ctx, w, compiled, name)
	if !found {
		return
	}

	receiver := entry.receiver

	// Only after receiverFor resolved it: the path segment is the sender's, and a guessed name must never become a line's identity.
	ctx = events.WithLogAttrs(ctx, "resource", name)

	request, valid := verified(ctx, w, r, entry, name)
	if !valid {
		return
	}

	result, err := receiver.Accept(request)
	if err != nil {
		// A 500 the sender logs as failed, so it can be redelivered once the pipeline is fixed; nothing is recorded meanwhile.
		slog.ErrorContext(ctx, "webhook.expr_error", "resource", name, "error", err)
		http.Error(w, "the pipeline could not evaluate this delivery", http.StatusInternalServerError)

		return
	}

	switch {
	case result.Handshake != nil:
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(result.Handshake)
	case result.Filtered:
		slog.InfoContext(ctx, "webhook.filtered", "resource", name)
		ok(w)
	default:
		record(ctx, w, cfg, st, name, result.Delivery)
	}
}

func receiverFor(ctx context.Context, w http.ResponseWriter, compiled map[string]compiledReceiver, name string) (compiledReceiver, bool) {
	// Unknown, not-a-webhook and a pipeline with no webhook resources at all answer exactly as a bad signature does, so the route does not enumerate a pipeline's resources for whoever asks.
	entry, found := compiled[name]
	if !found {
		http.Error(w, "unauthorized", http.StatusUnauthorized)

		return compiledReceiver{}, false
	}

	if entry.err != nil {
		slog.ErrorContext(ctx, "webhook.config", "resource", name, "error", entry.err)
		http.Error(w, "webhook misconfigured", http.StatusInternalServerError)

		return compiledReceiver{}, false
	}

	return entry, true
}

func verified(ctx context.Context, w http.ResponseWriter, r *http.Request, entry compiledReceiver, name string) (webhook.Request, bool) {
	receiver := entry.receiver

	body, err := receiver.ReadBody(w, r)
	if errors.Is(err, webhook.ErrTooLarge) {
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)

		return webhook.Request{}, false
	}

	if err != nil {
		http.Error(w, "could not read the body", http.StatusBadRequest)

		return webhook.Request{}, false
	}

	secret, err := deliverySecret(ctx, entry, name)
	if err != nil {
		// Not a 401: the sender did nothing wrong, and a 5xx is what it records as worth redelivering. Never on to Verify, where an empty secret would read as the pipeline's.
		http.Error(w, "the webhook secret is unavailable", http.StatusServiceUnavailable)

		return webhook.Request{}, false
	}

	request := requestFrom(r, body)

	err = receiver.Verify(request, secret, time.Now())
	if err != nil {
		slog.DebugContext(ctx, "webhook.unauthorized", "resource", name)
		http.Error(w, "unauthorized", http.StatusUnauthorized)

		return webhook.Request{}, false
	}

	return request, true
}

// deliverySecret is what the delivery's signature is checked against: looked up for a secret_env naming a secrets: key, read from the daemon's environment otherwise.
func deliverySecret(ctx context.Context, entry compiledReceiver, name string) (string, error) {
	if entry.vault != nil {
		return entry.vault.get(ctx)
	}

	secret := os.Getenv(entry.receiver.SecretEnv)
	if secret == "" {
		entry.unset.Do(func() {
			slog.WarnContext(ctx, "webhook.secret_unset", "resource", name, "env", entry.receiver.SecretEnv)
		})
	}

	return secret, nil
}

func requestFrom(r *http.Request, body []byte) webhook.Request {
	return webhook.NewRequest(r.Method, r.Header, r.URL.Query(), body)
}

func record(ctx context.Context, w http.ResponseWriter, cfg *config.Config, st HookStore, name string, accepted webhook.Delivery) {
	dispatch, err := deliveryDispatch(ctx, cfg, st, name)
	if err != nil {
		slog.ErrorContext(ctx, "webhook.enqueue", "resource", name, "error", err)
		http.Error(w, "could not record the delivery", http.StatusInternalServerError)

		return
	}

	delivery := store.Delivery{Version: accepted.Version, Body: accepted.Body, Headers: accepted.Headers, Once: accepted.Once}

	recorded, err := st.RecordDelivery(ctx, name, delivery, dispatch, cfg.VersionHistoryLimit())
	if err != nil {
		// Not a 2xx: the sender retries, rather than an event being lost to a write that failed.
		slog.ErrorContext(ctx, "webhook.record", "resource", name, "error", err)
		http.Error(w, "could not record the delivery", http.StatusInternalServerError)

		return
	}

	switch {
	case !recorded:
		slog.InfoContext(ctx, "webhook.duplicate", "resource", name, "id", delivery.Version["id"])
	case dispatch.Held:
		slog.InfoContext(ctx, "webhook.recorded_paused", "resource", name, "id", delivery.Version["id"])
	default:
		slog.InfoContext(ctx, "webhook.recorded", "resource", name, "id", delivery.Version["id"], "enqueued", dispatch.Jobs)
	}

	ok(w)
}

// deliveryDispatch is what a delivery queues: every trigger: true job whose passed: constraints hold — or, while the pipeline is paused, nothing yet.
func deliveryDispatch(ctx context.Context, cfg *config.Config, st HookStore, name string) (store.Dispatch, error) {
	paused, err := st.Paused(ctx)
	if err != nil || paused {
		return store.Dispatch{Held: paused}, err //nolint:wrapcheck // logged with the resource by the caller
	}

	dispatch := store.Dispatch{By: actor.Webhook(name).String()}

	for _, job := range AffectedJobs(cfg, name) {
		ready, err := jobReadyFor(ctx, st, job)
		if err != nil {
			return dispatch, err
		}

		if ready {
			dispatch.Jobs = append(dispatch.Jobs, job.Name)
		}
	}

	return dispatch, nil
}

// observeDeliveries is a webhook resource's turn in a poll: no check, only whether the newest delivery has been dispatched. A delivery normally dispatches itself as it is recorded, so this finds work only after a pause held one back. A delivery landing between the two reads is dispatched again by this poll, which the queue's one-pending-row-per-job absorbs while the first dispatch is still pending; one landing after them is protected by the compare-and-set pollOnce advances with.
func observeDeliveries(ctx context.Context, st PollStore, name string) (observedResource, bool, error) {
	// Checked before versions: a delivery landing between the two reads then looks dirty and is dispatched again (absorbed by the queue), where the other order would read it as the checked version and have the poll rewind past it.
	previous, found, err := st.LastChecked(ctx, name)
	if err != nil {
		return observedResource{}, false, fmt.Errorf("webhook resource %q: %w", name, err)
	}

	latest, delivered, err := st.NewestVersion(ctx, name)
	if err != nil || !delivered {
		return observedResource{}, false, err //nolint:wrapcheck // the store names the resource
	}

	version, err := store.DecodeVersion(latest)
	if err != nil {
		return observedResource{}, false, fmt.Errorf("webhook resource %q: %w", name, err)
	}

	return observedResource{
		version: version, latest: latest, dirty: !found || previous.Version != latest,
		delivered: true, previous: previous.Version, previousFound: found,
	}, true, nil
}

// ok answers a delivery, echoing nothing back: the path is the sender's to choose, and it already knows what it sent.
func ok(w http.ResponseWriter) {
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "ok\n")
}

func isWebhook(cfg *config.Config, name string) bool {
	for _, res := range cfg.Resources {
		if res.Name == name {
			return res.Type == config.WebhookType
		}
	}

	return false
}

// DeliverLocally records a captured delivery for a local command, which has no daemon to POST to. It runs the pipeline's own filter:, id: and version: and skips only the signature — a local command holds no secret, and the signature schemes are proven by their own fixtures. Nothing is queued: the command runs the job itself.
func DeliverLocally(ctx context.Context, cfg *config.Config, st HookStore, name string, raw []byte) error {
	res, err := cfg.FindResource(name)
	if err != nil {
		return fmt.Errorf("--deliver %s: %w", name, err)
	}

	if res.Type != config.WebhookType {
		return fmt.Errorf("--deliver %s: resource %q is type %q; only a webhook resource takes a delivery", name, name, res.Type)
	}

	receiver, err := rsrc.Receiver(*res)
	if err != nil {
		return fmt.Errorf("--deliver %s: %w", name, err)
	}

	request, err := webhook.ParseRequest(raw)
	if err != nil {
		return fmt.Errorf("--deliver %s: %w", name, err)
	}

	result, err := receiver.Accept(request)
	if err != nil {
		return fmt.Errorf("--deliver %s: %w", name, err)
	}

	switch {
	case result.Handshake != nil:
		return fmt.Errorf("--deliver %s: this is the sender's handshake, not a delivery", name)
	case result.Filtered:
		return fmt.Errorf("--deliver %s: the resource's filter: rejected this delivery, so there is nothing to build", name)
	}

	accepted := result.Delivery
	// No Once: it catches a stranger's replay, and this one is the operator's own.
	delivery := store.Delivery{Version: accepted.Version, Body: accepted.Body, Headers: accepted.Headers}

	recorded, err := st.RecordDelivery(ctx, name, delivery, store.Dispatch{}, cfg.VersionHistoryLimit())
	if err != nil {
		return fmt.Errorf("--deliver %s: %w", name, err)
	}

	if !recorded {
		slog.WarnContext(ctx, "webhook.duplicate", "resource", name, "id", delivery.Version["id"], "builds", "the newest recorded delivery, which may not be this one")
	}

	return nil
}
