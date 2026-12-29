package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/jtarchie/steps/internal/telemetry"
	"github.com/jtarchie/steps/internal/web"
)

// daemonClient is the HTTP half of every verb that talks to a daemon: `steps pipeline`, `runs abort` and `mcp login`.
type daemonClient struct {
	// target is the base URL with any userinfo REMOVED, which makes it both the address requests are built against and the one form of it that is safe to print. Every message below names it, and a password that travelled in a flag would otherwise reach a terminal, a CI log and a bug report.
	target string
	// Empty unless the target carried credentials. Held apart so they go in the Authorization header rather than in a URL a redirect or a proxy would carry them into.
	username string
	password string
	http     *http.Client
}

// A set runs every validator the daemon has, so it is not instant — and a daemon that stopped answering must say so rather than hang a terminal.
const daemonTimeout = 30 * time.Second

func newDaemonClient(target string) (*daemonClient, error) {
	err := checkTarget(target)
	if err != nil {
		return nil, err
	}

	base, username, password := splitTargetCredentials(target)
	if username == "" && password == "" {
		username, password = exportedCredentials(base)
	}

	warnCleartext(base, username, password)

	return &daemonClient{
		target:   base,
		username: username,
		password: password,
		// Keep-alives off: a verb makes one or two requests and the process
		// exits, so a pooled connection buys nothing and leaves the daemon
		// holding a socket for a terminal that has gone.
		http: &http.Client{
			Timeout:   daemonTimeout,
			Transport: telemetry.Transport(&http.Transport{DisableKeepAlives: true}),
		},
	}, nil
}

// checkTarget is the one refusal every --target goes through. A target that does not parse cannot have its credentials taken off, and every message after this one would quote it — url.Parse's own error included.
func checkTarget(target string) error {
	parsed, err := url.Parse(strings.TrimSuffix(target, "/"))
	if err != nil {
		return errors.New("--target does not parse as a URL; check its syntax, percent-encoding any / : @ # in the password (not repeated here, as it may carry one)")
	}

	// A bare host:port parses with the host as its scheme, and the request built from it fails far from the flag that caused it.
	if (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return errors.New("--target must be an http:// or https:// URL naming a host, as http://127.0.0.1:8088")
	}

	return nil
}

// warnCleartext is decision 21: Basic credentials over plain http are readable by anything on the path, which loopback has none of. A warning, not a refusal, because a trusted LAN or tunnel is a legitimate place to run one.
func warnCleartext(base, username, password string) {
	if username == "" && password == "" {
		return
	}

	parsed, err := url.Parse(base)
	if err != nil || parsed.Scheme != "http" || loopbackOnly(net.JoinHostPort(parsed.Hostname(), "0")) {
		return
	}

	slog.Warn("target.cleartext_credentials", "target", base, "fix", "use https:// for a daemon on another machine, or reach it through a tunnel")
}

// splitTargetCredentials takes the userinfo off a target URL, returning the address to talk to and the credentials to send. A target that does not parse comes back untouched and credential-free; checkTarget refuses one before it gets here.
func splitTargetCredentials(target string) (string, string, string) {
	trimmed := strings.TrimSuffix(target, "/")

	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.User == nil {
		return trimmed, "", ""
	}

	username := parsed.User.Username()
	password, _ := parsed.User.Password()
	parsed.User = nil

	return strings.TrimSuffix(parsed.String(), "/"), username, password
}

// exportedCredentials is STEPS_TARGET's userinfo when it names the same daemon as base: a password in --target is in the process's arguments, readable by anybody on the machine, and run and follow cannot read their target from the environment (it would send every local run away), so the exported one is where their credentials can live instead. Only for the same scheme and host, or a --target elsewhere would be handed them.
func exportedCredentials(base string) (string, string) {
	exported, username, password := splitTargetCredentials(os.Getenv("STEPS_TARGET"))
	if username == "" && password == "" {
		return "", ""
	}

	want, err := url.Parse(base)
	if err != nil {
		return "", ""
	}

	got, err := url.Parse(exported)
	if err != nil || got.Scheme != want.Scheme || got.Host != want.Host {
		return "", ""
	}

	return username, password
}

// pipelineName is a name namedPipeline accepted, the only kind pipelinePath takes.
type pipelineName string

// pipelinePath escapes every segment, the name too, so a run id or job name holding "/", "?" or "#" stays one segment rather than becoming another route.
func pipelinePath(name pipelineName, segs ...string) string {
	escaped := make([]string, 0, len(segs)+1)
	escaped = append(escaped, url.PathEscape(string(name)))

	for _, seg := range segs {
		escaped = append(escaped, url.PathEscape(seg))
	}

	return "/api/pipelines/" + strings.Join(escaped, "/")
}

