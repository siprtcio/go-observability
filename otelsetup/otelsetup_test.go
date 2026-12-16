package otelsetup

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func sampled(t *testing.T) trace.SpanContext {
	t.Helper()
	tid, _ := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
	sid, _ := trace.SpanIDFromHex("00f067aa0ba902b7")
	return trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled, Remote: true})
}

func TestSamplerDropsOrphanClientSpans(t *testing.T) {
	s := NewSampler(1)
	orphan := s.ShouldSample(sdktrace.SamplingParameters{ParentContext: context.Background(), Kind: trace.SpanKindClient})
	if orphan.Decision != sdktrace.Drop {
		t.Fatalf("parentless client span: got %v, want Drop", orphan.Decision)
	}
	root := s.ShouldSample(sdktrace.SamplingParameters{ParentContext: context.Background(), Kind: trace.SpanKindServer})
	if root.Decision != sdktrace.RecordAndSample {
		t.Fatalf("root server span at ratio 1: got %v", root.Decision)
	}
	child := s.ShouldSample(sdktrace.SamplingParameters{
		ParentContext: trace.ContextWithSpanContext(context.Background(), sampled(t)), Kind: trace.SpanKindClient})
	if child.Decision != sdktrace.RecordAndSample {
		t.Fatalf("client span with sampled parent: got %v", child.Decision)
	}
}

func TestSamplerRatioZeroFollowsSampledParent(t *testing.T) {
	s := NewSampler(0)
	if d := s.ShouldSample(sdktrace.SamplingParameters{ParentContext: context.Background(), Kind: trace.SpanKindServer}).Decision; d != sdktrace.Drop {
		t.Fatalf("new trace at ratio 0: got %v, want Drop", d)
	}
	ctx := trace.ContextWithSpanContext(context.Background(), sampled(t))
	if d := s.ShouldSample(sdktrace.SamplingParameters{ParentContext: ctx, Kind: trace.SpanKindServer}).Decision; d != sdktrace.RecordAndSample {
		t.Fatalf("sampled remote parent at ratio 0: got %v, want RecordAndSample", d)
	}
}

func TestInitRejectsBadConfig(t *testing.T) {
	for name, cfg := range map[string]Config{
		"no service": {CollectorAddr: "127.0.0.1:4317"},
		"no address": {ServiceName: "svc"},
		"ratio > 1":  {ServiceName: "svc", CollectorAddr: "127.0.0.1:4317", SampleRatio: 1.5},
		"ratio < 0":  {ServiceName: "svc", CollectorAddr: "127.0.0.1:4317", SampleRatio: -0.1},
	} {
		if _, err := Init(context.Background(), cfg); err == nil {
			t.Errorf("%s: Init accepted %+v", name, cfg)
		}
	}
	if Enabled() {
		t.Fatal("a failed Init must leave tracing disabled")
	}
}

func TestResourceAttributes(t *testing.T) {
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "k8s.pod.name=pod-1")
	res, err := NewResource(context.Background(), Config{ServiceName: "svc", ServiceVersion: "1758", Environment: "DEV"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[attribute.Key]string{}
	for _, kv := range res.Attributes() {
		got[kv.Key] = kv.Value.Emit()
	}
	for k, want := range map[attribute.Key]string{
		"service.name": "svc", "service.version": "1758", "deployment.environment": "DEV", "k8s.pod.name": "pod-1",
	} {
		if got[k] != want {
			t.Errorf("%s = %q, want %q", k, got[k], want)
		}
	}
	if got["host.name"] == "" {
		t.Error("host.name missing")
	}
}

// Init is allowed once per process, so this one test covers the whole
// lifecycle: an unreachable collector does not fail Init, a second Init is
// refused, spans export errors are bounded by the shutdown context, and
// shutdown is idempotent and turns Enabled off.
func TestInitLifecycleWithUnreachableCollector(t *testing.T) {
	var handled []error
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) { handled = append(handled, err) }))

	shutdown, err := Init(context.Background(), Config{
		ServiceName: "svc", CollectorAddr: "127.0.0.1:1", SampleRatio: 1,
		Metrics: true, ExportTimeout: 200 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Init with an unreachable collector must not fail: %v", err)
	}
	if !Enabled() {
		t.Fatal("Enabled after Init")
	}
	if _, err := Init(context.Background(), Config{ServiceName: "svc", CollectorAddr: "127.0.0.1:1"}); !errors.Is(err, ErrAlreadyInitialized) {
		t.Fatalf("second Init: got %v, want ErrAlreadyInitialized", err)
	}

	_, span := otel.Tracer("test").Start(context.Background(), "work")
	if !span.SpanContext().IsSampled() {
		t.Fatal("span from the installed provider should be sampled at ratio 1")
	}
	span.End()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	err1 := shutdown(ctx)
	if time.Since(start) > 2500*time.Millisecond {
		t.Fatalf("shutdown took %v, not bounded by its context", time.Since(start))
	}
	if err1 == nil && len(handled) == 0 {
		t.Error("export to an unreachable collector reported no error at all")
	}
	if err2 := shutdown(ctx); !errors.Is(err2, err1) && (err1 != nil || err2 != nil) {
		t.Errorf("second shutdown: got %v, want %v", err2, err1)
	}
	if Enabled() {
		t.Error("Enabled after shutdown")
	}
}

func TestFailSpanAndMarkError(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	ctx, span := tp.Tracer("t").Start(context.Background(), "op")
	MarkError(ctx, nil) // no-op
	MarkError(ctx, errors.New("backend down"))
	span.End()
	got := sr.Ended()[0]
	if got.Status().Code != codes.Error || got.Status().Description != "backend down" {
		t.Fatalf("status = %+v", got.Status())
	}
	if len(got.Events()) != 1 || got.Events()[0].Name != "exception" {
		t.Fatalf("error event missing: %+v", got.Events())
	}
	FailSpan(nil, errors.New("x"), "x") // nil span must not panic
}
