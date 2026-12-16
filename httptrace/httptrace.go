// Package httptrace traces outbound HTTP calls and sends W3C traceparent.
//
// A call is traced only when its context carries a span (taken from ctx, or
// from gobind's fallback when the service uses it). A call without one goes
// out untouched: tracing it would start an unsampled trace and send
// sampled=00, which makes the called service drop its own trace.
//
// Every client gets exactly one client span per call, even when
// http.DefaultTransport is instrumented as well.
package httptrace

import (
	"net/http"

	"github.com/go-resty/resty/v2"
	"github.com/siprtcio/go-observability/gobind"
	"github.com/siprtcio/go-observability/otelsetup"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/trace"
)

// WrapTransport traces requests whose context already carries a span and
// passes the others straight to base.
func WrapTransport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	if _, ok := base.(parentOnlyTransport); ok {
		return base
	}
	return parentOnlyTransport{base: base, traced: otelhttp.NewTransport(base)}
}

// InstrumentDefaultTransport wraps http.DefaultTransport, used by every
// http.Client without a Transport of its own and by http.Get/Post. Call it
// once from main after otelsetup.Init.
func InstrumentDefaultTransport() {
	http.DefaultTransport = WrapTransport(http.DefaultTransport)
}

type parentOnlyTransport struct {
	base   http.RoundTripper
	traced http.RoundTripper
}

func (t parentOnlyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if trace.SpanContextFromContext(req.Context()).IsValid() {
		return t.traced.RoundTrip(req)
	}
	return t.base.RoundTrip(req)
}

// NewRestyClient returns a resty client with a traced transport, or a plain
// one when tracing is not enabled (otelsetup.Init not called or failed).
func NewRestyClient() *resty.Client {
	c := resty.New()
	if !otelsetup.Enabled() {
		return c
	}
	return c.SetTransport(Instrument(c.GetClient().Transport))
}

// WrapHTTPClient instruments c's transport (a nil c becomes a new client).
// With tracing disabled c is returned unchanged.
func WrapHTTPClient(c *http.Client) *http.Client {
	if c == nil {
		c = &http.Client{}
	}
	if !otelsetup.Enabled() {
		return c
	}
	c.Transport = Instrument(c.Transport)
	return c
}

// Instrument returns base with the gobind fallback in front of the
// parent-only tracing transport. A base that is already traced is not traced
// again.
func Instrument(base http.RoundTripper) http.RoundTripper {
	return gobind.Transport(WrapTransport(base))
}