// Held is what the daemon answers for a pipeline name. Present is false for a pipeline the daemon does not serve, which is a set creating one rather than an error; Broken is why, when the daemon holds it and a restart could not serve it — a set then repairs it.
type Held struct {
	Config  web.PipelineConfig
	Present bool
	Broken  string
}

// absent is a name the daemon holds nothing under, served or broken, which a set then expects to stay true until it lands.
func (h Held) absent() bool {
	return !h.Present && h.Broken == ""
}

func (c *daemonClient) get(name pipelineName) (Held, error) {
	var current web.PipelineConfig

	status, body, err := c.do(http.MethodGet, pipelinePath(name), nil)
	if err != nil {
		return Held{Config: current}, err
	}

	if status == http.StatusNotFound {
		var missing struct {
			Broken string `json:"broken"`
			SHA    string `json:"sha"`
		}

		_ = json.Unmarshal(body, &missing)

		// The held sha, so a repair is compare-and-set against what the daemon holds rather than a blind overwrite of it.
		current.SHA = missing.SHA

		return Held{Config: current, Broken: missing.Broken}, nil
	}

	if status != http.StatusOK {
		return Held{Config: current}, daemonError(c.target, status, body)
	}

	err = json.Unmarshal(body, &current)
	if err != nil {
		return Held{Config: current}, fmt.Errorf("could not read the daemon's answer: %w", err)
	}

	return Held{Config: current, Present: true}, nil
}

func (c *daemonClient) list() ([]web.PipelineSummary, error) {
	status, body, err := c.do(http.MethodGet, "/api/pipelines", nil)
	if err != nil {
		return nil, err
	}

	if status != http.StatusOK {
		return nil, daemonError(c.target, status, body)
	}

	var rows []web.PipelineSummary

	err = json.Unmarshal(body, &rows)
	if err != nil {
		return nil, fmt.Errorf("could not read the daemon's answer: %w", err)
	}

	return rows, nil
}

func (c *daemonClient) resources(name pipelineName) ([]web.ResourceJSON, error) {
	status, body, err := c.do(http.MethodGet, pipelinePath(name, "resources"), nil)
	if err != nil {
		return nil, err
	}

	if status != http.StatusOK {
		return nil, daemonError(c.target, status, body)
	}

	var rows []web.ResourceJSON

	err = json.Unmarshal(body, &rows)
	if err != nil {
		return nil, fmt.Errorf("could not read the daemon's answer: %w", err)
	}

	return rows, nil
}

func (c *daemonClient) set(name pipelineName, req web.SetRequest) (web.SetResult, error) {
	var result web.SetResult

	payload, err := json.Marshal(req)
	if err != nil {
		return result, fmt.Errorf("could not encode the configuration: %w", err)
	}

	status, body, err := c.do(http.MethodPut, pipelinePath(name), payload)
	if err != nil {
		return result, err
	}

	if status == http.StatusConflict {
		return result, fmt.Errorf("%w — re-read it with `steps pipeline get` and try again", daemonError(c.target, status, body))
	}

	if status != http.StatusOK {
		return result, daemonError(c.target, status, body)
	}

	err = json.Unmarshal(body, &result)
	if err != nil {
		return result, fmt.Errorf("could not read the daemon's answer: %w", err)
	}

	return result, nil
}

func (c *daemonClient) destroy(name pipelineName) error {
	status, body, err := c.do(http.MethodDelete, pipelinePath(name), nil)
	if err != nil {
		return err
	}

	if status != http.StatusNoContent {
		return daemonError(c.target, status, body)
	}

	return nil
}

func (c *daemonClient) pause(name pipelineName, verb string) error {
	return c.post(pipelinePath(name, verb), http.StatusNoContent)
}

// startLogin sends c.target as the address to build the redirect from — the field the credentials were already taken off of.
func (c *daemonClient) startLogin(ctx context.Context, name pipelineName, server string) (web.LoginStatus, error) {
	payload, err := json.Marshal(web.LoginRequest{Base: c.target})
	if err != nil {
		return web.LoginStatus{}, fmt.Errorf("could not encode the login request: %w", err)
	}

	return c.login(ctx, http.MethodPost, name, server, payload, http.StatusAccepted)
}

func (c *daemonClient) loginStatus(ctx context.Context, name pipelineName, server string) (web.LoginStatus, error) {
	return c.login(ctx, http.MethodGet, name, server, nil, http.StatusOK)
}

func (c *daemonClient) login(ctx context.Context, method string, name pipelineName, server string, payload []byte, want int) (web.LoginStatus, error) {
	var status web.LoginStatus

	code, body, err := c.doContext(ctx, method, pipelinePath(name, "mcp", server, "login"), payload)
	if err != nil {
		return status, err
	}

	if code != want {
		return status, daemonError(c.target, code, body)
	}

	err = json.Unmarshal(body, &status)
	if err != nil {
		return status, fmt.Errorf("could not read the daemon's answer: %w", err)
	}

	return status, nil
}

