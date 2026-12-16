package amqptrace

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/siprtcio/go-observability/gobind"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

var (
	once    sync.Once
	rec     *tracetest.SpanRecorder
	tracer  trace.Tracer
	mreader *sdkmetric.ManualReader
)

func setup(t *testing.T) {
	t.Helper()
	once.Do(func() {
		rec = tracetest.NewSpanRecorder()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
		otel.SetTracerProvider(tp)
		mreader = sdkmetric.NewManualReader()
		otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(mreader)))
		otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))
		tracer = tp.Tracer("test")
	})
}

func byName(id trace.TraceID, name string) sdktrace.ReadOnlySpan {
	for _, s := range rec.Ended() {
		if s.SpanContext().TraceID() == id && s.Name() == name {
			return s
		}
	}
	return nil
}

type message struct {
	Headers map[string]string
}

func TestInjectExtractRoundTrip(t *testing.T) {
	setup(t)
	ctx, span := tracer.Start(context.Background(), "request")
	defer span.End()
	var h map[string]string
	Inject(ctx, &h)
	if h["traceparent"] == "" {
		t.Fatalf("no traceparent injected: %v", h)
	}
	got := trace.SpanContextFromContext(Extract(context.Background(), h))
	if got.TraceID() != span.SpanContext().TraceID() || got.SpanID() != span.SpanContext().SpanID() || !got.IsRemote() {
		t.Fatalf("extracted %v, want remote %v", got, span.SpanContext())
	}
}

func TestInjectKeepsExistingHeadersAndSkipsWithoutSpan(t *testing.T) {
	setup(t)
	h := map[string]string{"traceparent": "app-owned", "task_name": "x"}
	ctx, span := tracer.Start(context.Background(), "request")
	Inject(ctx, &h)
	span.End()
	if h["traceparent"] != "app-owned" || h["task_name"] != "x" {
		t.Fatalf("existing header overwritten: %v", h)
	}
	var none map[string]string
	Inject(context.Background(), &none)
	if none != nil {
		t.Fatalf("headers written without a span: %v", none)
	}
	if !trace.SpanContextFromContext(Extract(nil, nil)).Equal(trace.SpanContext{}) { //nolint:staticcheck
		t.Fatal("empty headers produced a span context")
	}
}

// One trace from the request through publish to processing: request →
// "<task> publish" (producer) → "<task> process" (consumer).
func TestPublishConsumeContinuity(t *testing.T) {
	setup(t)
	ctx, request := tracer.Start(context.Background(), "POST /Tasks")
	msg := message{}
	_, end := StartPublish(ctx, "tasks_queue", "CreateTask", &msg.Headers)
	end(nil)
	request.End()

	var sawSpan bool
	handler := Wrap(ConsumerConfig{Queue: "tasks_queue", BindGoroutine: true}, "CreateTask",
		func(m message) map[string]string { return m.Headers },
		func(ctx context.Context, m message) error {
			sawSpan = trace.SpanContextFromContext(ctx).IsValid()
			if sc, ok := gobind.SpanContext(); !ok || !sc.Equal(trace.SpanContextFromContext(ctx)) {
				t.Error("consumer span not bound to the handler goroutine")
			}
			return nil
		})
	if err := handler(msg); err != nil {
		t.Fatal(err)
	}
	if !sawSpan {
		t.Fatal("handler ctx had no span")
	}
	id := request.SpanContext().TraceID()
	pub, proc := byName(id, "CreateTask publish"), byName(id, "CreateTask process")
	if pub == nil || proc == nil {
		t.Fatalf("publish %v / process %v span missing from the request's trace", pub, proc)
	}
	if pub.SpanKind() != trace.SpanKindProducer || pub.Parent().SpanID() != request.SpanContext().SpanID() {
		t.Error("publish span is not a producer child of the request")
	}
	if proc.SpanKind() != trace.SpanKindConsumer || proc.Parent().SpanID() != pub.SpanContext().SpanID() {
		t.Error("process span is not a consumer child of the publish span")
	}
	if _, ok := gobind.SpanContext(); ok {
		t.Error("binding outlived the handler")
	}
}

