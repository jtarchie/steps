// Package mcp is the shared MCP (Model Context Protocol) client layer: it
// connects to a configured mcp_servers: entry (config.MCPServer) over either
// Streamable HTTP (endpoint:) or a local subprocess speaking newline-
// delimited JSON on stdin/stdout (command:, see stdio.go), lists its tools,
// and calls one. internal/agent (a tool source for agent steps) and
// internal/resource (a check/in/out backend) both build on this package
// rather than importing the vendored SDK directly, so both share one
// transport/auth implementation.
//
// Bearer and oauth auth are both supported (see config.MCPServerAuth); oauth
// token refresh (reading and writing the login through the Vault) and the
// interactive `steps mcp login` bootstrap live in oauth.go/login.go respectively.
package mcp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"golang.org/x/oauth2"

	"github.com/jtarchie/steps/internal/config"
)

// clientImplementation identifies steps itself to a connected MCP server.
//
//nolint:gochecknoglobals // static, read-only
var clientImplementation = &sdkmcp.Implementation{Name: "steps", Version: "dev"}

// Client is a live connection to one MCP server: list its tools, call one,
// and close when done. It wraps a *sdkmcp.ClientSession so callers never
// import the vendored SDK directly.
type Client interface {
	ListTools(ctx context.Context) ([]*sdkmcp.Tool, error)
	CallTool(ctx context.Context, name string, args map[string]any) (*sdkmcp.CallToolResult, error)
	Close() error
}

type sessionClient struct {
	session *sdkmcp.ClientSession
	// pipeline and server are whose credential a refusal speaks for.
	pipeline string
	server   config.MCPServer
}

// handshakeTimeout bounds connecting to a server and negotiating a protocol
// version with it — not any work done afterwards.
//
// Only preflight ever imposed a deadline on an MCP call, and preflight runs
// once at startup. The production paths (internal/agent's buildMCPTools in mcptool.go,
// internal/resource's check/in/out) pass the caller's context straight
// through, and a step only carries a deadline if the pipeline author wrote
// `timeout:` — which trigger polling has no way to set at all. A server that
// accepts a connection and then never answers `initialize`, or a subprocess
// that spawns and says nothing, therefore blocked a `steps web` poll loop
// for as long as the process lived, with the resource simply never checked
// again. Preflight passing at startup says nothing about an hour later.
//
// Generous on purpose: a cold `npx` may fetch a package before the server it
// starts says anything. This is the boundary between slow and hung, not a
// performance budget. Tool CALLS are deliberately not bounded here — those
// can be legitimately long-running, and `timeout:` is where a step says so.
const handshakeTimeout = 60 * time.Second

// maxToolPages bounds how many times ListTools will follow a NextCursor.
//
// The loop's exit condition is supplied by the server, which is the one party
// here that is not trusted to be correct: a cursor that never empties, or one
// that repeats, means the loop never ends and the slice never stops growing.
// A deadline is not the answer, because response caching can serve a repeated
// cursor without a network round trip at all — no request, nothing for a
// cancelled context to interrupt, just an allocation loop until the process
// dies.
//
// A thousand pages is far past any real server (page sizes are typically tens
// to hundreds of tools) and reached in seconds by a broken one, so it
// separates the two cases without having to guess at a legitimate ceiling.
const maxToolPages = 1000

// ListTools returns every tool the server exposes, following pagination
// until the server stops returning a NextCursor.
func (c *sessionClient) ListTools(ctx context.Context) ([]*sdkmcp.Tool, error) {
	var (
		tools  []*sdkmcp.Tool
		cursor string
	)

	// Cursors already followed. A server that cycles A→B→A is not making
	// progress, and noticing that is cheaper and clearer than waiting for the
	// page limit to notice for us.
	seen := make(map[string]struct{})

	// Bounded for the same reason as the handshake: listing tools is protocol
	// setup, and a server that accepts the request and never answers should
	// not be able to hold a step or a watch poll open indefinitely.
	listCtx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()

	for page := range maxToolPages {
		result, err := c.session.ListTools(listCtx, &sdkmcp.ListToolsParams{Cursor: cursor})
		if err != nil {
			return nil, fmt.Errorf("mcp: list tools: %w", err)
		}

		tools = append(tools, result.Tools...)

		if result.NextCursor == "" {
			return tools, nil
		}

		if _, repeated := seen[result.NextCursor]; repeated {
			return nil, fmt.Errorf(
				"mcp: list tools: server repeated pagination cursor %q after %d pages — it is not advancing",
				result.NextCursor, page+1)
		}

		seen[result.NextCursor] = struct{}{}
		cursor = result.NextCursor
	}

	return nil, fmt.Errorf("mcp: list tools: server did not finish paginating after %d pages", maxToolPages)
}