// post is a bodiless verb whose only answer worth reading is a refusal.
func (c *daemonClient) post(path string, want int) error {
	return c.send(path, nil, want)
}

// send is post with a JSON body.
func (c *daemonClient) send(path string, payload []byte, want int) error {
	status, body, err := c.do(http.MethodPost, path, payload)
	if err != nil {
		return err
	}

	if status != want {
		return daemonError(c.target, status, body)
	}

	return nil
}

func (c *daemonClient) rename(from pipelineName, to string) error {
	payload, err := json.Marshal(map[string]string{"to": to})
	if err != nil {
		return fmt.Errorf("could not encode the new name: %w", err)
	}

	status, body, err := c.do(http.MethodPost, pipelinePath(from, "rename"), payload)
	if err != nil {
		return err
	}

	if status != http.StatusNoContent {
		return daemonError(c.target, status, body)
	}

	return nil
}

// do is one request, with the body read whatever the status.
func (c *daemonClient) do(method, path string, payload []byte) (int, []byte, error) {
	return c.doContext(context.Background(), method, path, payload)
}

// doContext is do for a verb that waits on something: a login polls for as long as a person takes, and Ctrl-C has to end the request in flight rather than the one after it.
func (c *daemonClient) doContext(ctx context.Context, method, path string, payload []byte) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, daemonTimeout)
	defer cancel()

	if payload == nil {
		return c.roundTrip(ctx, c.http, method, path, nil, "")
	}

	return c.roundTrip(ctx, c.http, method, path, bytes.NewReader(payload), "application/json")
}

// daemonAnswerMax bounds what a terminal buffers of one answer: well past the largest the daemon sends (a served configuration, capped at 8 MiB on the way in, as JSON), short of a misbehaving server exhausting memory.
const daemonAnswerMax = 64 << 20

// hc is a parameter because an upload drops the verbs' 30-second bound and must keep everything else.
func (c *daemonClient) roundTrip(ctx context.Context, hc *http.Client, method, path string, body io.Reader, contentType string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.target+path, body)
	if err != nil {
		return 0, nil, fmt.Errorf("could not build the request: %w", err)
	}

	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}

	if c.username != "" || c.password != "" {
		req.SetBasicAuth(c.username, c.password)
	}

	resp, err := hc.Do(req)
	if err != nil {
		return 0, nil, c.unanswered(method, err)
	}

	defer func() { _ = resp.Body.Close() }()

	answer, err := io.ReadAll(io.LimitReader(resp.Body, daemonAnswerMax+1))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("could not read the daemon's answer: %w", err)
	}

	if len(answer) > daemonAnswerMax {
		return resp.StatusCode, nil, fmt.Errorf("the steps daemon at %s answered with more than %d bytes, larger than any answer it sends", c.target, daemonAnswerMax)
	}

	return resp.StatusCode, answer, nil
}

// unanswered keeps sent-and-not-answered apart from unreachable: "start one" sends somebody to start a second daemon on the same state file, and only a write has a change that may still be applying.
func (c *daemonClient) unanswered(method string, err error) error {
	var urlErr *url.Error
	if !errors.As(err, &urlErr) || !urlErr.Timeout() {
		return fmt.Errorf("could not reach the steps daemon at %s: %w (start one with: steps web)", c.target, err)
	}

	if method == http.MethodGet {
		return fmt.Errorf("the steps daemon at %s did not answer in time: %w", c.target, err)
	}

	return fmt.Errorf("the steps daemon at %s did not answer in time, so the change may still be applying — check with: steps pipeline list: %w", c.target, err)
}

// The refusal becomes the sentence the terminal that asked prints, which is the whole reason this transport is HTTP rather than a row write.
func daemonError(target string, status int, body []byte) error {
	// The body of a 401 is echo's own "Unauthorized", which names neither what is missing nor where it goes.
	if status == http.StatusUnauthorized {
		return fmt.Errorf("%s asked for credentials it did not get — export STEPS_TARGET=http://user:password@host (or put them in --target's URL)", target)
	}

	message := strings.TrimSpace(string(body))

	// echo wraps a refusal as {"message": ...}, and the message is the part a person acts on.
	var wrapped struct {
		Message string `json:"message"`
	}

	if json.Unmarshal(body, &wrapped) == nil && wrapped.Message != "" {
		message = wrapped.Message
	}

	if message == "" {
		message = http.StatusText(status)
	}

	return fmt.Errorf("%s refused it: %s", target, message)
}
