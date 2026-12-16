// Package gobind is an opt-in fallback that binds a request's span to the
// goroutine serving it, for code that does not pass context.Context yet.
//
// Passing ctx is always preferred, and every other package in this module
// takes the span from ctx first. When ctx carries no span, the logging
// handler, the outbound HTTP transport (httptrace) and amqptrace fall back to
// the span bound here, so a plain log line or an HTTP call deep in a handler
// still joins the request's trace.
//
// The fallback is active only after BindRequest (or Bind) has been used. Until
// then every lookup returns immediately, so services that do not opt in pay
// nothing.
//
// Go does not expose goroutine ids; this reads them from runtime.Stack. The
// binding is consulted only when ctx has no span, so a wrong lookup could at
// worst link to the wrong parent, never break a call. A goroutine started by a
// handler is not bound: pass it ctx.
package gobind

import (
	"context"
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/labstack/echo/v4"
	"go.opentelemetry.io/otel/trace"
)

var (
	bound  sync.Map // goroutine id -> context.Context
	active atomic.Bool
)

func goroutineID() uint64 {
	var buf [64]byte
	n := runtime.Stack(buf[:], false)
	b := buf[:n]
	i := len("goroutine ")
	var id uint64
	for i < len(b) && b[i] >= '0' && b[i] <= '9' {
		id = id*10 + uint64(b[i]-'0')
		i++
	}
	return id
}

// Bind binds ctx's span to the current goroutine until the returned function
// is called. It does nothing when ctx carries no valid span. Use it for work
// that is not an echo request, such as a queue handler.
func Bind(ctx context.Context) (unbind func()) {
	if ctx == nil || !trace.SpanContextFromContext(ctx).IsValid() {
		return func() {}
	}
	active.Store(true)
	id := goroutineID()
	bound.Store(id, ctx)
	return func() { bound.Delete(id) }
}

// Context returns the context bound to the current goroutine, if any.
func Context() (context.Context, bool) {
	if !active.Load() {
		return nil, false
	}
	v, ok := bound.Load(goroutineID())
	if !ok {
		return nil, false
	}
	return v.(context.Context), true
}

// SpanContext returns the valid span context bound to the current goroutine.
func SpanContext() (trace.SpanContext, bool) {
	ctx, ok := Context()
	if !ok {
		return trace.SpanContext{}, false
	}
	sc := trace.SpanContextFromContext(ctx)
	return sc, sc.IsValid()
}

// Resolve returns ctx when it carries a valid span, else ctx with the span
// bound to the current goroutine added (keeping ctx's deadline and values),
// else ctx unchanged. A nil ctx counts as context.Background().
//
// The bound span itself is reused, not only its SpanContext: a bare
// SpanContext carries the no-op tracer provider, and instrumentation that
// takes its tracer from the parent span (otelhttp) would then do nothing.
func Resolve(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if trace.SpanContextFromContext(ctx).IsValid() {
		return ctx
	}
	if b, ok := Context(); ok {
		if span := trace.SpanFromContext(b); span.SpanContext().IsValid() {
			return trace.ContextWithSpan(ctx, span)
		}
	}
	return ctx
}

// BindRequest is echo middleware that binds the request's span to the
// request goroutine for the duration of the handler. Register it after the
// tracing middleware (otelecho). It does nothing when the request has no span.
func BindRequest() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			unbind := Bind(c.Request().Context())
			defer unbind()
			return next(c)
		}
	}
}

// Transport adds the bound span to outbound requests whose context has none.
func Transport(next http.RoundTripper) http.RoundTripper {
	if next == nil {
		next = http.DefaultTransport
	}
	if _, ok := next.(fallbackTransport); ok {
		return next
	}
	return fallbackTransport{next: next}
}

type fallbackTransport struct{ next http.RoundTripper }

func (t fallbackTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if ctx := Resolve(req.Context()); ctx != req.Context() {
		req = req.WithContext(ctx)
	}
	return t.next.RoundTrip(req)
}
