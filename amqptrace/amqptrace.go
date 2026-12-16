// Package amqptrace carries trace context across RabbitMQ and gives each
// published and processed message a span and metrics.
//
// It works on plain header maps, so it fits any client library that can put
// string headers on a message. With paota (siprtcio fork, Signature.Headers):
//
//	// publish
//	sig := &schema.Signature{Name: task, Args: args}
//	ctx, end := amqptrace.StartPublish(ctx, queue, task, &sig.Headers)
//	_, err := pool.SendTaskWithContext(ctx, sig)
//	end(err)
//
//	// consume
//	tasks[name] = amqptrace.Wrap(amqptrace.ConsumerConfig{Queue: queue}, name,
//		func(s *schema.Signature) map[string]string { return s.Headers },
//		func(ctx context.Context, s *schema.Signature) error { return handle(ctx, s) })
//
// The consumer span is a child of the producer span, so one trace runs from
// the HTTP request that published the message through its processing.
package amqptrace

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/siprtcio/go-observability/gobind"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

const scope = "github.com/siprtcio/go-observability/amqptrace"

func baseAttrs(queue, task string) []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.String("messaging.system", "rabbitmq"),
		attribute.String("messaging.destination.name", queue),
		attribute.String("messaging.task_name", task),
	}
}

// Inject writes the trace context of ctx (or of gobind's bound span when ctx
// has none) into headers, which is allocated when nil. Keys already present
// are kept: an application header is never overwritten.
func Inject(ctx context.Context, headers *map[string]string) {
	ctx = gobind.Resolve(ctx)
	if !trace.SpanContextFromContext(ctx).IsValid() {
		return
	}
	carrier := propagation.MapCarrier{}
	otel.GetTextMapPropagator().Inject(ctx, carrier)
	if len(carrier) == 0 {
		return
	}
	if *headers == nil {
		*headers = make(map[string]string, len(carrier))
	}
	for k, v := range carrier {
		if _, taken := (*headers)[k]; !taken {
			(*headers)[k] = v
		}
	}
}

// Extract returns ctx with the remote span context found in headers (if any).
func Extract(ctx context.Context, headers map[string]string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(headers) == 0 {
		return ctx
	}
	return otel.GetTextMapPropagator().Extract(ctx, propagation.MapCarrier(headers))
}

// StartPublish starts a producer span for one message and injects its trace
// context into headers. Call the returned end with the publish error.
//
// A message published outside any trace (no span in ctx and none bound)
// gets no span and no headers, so background publishes do not create
// one-span traces; it is still counted in messaging.client.sent.messages.
func StartPublish(ctx context.Context, queue, task string, headers *map[string]string) (context.Context, func(error)) {
	ctx = gobind.Resolve(ctx)
	attrs := baseAttrs(queue, task)
	counter := sentCounter()
	count := func(err error) {
		if counter == nil {
			return
		}
		counter.Add(context.Background(), 1, metric.WithAttributes(append(attrs, outcome(err))...))
	}
	if !trace.SpanContextFromContext(ctx).IsValid() {
		return ctx, count
	}
	ctx, span := otel.Tracer(scope).Start(ctx, task+" publish",
		trace.WithSpanKind(trace.SpanKindProducer),
		trace.WithAttributes(append(attrs, attribute.String("messaging.operation.type", "publish"))...))
	Inject(ctx, headers)
	return ctx, func(err error) {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		count(err)
		span.End()
	}
}

// ConsumerConfig configures Wrap.
type ConsumerConfig struct {
	Queue string
	// BindGoroutine binds the consumer span to the handler goroutine with
	// gobind, so plain log lines and HTTP calls made by a handler that does not
	// pass ctx still join the message's trace.
	BindGoroutine bool
}

// Wrap gives each message handled by fn a consumer span, continuing the trace
// found in its headers (or starting one), and records
// messaging.process.messages and messaging.process.duration by queue, task
// and outcome. A panic in fn is recorded and re-raised.
func Wrap[T any](cfg ConsumerConfig, task string, headersOf func(T) map[string]string, fn func(context.Context, T) error) func(T) error {
	tracer := otel.Tracer(scope)
	m := newProcessMetrics()
	attrs := baseAttrs(cfg.Queue, task)
	spanAttrs := append(attrs[:len(attrs):len(attrs)], attribute.String("messaging.operation.type", "process"))
	return func(msg T) (err error) {
		var headers map[string]string
		if headersOf != nil {
			headers = headersOf(msg)
		}
		ctx, span := tracer.Start(Extract(context.Background(), headers), task+" process",
			trace.WithSpanKind(trace.SpanKindConsumer), trace.WithAttributes(spanAttrs...))
		if cfg.BindGoroutine {
			defer gobind.Bind(ctx)()
		}
		start := time.Now()
		defer func() {
			if r := recover(); r != nil {
				span.RecordError(fmt.Errorf("panic: %v", r))
				span.SetStatus(codes.Error, "panic")
				m.record(ctx, attrs, attribute.String("outcome", "panic"), start)
				span.End()
				panic(r)
			}
			if err != nil {
				span.RecordError(err)
				span.SetStatus(codes.Error, err.Error())
			}
			m.record(ctx, attrs, outcome(err), start)
			span.End()
		}()
		return fn(ctx, msg)
	}
}

func outcome(err error) attribute.KeyValue {
	if err != nil {
		return attribute.String("outcome", "error")
	}
	return attribute.String("outcome", "success")
}

var (
	sentOnce sync.Once
	sent     metric.Int64Counter
)

// sentCounter is created on first use, after main has installed the meter
// provider, and reused for every publish.
func sentCounter() metric.Int64Counter {
	sentOnce.Do(func() {
		c, err := otel.Meter(scope).Int64Counter("messaging.client.sent.messages",
			metric.WithDescription("RabbitMQ messages published, by queue, task and outcome."),
			metric.WithUnit("{message}"))
		if err != nil {
			otel.Handle(err)
			return
		}
		sent = c
	})
	return sent
}

type processMetrics struct {
	processed metric.Int64Counter
	duration  metric.Float64Histogram
}

func newProcessMetrics() processMetrics {
	meter := otel.Meter(scope)
	var m processMetrics
	var err error
	if m.processed, err = meter.Int64Counter("messaging.process.messages",
		metric.WithDescription("RabbitMQ messages processed, by queue, task and outcome."),
		metric.WithUnit("{message}")); err != nil {
		otel.Handle(err)
	}
	if m.duration, err = meter.Float64Histogram("messaging.process.duration",
		metric.WithDescription("Time spent processing one RabbitMQ message."),
		metric.WithUnit("s")); err != nil {
		otel.Handle(err)
	}
	return m
}

func (m processMetrics) record(ctx context.Context, attrs []attribute.KeyValue, outcome attribute.KeyValue, start time.Time) {
	opt := metric.WithAttributes(append(attrs[:len(attrs):len(attrs)], outcome)...)
	if m.processed != nil {
		m.processed.Add(ctx, 1, opt)
	}
	if m.duration != nil {
		m.duration.Record(ctx, time.Since(start).Seconds(), opt)
	}
}
