// Package webhook turns one delivery into a version; expressions reach it compiled, so one can build a string but never decide that a signature is valid.
package webhook

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

var (
	// ErrUnauthorized is a delivery whose signature did not verify, including every delivery to a resource whose secret is empty.
	ErrUnauthorized = errors.New("webhook: signature did not verify")
	// ErrTooLarge is a body over the resource's max_body.
	ErrTooLarge = errors.New("webhook: body too large")
	// ErrExpression is a filter:/id:/version: that failed to evaluate against this delivery: the pipeline's fault, not the sender's, so it is answered 500 and the delivery can be redelivered once the pipeline is fixed.
	ErrExpression = errors.New("webhook: expression failed")
)

// DefaultMaxBody is the body cap when a resource sets no max_body.
const DefaultMaxBody = 1 << 20

// Request is one delivery as it arrived.
type Request struct {
	Method string
	Header http.Header
	Query  url.Values
	Body   []byte
	// parsed is shared by every copy, so Verify, Accept and each provider field read one parse of the body; nil re-parses per read.
	parsed *parsedBody
}

type parsedBody struct {
	once    sync.Once
	payload any
}

// NewRequest is a delivery whose body is parsed as JSON at most once, however many of Verify and Accept read it.
func NewRequest(method string, header http.Header, query url.Values, body []byte) Request {
	return Request{Method: method, Header: header, Query: query, Body: body, parsed: &parsedBody{}}
}

// payload is the body decoded as JSON, nil when it is not JSON; parsed lazily so Verify parses only for a scheme whose expressions read the body.
func (r Request) payload() any {
	if r.parsed == nil {
		return decodeJSON(r.Body)
	}

	r.parsed.once.Do(func() { r.parsed.payload = decodeJSON(r.Body) })

	return r.parsed.payload
}

// input is the delivery as an expression sees it.
func (r Request) input(provider, event string) Input {
	return Input{
		Provider: provider,
		Event:    event,
		Method:   r.Method,
		Headers:  flatten(r.Header),
		Query:    flatten(r.Query),
		Body:     string(r.Body),
		Payload:  r.payload(),
	}
}

// Provider is one sender's signature scheme and where it says what happened.
type Provider struct {
	// Verify reports whether the delivery was signed with secret. now is for the schemes that sign a timestamp.
	Verify func(r Request, secret []byte, now time.Time) bool
	// ID is the sender's own delivery id, or "" when it sends none.
	ID func(r Request) string
	// Event is what the sender says happened, or "".
	Event func(r Request) string
	// EventUnsigned marks an event read from a header the signature does not cover: whoever holds one signed body can send it under any event. It is left out of a version the pipeline keys with source.id (Receiver.version).
	EventUnsigned bool
	// Once, for a scheme that signs a timestamp and names a delivery only in an unsigned header or not at all, is the signed text: the same twice is a replay, whatever id it came under.
	Once func(r Request) string
	// Handshake, when set, answers a verified delivery that is the sender checking the URL rather than reporting anything.
	Handshake func(r Request) ([]byte, bool)
	// Secret, when set, turns the configured secret into the key; a nil Secret uses its bytes.
	Secret func(raw string) ([]byte, error)
	// Signed names the headers that carry the credential, which never reach headers.json; the first is the one Verify reads.
	Signed []string
}

func (p Provider) once(r Request) string {
	if p.Once == nil {
		return ""
	}

	return p.Once(r)
}

// Input is what an expression sees: the delivery, already verified.
type Input struct {
	Provider string
	Event    string
	Method   string
	Headers  map[string]string
	Query    map[string]string
	Body     string
	Payload  any
}

// Receiver is one webhook resource, compiled.
type Receiver struct {
	Provider string
	// Scheme is provider: custom's signature, and nil for every other provider.
	Scheme *Scheme
	// SecretEnv names the variable holding the secret; the caller reads it from the environment per delivery, so a rotated secret needs no reload, or looks it up when the name is a key of the resource's secrets:, where a rotation arrives within the lookup's ttl.
	SecretEnv string
	MaxBody   int64
	// Filter, when set, drops a delivery it answers false for.
	Filter func(Input) (bool, error)
	// ID, when set, replaces the sender's delivery id.
	ID func(Input) (string, error)
	// Version projects extra fields into the version, by name.
	Version map[string]func(Input) (string, error)
}