func TestPublishOutsideTraceHasNoSpan(t *testing.T) {
	setup(t)
	before := len(rec.Ended())
	var h map[string]string
	_, end := StartPublish(context.Background(), "q", "Background", &h)
	end(errors.New("broker down"))
	if len(rec.Ended()) != before || h != nil {
		t.Fatalf("background publish made a span (%d) or headers (%v)", len(rec.Ended())-before, h)
	}
}

func TestPublishUsesBoundSpan(t *testing.T) {
	setup(t)
	ctx, request := tracer.Start(context.Background(), "handler")
	unbind := gobind.Bind(ctx)
	var h map[string]string
	_, end := StartPublish(context.Background(), "q", "Notify", &h)
	end(nil)
	unbind()
	request.End()
	if byName(request.SpanContext().TraceID(), "Notify publish") == nil || h["traceparent"] == "" {
		t.Fatal("publish without ctx did not join the bound request's trace")
	}
}

func TestConsumerErrorsAndPanicsAreRecorded(t *testing.T) {
	setup(t)
	fail := Wrap(ConsumerConfig{Queue: "q"}, "Fail", nil, func(context.Context, message) error { return errors.New("bad payload") })
	if err := fail(message{}); err == nil {
		t.Fatal("error swallowed")
	}
	boom := Wrap(ConsumerConfig{Queue: "q"}, "Boom", nil, func(context.Context, message) error { panic("kaboom") })
	func() {
		defer func() {
			if recover() == nil {
				t.Error("panic was swallowed")
			}
		}()
		_ = boom(message{})
	}()
	var failSpan, boomSpan sdktrace.ReadOnlySpan
	for _, s := range rec.Ended() {
		switch s.Name() {
		case "Fail process":
			failSpan = s
		case "Boom process":
			boomSpan = s
		}
	}
	if failSpan == nil || failSpan.Status().Code != codes.Error || failSpan.Status().Description != "bad payload" {
		t.Errorf("error span = %v", failSpan)
	}
	if boomSpan == nil || boomSpan.Status().Code != codes.Error || boomSpan.Status().Description != "panic" {
		t.Errorf("panic span = %v", boomSpan)
	}
	if failSpan != nil && failSpan.Parent().IsValid() {
		t.Error("message without headers should start a new trace")
	}
}

// counts sums the int64 counter name by "queue/outcome" for queue.
func counts(t *testing.T, name, queue string) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := mreader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				t.Fatalf("%s is %T, want an int64 sum", name, m.Data)
			}
			for _, dp := range sum.DataPoints {
				q, _ := dp.Attributes.Value("messaging.destination.name")
				o, _ := dp.Attributes.Value("outcome")
				if q.AsString() == queue {
					got[o.AsString()] += dp.Value
				}
			}
		}
	}
	return got
}

func TestMetricsByOutcome(t *testing.T) {
	setup(t)
	const queue = "q-metrics"

	// Published: one inside a trace, one outside (no span, still counted), one failed.
	ctx, span := tracer.Start(context.Background(), "request")
	var h1, h2, h3 map[string]string
	_, end := StartPublish(ctx, queue, "T", &h1)
	end(nil)
	_, end = StartPublish(context.Background(), queue, "T", &h2)
	end(nil)
	_, end = StartPublish(ctx, queue, "T", &h3)
	end(errors.New("nack"))
	span.End()
	if got := counts(t, "messaging.client.sent.messages", queue); got["success"] != 2 || got["error"] != 1 {
		t.Fatalf("sent = %v, want success 2, error 1", got)
	}

	// Processed: success, error, panic.
	results := []error{nil, errors.New("boom")}
	handle := Wrap(ConsumerConfig{Queue: queue}, "T",
		func(m message) map[string]string { return m.Headers },
		func(_ context.Context, m message) error {
			if m.Headers["panic"] == "1" {
				panic("bad message")
			}
			err := results[0]
			results = results[1:]
			return err
		})
	_ = handle(message{Headers: h1})
	_ = handle(message{Headers: h2})
	func() {
		defer func() { _ = recover() }()
		_ = handle(message{Headers: map[string]string{"panic": "1"}})
	}()
	if got := counts(t, "messaging.process.messages", queue); got["success"] != 1 || got["error"] != 1 || got["panic"] != 1 {
		t.Fatalf("processed = %v, want success, error and panic 1 each", got)
	}
}
