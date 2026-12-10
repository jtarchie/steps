package llmclient

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// cachingGateway is a gateway whose automatic caching is one top-level body field that the gateway itself applies only to providers needing explicit markers — so, unlike OpenRouter's cache_control, it is safe for every model. A gateway that needs no such field leaves field empty and gets its session header alone.
type cachingGateway struct {
	name          string
	host          string
	sessionHeader string
	// sessionRequired marks a gateway that REFUSES a request carrying no session rather than merely routing it less well. It decides what happens outside a job run, where there is no run id to derive a session from: an optional header is left off, a required one is synthesized, because the alternative is a provider that cannot be reached at all by `steps validate --live` or by the preflight before every job.
	sessionRequired bool
	field           string
	value           json.RawMessage
	// splice overrides the field/value splice for a gateway whose body change depends on the request (OpenRouter's is model-dependent); spliceErr prefixes its error.
	splice    func([]byte) []byte
	spliceErr string
}

//nolint:gochecknoglobals // static, read-only lookup table
var cachingGateways = []cachingGateway{
	{name: "vercel", host: "ai-gateway.vercel.sh", sessionHeader: "x-session-affinity", field: "providerOptions", value: json.RawMessage(`{"gateway":{"caching":"auto"}}`)},
	{name: "requesty", host: "requesty.ai", field: "requesty", value: json.RawMessage(`{"auto_cache":true}`)},
	// The only entry here whose header is REQUIRED rather than an optimization: opencode answers a request without one `400 MissingSessionID` and routes nothing, so every `opencode/` model was unusable until this row existed. No caching field — it routes to providers that cache implicitly, and its own response reports prompt_cache_hit_tokens without being asked.
	{name: "opencode", host: "opencode.ai", sessionHeader: "x-opencode-session", sessionRequired: true},
}

// openRouterGateway is kept out of cachingGateways: its cache_control is not safe for every model the way a row's field is, and agentHTTPClient wires it as its own openRouterTransport.
var openRouterGateway = cachingGateway{ //nolint:gochecknoglobals // static, read-only row
	name:          "openrouter",
	host:          openRouterHost,
	sessionHeader: "x-session-id",
	splice:        withCacheControl,
	spliceErr:     "openrouter cache_control",
}

// unrunSessionID is a session for a request made outside any job run — a
// preflight probe. Random rather than fixed: two concurrent probes sharing one
// id would ask the gateway to pin them to one upstream instance, which is the
// opposite of what a health check wants.
func unrunSessionID() string {
	var raw [8]byte

	_, err := rand.Read(raw[:])
	if err != nil {
		// crypto/rand does not fail in practice; a fixed id still satisfies the gateway, which is all this needs.
		return "probe"
	}

	return "probe-" + hex.EncodeToString(raw[:])
}

func cachingGatewayFor(baseURL string) (cachingGateway, bool) {
	for _, gateway := range cachingGateways {
		if HostMatches(baseURL, gateway.host) {
			return gateway, true
		}
	}

	return cachingGateway{}, false
}

// gatewayTransport applies a cachingGateway's per-(run, agent) session header and body splice to chat completions; any other path passes through untouched.
type gatewayTransport struct {
	base    http.RoundTripper
	agent   string
	gateway cachingGateway
}

// CloseIdleConnections forwards to the wrapped transport; see closeIdle.
func (t *gatewayTransport) CloseIdleConnections() { closeIdle(t.base) }

// closeIdle lets an http.Client holding a wrapper transport still release its sockets: http.Client.CloseIdleConnections type-asserts its Transport to an interface carrying the method, so a wrapper without a forwarder silently does nothing.
func closeIdle(base http.RoundTripper) {
	closer, ok := base.(interface{ CloseIdleConnections() })
	if ok {
		closer.CloseIdleConnections()
	}
}

// RoundTrip implements http.RoundTripper.
func (t *gatewayTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}

	if req.URL == nil || !strings.HasSuffix(req.URL.Path, chatCompletionsPath) {
		return base.RoundTrip(req) //nolint:wrapcheck // pass a non-chat request through verbatim
	}

	// RoundTrip must not modify the request it is handed, so mutate a clone that keeps the caller's context.
	ctx := req.Context()
	req = req.Clone(ctx)

	sessionID := composeSessionID(runIDFromContext(ctx), t.agent)
	if sessionID == "" && t.gateway.sessionRequired {
		// Outside a run there is nothing to keep a cache warm FOR, so this
		// identifies the request rather than grouping it: one probe, one id.
		sessionID = composeSessionID(unrunSessionID(), t.agent)
	}

	if sessionID != "" && t.gateway.sessionHeader != "" {
		req.Header.Set(t.gateway.sessionHeader, sessionID)
	}

	splice, errPrefix := t.gateway.bodySplice()
	if splice != nil {
		err := rewriteBody(req, splice)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", errPrefix, err)
		}
	}

	return base.RoundTrip(req) //nolint:wrapcheck // surface the base transport's error verbatim, per the RoundTripper contract
}

// bodySplice is nil for a gateway with no body change: rewriting anyway would splice in a key named "" and re-serialize for nothing.
func (g cachingGateway) bodySplice() (func([]byte) []byte, string) {
	if g.splice != nil {
		return g.splice, g.spliceErr
	}

	if g.field != "" {
		return g.withAutoCaching, g.name + " caching"
	}

	return nil, ""
}

// withAutoCaching leaves an existing field alone rather than merging into it: steps never sends one, so one present is somebody's deliberate choice.
func (g cachingGateway) withAutoCaching(body []byte) []byte {
	var doc map[string]json.RawMessage

	err := json.Unmarshal(body, &doc)
	if err != nil {
		return body
	}

	if _, present := doc[g.field]; present {
		return body
	}

	doc[g.field] = g.value

	return encodeDoc(doc, body)
}