// Delivery is what gets recorded: the version, and the payload a get writes out.
type Delivery struct {
	Version map[string]any
	Body    []byte
	Headers map[string]string
	// Once is Provider.Once's answer, "" for a scheme without one.
	Once string
}

// Result is what one delivery came to. At most one of Handshake and Filtered is set; with neither, Delivery is to be recorded.
type Result struct {
	Delivery  Delivery
	Handshake []byte
	Filtered  bool
}

// CapBody lowers the cap to ceiling where it is higher, the unset one included; 0 is no ceiling.
func (r *Receiver) CapBody(ceiling int64) {
	limit := r.MaxBody
	if limit <= 0 {
		limit = DefaultMaxBody
	}

	if ceiling > 0 && ceiling < limit {
		r.MaxBody = ceiling
	}
}

// ReadBody reads a delivery's body under the cap, answering ErrTooLarge rather than a truncated body.
func (r *Receiver) ReadBody(w http.ResponseWriter, req *http.Request) ([]byte, error) {
	limit := r.MaxBody
	if limit <= 0 {
		limit = DefaultMaxBody
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, limit))

	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return nil, ErrTooLarge
	}

	if err != nil {
		return nil, fmt.Errorf("webhook: reading the body: %w", err)
	}

	return body, nil
}

// provider is the table entry, or for custom, one built around the resource's own Scheme.
func (r *Receiver) provider() (Provider, bool) {
	if r.Provider == Custom {
		if r.Scheme == nil {
			return Provider{}, false
		}

		return Provider{Verify: r.Scheme.Verify, ID: none, Event: none, Once: r.Scheme.once(), Signed: []string{r.Scheme.Header}}, true
	}

	provider, ok := Providers[r.Provider]

	return provider, ok
}

// Verify checks the delivery's signature. An empty secret verifies nothing.
func (r *Receiver) Verify(req Request, secret string, now time.Time) error {
	provider, ok := r.provider()
	if !ok || secret == "" {
		return ErrUnauthorized
	}

	key := []byte(secret)

	if provider.Secret != nil {
		decoded, err := provider.Secret(secret)
		if err != nil {
			return ErrUnauthorized
		}

		key = decoded
	}

	if !provider.Verify(req, key, now) {
		return ErrUnauthorized
	}

	return nil
}

// Accept runs a delivery that has already been verified through the pipeline's own expressions, in order: handshake, filter, id, version.
func (r *Receiver) Accept(request Request) (Result, error) {
	provider, ok := r.provider()
	if !ok {
		return Result{}, fmt.Errorf("webhook: unknown provider %q", r.Provider)
	}

	if request.parsed == nil {
		request.parsed = &parsedBody{}
	}

	in := request.input(r.Provider, provider.Event(request))

	if provider.Handshake != nil {
		if reply, ok := provider.Handshake(request); ok {
			return Result{Handshake: reply}, nil
		}
	}

	if r.Filter != nil {
		keep, err := r.Filter(in)
		if err != nil {
			return Result{}, fmt.Errorf("%w: filter: %w", ErrExpression, err)
		}

		if !keep {
			return Result{Filtered: true}, nil
		}
	}

	id, err := r.deliveryID(provider, request, in)
	if err != nil {
		return Result{}, err
	}

	version, err := r.version(in, id, provider.EventUnsigned)
	if err != nil {
		return Result{}, err
	}

	delivery := Delivery{Version: version, Body: request.Body, Headers: kept(request.Header, provider.Signed), Once: provider.once(request)}

	return Result{Delivery: delivery}, nil
}

