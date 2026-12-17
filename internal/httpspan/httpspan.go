// Package httpspan traces a request steps makes to a server it does not run: one client span per attempt, named by method and host, with its status and, for an API whose paths name no secret, its path. Never its query, and never a trace header to the server: a third party is not part of steps' trace.
package httpspan

import (
	"context"
	"net/http"
	"net/url"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/embedded"
)

// Detail is how much of a request's URL its span records.
type Detail int

const (
	// Host is for a URL an author or a model wrote, whose path can carry a credential (a Slack webhook, a Telegram bot token).
	Host Detail = iota
	// Path is for an API whose paths name resources, never credentials.
	Path
)

// Transport traces every request base sends. A nil base is http.DefaultTransport.
func Transport(base http.RoundTripper, detail Detail) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}

	return closer{
		RoundTripper: otelhttp.NewTransport(base,
			otelhttp.WithTracerProvider(provider{detail: detail}),
			otelhttp.WithPropagators(propagation.NewCompositeTextMapPropagator()),
			otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string { return r.Method + " " + r.URL.Host }),
		),
		base: base,
	}
}

// closer hands http.Client.CloseIdleConnections to the base, which otelhttp's transport does not: a client's idle keep-alives would otherwise outlive the caller that asked them closed.
type closer struct {
	http.RoundTripper

	base http.RoundTripper
}

func (c closer) CloseIdleConnections() {
	if idle, ok := c.base.(interface{ CloseIdleConnections() }); ok {
		idle.CloseIdleConnections()
	}
}

// Detach is ctx without its span, for a client that outlives the request that built it: its requests are traces of their own rather than children of a span long ended.
func Detach(ctx context.Context) context.Context {
	return trace.ContextWithSpanContext(ctx, trace.SpanContext{})
}

type retryKey struct{}

type retry struct {
	resend int
	waited time.Duration
}

// Retry is ctx for a request sent again: its span says which resend it is and how long the client waited in all before it, and the span the retry happens under gets a steps.http.retry event saying the same, so a check that waited out a Retry-After reads as having waited.
func Retry(ctx context.Context, resend int, waited time.Duration) context.Context {
	attrs := retryAttributes(retry{resend: resend, waited: waited})
	trace.SpanFromContext(ctx).AddEvent("steps.http.retry", trace.WithAttributes(attrs...))

	return context.WithValue(ctx, retryKey{}, retry{resend: resend, waited: waited})
}

func retryAttributes(r retry) []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.Int("http.request.resend_count", r.resend),
		attribute.Float64("steps.http.retry.wait", r.waited.Seconds()),
	}
}

type provider struct {
	embedded.TracerProvider

	detail Detail
}

func (p provider) Tracer(name string, opts ...trace.TracerOption) trace.Tracer {
	return tracer{name: name, opts: opts, detail: p.detail}
}

type tracer struct {
	embedded.Tracer

	name   string
	opts   []trace.TracerOption
	detail Detail
}

func (t tracer) Start(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	// Per request, as otelhttp's own default: a provider installed when the client was built may since have been shut down and replaced, and a test's rides in its context.
	tp := otel.GetTracerProvider()
	if parent := trace.SpanFromContext(ctx); parent.SpanContext().IsValid() {
		tp = parent.TracerProvider()
	}

	if r, ok := ctx.Value(retryKey{}).(retry); ok {
		opts = append(opts, trace.WithAttributes(retryAttributes(r)...))
	}

	ctx, span := tp.Tracer(t.name, t.opts...).Start(ctx, name, opts...)

	return ctx, redacted{Span: span, detail: t.detail}
}

// redacted replaces otelhttp's url.full, which carries the path and every query key, with the scheme and, under Path, the path.
type redacted struct {
	trace.Span

	detail Detail
}

func (s redacted) SetAttributes(attrs ...attribute.KeyValue) {
	kept := make([]attribute.KeyValue, 0, len(attrs)+1)

	for _, attr := range attrs {
		if attr.Key != "url.full" {
			kept = append(kept, attr)

			continue
		}

		parsed, err := url.Parse(attr.Value.AsString())
		if err != nil {
			continue
		}

		kept = append(kept, attribute.String("url.scheme", parsed.Scheme))
		if s.detail == Path {
			kept = append(kept, attribute.String("url.path", parsed.Path))
		}
	}

	s.Span.SetAttributes(kept...)
}