func (c *sessionClient) CallTool(ctx context.Context, name string, args map[string]any) (*sdkmcp.CallToolResult, error) {
	// The trace rides params._meta, unprefixed, as the MCP semantic conventions ask: a stdio server has no headers to carry it in.
	carrier := propagation.MapCarrier{}
	otel.GetTextMapPropagator().Inject(ctx, carrier)

	params := &sdkmcp.CallToolParams{Name: name, Arguments: args}
	if len(carrier) > 0 {
		params.Meta = sdkmcp.Meta{}
		for key, value := range carrier {
			params.Meta[key] = value
		}
	}

	ctx, slot := withRefusalSlot(ctx)

	result, err := c.session.CallTool(ctx, params)
	if err != nil {
		if challenge := slot.get(); challenge != nil {
			refusal := &ScopeRefusal{
				Pipeline: c.pipeline, Server: c.server.Name, Tool: name,
				Required: challenge.required, Detail: challenge.detail,
				oauth: c.server.Auth.OAuth(), envVar: c.server.Auth.APIKeyEnv,
			}
			noteRefusal(ctx, c.pipeline, c.server, refusal)

			return nil, fmt.Errorf("mcp: call tool %q: %w", name, refusal)
		}

		return nil, fmt.Errorf("mcp: call tool %q: %w", name, err)
	}

	return result, nil
}

func (c *sessionClient) Close() error {
	err := c.session.Close()
	if err != nil {
		return fmt.Errorf("mcp: close: %w", err)
	}

	return nil
}

// Connect opens a session to srv, over whichever transport it's configured
// for (see config.MCPServer.IsStdio/newTransport). For an HTTP server, per
// its configured auth (see config.MCPServerAuth): "bearer" reads a static
// token from the named env var (mirroring internal/agent/llmclient's
// LookupAPIKey with required set); "oauth" loads the pipeline's login from the Vault as a
// self-refreshing token (see oauth.go) — never an interactive flow here,
// that's `steps mcp login` (login.go) alone. "" / "none" connects
// unauthenticated. A stdio server is always unauthenticated by construction
// (config.validateMCPServerTransport rejects any other auth.type at load
// time), since there is no HTTP request to attach a token to.
func Connect(ctx context.Context, pipeline string, srv config.MCPServer) (Client, error) {
	// The OUTER ctx, deliberately: for a stdio server this is what binds the
	// subprocess lifetime, and for an oauth one it is what the token source
	// refreshes against. Both have to outlive the handshake below.
	transport, err := newTransport(ctx, pipeline, srv)
	if err != nil {
		return nil, err
	}

	client := sdkmcp.NewClient(clientImplementation, nil)

	handshakeCtx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()

	session, err := client.Connect(handshakeCtx, transport, nil)
	if err != nil {
		return nil, fmt.Errorf("mcp: connect to %q: %w", srv.Name, err)
	}

	return &sessionClient{session: session, pipeline: pipeline, server: srv}, nil
}