// version is {id, event, ...what the pipeline projects}; event is left out when the sender names none, and when the pipeline gave the id and the event is one the sender does not sign: the id is then the whole of what makes two deliveries one, or a single signed body would be a new version under every event name it is sent with.
func (r *Receiver) version(in Input, id string, eventUnsigned bool) (map[string]any, error) {
	version := map[string]any{"id": id}
	if in.Event != "" && (r.ID == nil || !eventUnsigned) {
		version["event"] = in.Event
	}

	for name, project := range r.Version {
		value, err := project(in)
		if err != nil {
			return nil, fmt.Errorf("%w: version.%s: %w", ErrExpression, name, err)
		}

		version[name] = value
	}

	return version, nil
}

// deliveryID is the pipeline's id: when it has one, the sender's own id when it sends one, and random otherwise — never a hash of the body, which would swallow a legitimate repeat.
func (r *Receiver) deliveryID(provider Provider, request Request, in Input) (string, error) {
	if r.ID != nil {
		id, err := r.ID(in)
		if err != nil {
			return "", fmt.Errorf("%w: id: %w", ErrExpression, err)
		}

		if id == "" {
			return "", fmt.Errorf("%w: id: evaluated to an empty string", ErrExpression)
		}

		return id, nil
	}

	if id := provider.ID(request); id != "" {
		return id, nil
	}

	random := make([]byte, 16)
	_, _ = rand.Read(random)

	return hex.EncodeToString(random), nil
}

// flatten keys by lower-case name with the first value: what an expression indexes, and what headers.json holds.
func flatten(values map[string][]string) map[string]string {
	flat := make(map[string]string, len(values))

	for name, vals := range values {
		if len(vals) > 0 {
			flat[strings.ToLower(name)] = vals[0]
		}
	}

	return flat
}

// kept is headers.json: every header but the credentials. The token provider carries the secret itself in Authorization.
func kept(header http.Header, signed []string) map[string]string {
	flat := flatten(header)

	delete(flat, "authorization")
	delete(flat, "cookie")

	for _, name := range signed {
		delete(flat, strings.ToLower(name))
	}

	return flat
}

// decodeJSON keeps an integral number an int64: as float64 an id past 2^53 reads as its neighbour, and the second of two such deliveries is dropped as a redelivery of the first.
func decodeJSON(body []byte) any {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()

	var payload any

	err := decoder.Decode(&payload)
	if err != nil {
		return nil
	}

	_, err = decoder.Token()
	if !errors.Is(err, io.EOF) {
		return nil
	}

	payload, err = numbers(payload)
	if err != nil {
		return nil
	}

	return payload
}

// numbers replaces each json.Number with an int64 when it is one and a float64 otherwise, so neither expressions nor providers ever see a json.Number.
func numbers(node any) (any, error) {
	var err error

	switch v := node.(type) {
	case map[string]any:
		for key, child := range v {
			v[key], err = numbers(child)
			if err != nil {
				return nil, err
			}
		}
	case []any:
		for i, child := range v {
			v[i], err = numbers(child)
			if err != nil {
				return nil, err
			}
		}
	case json.Number:
		n, intErr := v.Int64()
		if intErr == nil {
			return n, nil
		}

		return v.Float64() //nolint:wrapcheck // decodeJSON drops the error: a number past float64 is a body json.Unmarshal refused too
	}

	return node, nil
}

// ParseRequest reads a captured delivery: a request line, headers, a blank line, and the body — everything after the blank line, byte for byte, whatever Content-Length says, since a hand-written capture rarely carries one.
func ParseRequest(raw []byte) (Request, error) {
	head, body, found := bytes.Cut(raw, []byte("\r\n\r\n"))
	if !found {
		head, body, found = bytes.Cut(raw, []byte("\n\n"))
	}

	if !found {
		return Request{}, errors.New("webhook: a captured request needs a blank line between its headers and its body")
	}

	// Concat, not append: head shares raw's array with body, and appending would write over the body's first bytes.
	parsed, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(slices.Concat(head, []byte("\r\n\r\n")))))
	if err != nil {
		return Request{}, fmt.Errorf("webhook: reading the captured request: %w", err)
	}

	return Request{Method: parsed.Method, Header: parsed.Header, Query: parsed.URL.Query(), Body: body}, nil
}
