package gobind

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/labstack/echo/v4"
	"go.opentelemetry.io/otel/trace"
)

func spanCtx(traceHex, spanHex string) context.Context {
	tid, _ := trace.TraceIDFromHex(traceHex)
	sid, _ := trace.SpanIDFromHex(spanHex)
	sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled})
	return trace.ContextWithSpanContext(context.Background(), sc)
}

func TestBindVisibleOnSameGoroutineOnly(t *testing.T) {
	ctx := spanCtx("4bf92f3577b34da6a3ce929d0e0e4736", "00f067aa0ba902b7")
	unbind := Bind(ctx)
	if sc, ok := SpanContext(); !ok || sc.TraceID().String() != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("bound span not visible on its goroutine: %v %v", sc, ok)
	}
	var other bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); _, other = SpanContext() }()
	wg.Wait()
	if other {
		t.Fatal("binding leaked to another goroutine")
	}
	unbind()
	if _, ok := SpanContext(); ok {
		t.Fatal("binding survived unbind")
	}
}

func TestBindWithoutSpanIsNoop(t *testing.T) {
	defer Bind(context.Background())()
	defer Bind(nil)() //nolint:staticcheck // nil must be tolerated
	if _, ok := Context(); ok {
		t.Fatal("bound a context that has no span")
	}
}

func TestResolve(t *testing.T) {
	explicit := spanCtx("11111111111111111111111111111111", "1111111111111111")
	bound := spanCtx("22222222222222222222222222222222", "2222222222222222")
	defer Bind(bound)()

	if got := Resolve(explicit); got != explicit {
		t.Error("an explicit span must win over the binding")
	}
	type key struct{}
	plain := context.WithValue(context.Background(), key{}, "v")
	got := Resolve(plain)
	if trace.SpanContextFromContext(got).TraceID().String() != "22222222222222222222222222222222" {
		t.Error("ctx without a span did not get the bound span")
	}
	if got.Value(key{}) != "v" {
		t.Error("Resolve dropped ctx's values")
	}
	if trace.SpanContextFromContext(Resolve(nil)).TraceID().String() != "22222222222222222222222222222222" {
		t.Error("nil ctx did not get the bound span")
	}
}

type captureRT struct{ got *http.Request }

func (c *captureRT) RoundTrip(r *http.Request) (*http.Response, error) {
	c.got = r
	return &http.Response{StatusCode: 200, Body: http.NoBody, Request: r}, nil
}

func TestTransportFallback(t *testing.T) {
	rt := &captureRT{}
	tr := Transport(rt)
	if Transport(tr) != tr {
		t.Error("Transport wrapped itself twice")
	}

	req, _ := http.NewRequest(http.MethodGet, "http://svc/x", nil)
	_, _ = tr.RoundTrip(req)
	if trace.SpanContextFromContext(rt.got.Context()).IsValid() {
		t.Fatal("no binding: request must be left alone")
	}

	defer Bind(spanCtx("33333333333333333333333333333333", "3333333333333333"))()
	_, _ = tr.RoundTrip(req)
	if trace.SpanContextFromContext(rt.got.Context()).TraceID().String() != "33333333333333333333333333333333" {
		t.Fatal("request did not pick up the bound span")
	}

	explicit, _ := http.NewRequestWithContext(spanCtx("44444444444444444444444444444444", "4444444444444444"), http.MethodGet, "http://svc/x", nil)
	_, _ = tr.RoundTrip(explicit)
	if trace.SpanContextFromContext(rt.got.Context()).TraceID().String() != "44444444444444444444444444444444" {
		t.Fatal("explicit span was replaced")
	}
}

func TestBindRequestMiddleware(t *testing.T) {
	e := echo.New()
	var inside bool
	e.Use(BindRequest())
	e.GET("/", func(c echo.Context) error {
		_, inside = SpanContext()
		return c.NoContent(http.StatusOK)
	})
	req := httptest.NewRequest(http.MethodGet, "/", nil).
		WithContext(spanCtx("55555555555555555555555555555555", "5555555555555555"))
	e.ServeHTTP(httptest.NewRecorder(), req)
	if !inside {
		t.Fatal("handler did not see the request span")
	}
	if _, ok := SpanContext(); ok {
		t.Fatal("binding outlived the request")
	}
}