// newTransport selects the transport srv is configured for.
// config.validateMCPServerTransport guarantees exactly one of
// Command/Endpoint is set, so the stdio branch (stdio.go) is the whole
// stdio case; the fallthrough is the original Streamable HTTP path,
// unchanged.
func newTransport(ctx context.Context, pipeline string, srv config.MCPServer) (sdkmcp.Transport, error) {
	if srv.IsStdio() && srv.Image != "" {
		return imageTransport(ctx, srv)
	}

	if srv.IsStdio() {
		return commandTransport(ctx, srv), nil
	}

	httpClient, err := authorizedHTTPClient(ctx, pipeline, srv)
	if err != nil {
		return nil, err
	}

	base := httpClient.Transport
	if base == nil {
		base = http.DefaultTransport
	}

	httpClient.Transport = scopeWatch{base: base}

	// No standalone SSE stream: the go-sdk client otherwise opens a long-lived
	// GET straight after initialize, and a server that serves one request per
	// session at a time leaves the `notifications/initialized` POST queued
	// behind a stream that never ends — connect then fails at handshakeTimeout
	// against a server answering every other client fine (mcp.honeybadger.io).
	// The stream carries only server-initiated messages, which nothing here
	// consumes: a session connects, lists tools, calls them, closes.
	return &sdkmcp.StreamableClientTransport{
		Endpoint:             srv.Endpoint,
		HTTPClient:           httpClient,
		DisableStandaloneSSE: true,
	}, nil
}

// authorizedHTTPClient builds the *http.Client Connect's transport uses,
// per srv.Auth.Type.
func authorizedHTTPClient(ctx context.Context, pipeline string, srv config.MCPServer) (*http.Client, error) {
	switch srv.Auth.Type {
	case "", config.MCPAuthNone:
		return tracedClient(), nil
	case config.MCPAuthBearer:
		token, err := bearerTokenFor(ctx, srv)
		if err != nil {
			return nil, fmt.Errorf("mcp server %q: %w", srv.Name, err)
		}

		return sameOriginOnly(oauth2.NewClient(context.WithValue(ctx, oauth2.HTTPClient, tracedClient()), oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token}))), nil
	case config.MCPAuthOAuth:
		ts, err := oauthTokenSource(ctx, pipeline, srv)
		if err != nil {
			return nil, err
		}

		return sameOriginOnly(oauth2.NewClient(context.WithValue(ctx, oauth2.HTTPClient, tracedClient()), ts)), nil
	default:
		return nil, fmt.Errorf("mcp server %q: unknown auth.type %q", srv.Name, srv.Auth.Type)
	}
}

// sameOriginOnly refuses a redirect off the endpoint's scheme+host+port: oauth2.Transport sets Authorization on every hop, undoing net/http's cross-host strip. go-sdk v1.9.1 refuses one too, but only while MCPGODEBUG=followallredirects=1 is unset, and setting CheckRedirect here switches its check off, so its method rule is kept as well.
func sameOriginOnly(client *http.Client) *http.Client {
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		const maxRedirects = 10

		if len(via) >= maxRedirects {
			return fmt.Errorf("stopped after %d redirects", maxRedirects)
		}

		from := via[0].URL
		if req.URL.Scheme != from.Scheme || !strings.EqualFold(req.URL.Host, from.Host) {
			return fmt.Errorf("mcp: refusing redirect from %s://%s to %s://%s: the server's credentials would go to another host", from.Scheme, from.Host, req.URL.Scheme, req.URL.Host)
		}

		if req.Method != via[0].Method {
			return fmt.Errorf("mcp: refusing redirect that changes the method from %s to %s", via[0].Method, req.Method)
		}

		return nil
	}

	return client
}

// tracedClient is the base every MCP request goes through, so a call made under a tool's span is traced beneath it.
func tracedClient() *http.Client {
	return &http.Client{Transport: otelhttp.NewTransport(http.DefaultTransport)}
}

// lookupBearerToken reads a bearer token from the OS environment variable
// named by envVar — mirrors internal/agent/llmclient's LookupAPIKey
// with required set (mcp cannot import llmclient), exactly (a missing/empty variable is a hard error, not a silently blank
// Authorization header).
func lookupBearerToken(envVar string) (string, error) {
	if envVar == "" {
		return "", errors.New("auth.type: bearer requires api_key_env")
	}

	val, ok := os.LookupEnv(envVar)
	if !ok || val == "" {
		return "", fmt.Errorf("environment variable %q (api_key_env) is not set", envVar)
	}

	return val, nil
}
