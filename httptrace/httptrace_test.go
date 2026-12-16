package httptrace

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/siprtcio/go-observability/gobind"
	"github.com/siprtcio/go-observability/otelsetup"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

var (
	recOnce sync.Once
	rec     *tracetest.SpanRecorder
	tracer  trace.Tracer
)

// setup installs one recording provider for the test binary (a provider set
// twice would leave tracers bound to the first one) and the W3C propagator.
func setup(t *testing.T) {
	t.Helper()
	recOnce.Do(func() {
		rec = tracetest.NewSpanRecorder()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(otelsetup.NewSampler(1)), sdktrace.WithSpanProcessor(rec))
		otel.SetTracerProvider(tp)
		otelsetup.InstallPropagator()
		tracer = tp.Tracer("test")
	})
	otelsetup.SetEnabled(true)
	t.Cleanup(func() { otelsetup.SetEnabled(false) })
}

func spansOf(id trace.TraceID) []sdktrace.ReadOnlySpan {
	var out []sdktrace.ReadOnlySpan
	for _, s := range rec.Ended() {
		if s.SpanContext().TraceID() == id {
			out = append(out, s)
		}
	}
	return out
}

// server echoes the traceparent it received.
func server(t *testing.T, status int) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Got-Traceparent", r.Header.Get("traceparent"))
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestPlainWhenTracingDisabled(t *testing.T) {
	otelsetup.SetEnabled(false)
	c := NewRestyClient()
	if _, traced := c.GetClient().Transport.(parentOnlyTransport); traced {
		t.Fatal("resty transport instrumented while tracing is off")
	}
	hc := &http.Client{}
	if WrapHTTPClient(hc).Transport != nil {
		t.Fatal("http client instrumented while tracing is off")
	}
	if WrapHTTPClient(nil) == nil {
		t.Fatal("nil client must become a new client")
	}
}

func TestNoParentNoTraceparent(t *testing.T) {
	setup(t)
	srv := server(t, 200)
	resp, err := NewRestyClient().R().Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if got := resp.Header().Get("X-Got-Traceparent"); got != "" {
		t.Fatalf("call outside any span sent traceparent %q", got)
	}
}

// The called service sees the client span as its parent, and the client span
// is a child of the caller's span: one trace, linked hop by hop.
func TestPropagationIsChildOfCaller(t *testing.T) {
	setup(t)
	srv := server(t, 200)
	ctx, parent := tracer.Start(context.Background(), "handler")
	resp, err := NewRestyClient().R().SetContext(ctx).Get(srv.URL)
	parent.End()
	if err != nil {
		t.Fatal(err)
	}
	remote := otel.GetTextMapPropagator().Extract(context.Background(),
		propagation.HeaderCarrier{"Traceparent": {resp.Header().Get("X-Got-Traceparent")}})
	rsc := trace.SpanContextFromContext(remote)
	if rsc.TraceID() != parent.SpanContext().TraceID() {
		t.Fatalf("server got trace %s, want %s", rsc.TraceID(), parent.SpanContext().TraceID())
	}
	spans := spansOf(parent.SpanContext().TraceID())
	var client sdktrace.ReadOnlySpan
	for _, s := range spans {
		if s.SpanKind() == trace.SpanKindClient {
			client = s
		}
	}
	if client == nil {
		t.Fatalf("no client span among %d spans", len(spans))
	}
	if client.Parent().SpanID() != parent.SpanContext().SpanID() {
		t.Error("client span is not a child of the caller's span")
	}
	if rsc.SpanID() != client.SpanContext().SpanID() {
		t.Error("server's parent is not the client span")
	}
}

// http.DefaultTransport instrumented and a resty client on top: still one
// client span per call.
func TestOneClientSpanPerCall(t *testing.T) {
	setup(t)
	orig := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = orig })
	InstrumentDefaultTransport()
	InstrumentDefaultTransport() // idempotent
	srv := server(t, 200)

	ctx, parent := tracer.Start(context.Background(), "handler")
	if _, err := NewRestyClient().R().SetContext(ctx).Get(srv.URL); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	resp, err := WrapHTTPClient(nil).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	parent.End()

	var clients int
	for _, s := range spansOf(parent.SpanContext().TraceID()) {
		if s.SpanKind() == trace.SpanKindClient {
			clients++
		}
	}
	if clients != 2 {
		t.Fatalf("2 calls made %d client spans", clients)
	}
}

func TestErrorStatusRecorded(t *testing.T) {
	setup(t)
	srv := server(t, http.StatusInternalServerError)
	ctx, parent := tracer.Start(context.Background(), "handler")
	_, _ = NewRestyClient().R().SetContext(ctx).Get(srv.URL)
	parent.End()
	for _, s := range spansOf(parent.SpanContext().TraceID()) {
		if s.SpanKind() == trace.SpanKindClient {
			if s.Status().Code != codes.Error {
				t.Fatalf("500 answer: client span status %v, want Error", s.Status().Code)
			}
			return
		}
	}
	t.Fatal("no client span")
}

// Concurrent requests, each bound to its own goroutine, never send another
// request's trace.
func TestConcurrentBoundRequestsDoNotCrossLink(t *testing.T) {
	setup(t)
	srv := server(t, 200)
	client := NewRestyClient()
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx, span := tracer.Start(context.Background(), fmt.Sprintf("req-%d", i))
			defer span.End()
			defer gobind.Bind(ctx)()
			resp, err := client.R().Get(srv.URL) // no ctx: uses the binding
			if err != nil {
				errs <- err
				return
			}
			remote := otel.GetTextMapPropagator().Extract(context.Background(),
				propagation.HeaderCarrier{"Traceparent": {resp.Header().Get("X-Got-Traceparent")}})
			if got := trace.SpanContextFromContext(remote).TraceID(); got != span.SpanContext().TraceID() {
				errs <- fmt.Errorf("request %d sent trace %s, want %s", i, got, span.SpanContext().TraceID())
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}
