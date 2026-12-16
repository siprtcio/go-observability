//go:build integration

// Package integration checks the module against real dependencies. It is a
// separate Go module so the main module never depends on paota.
//
//	docker run -d --name paota-rmq -p 127.0.0.1:5672:5672 rabbitmq:3.13-management
//	go test -tags=integration ./...
package integration

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/siprtcio/go-observability/amqptrace"
	"github.com/siprtcio/go-observability/otelsetup"
	"github.com/surendratiwari3/paota/config"
	"github.com/surendratiwari3/paota/schema"
	"github.com/surendratiwari3/paota/workerpool"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func amqpURL() string {
	if u := os.Getenv("OBS_TEST_AMQP_URL"); u != "" {
		return u
	}
	return "amqp://guest:guest@localhost:5672/"
}

// A request publishes a message through paota; the consumer's span must be
// in the request's trace, a child of the publish span, and the handler's ctx
// must carry it.
func TestTraceCrossesRabbitMQ(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(otelsetup.NewSampler(1)), sdktrace.WithSpanProcessor(rec))
	otel.SetTracerProvider(tp)
	otelsetup.InstallPropagator()

	id := fmt.Sprintf("%d", time.Now().UnixNano())
	cfg := config.Config{
		Broker: "amqp", TaskQueueName: "obs_it_tasks_" + id, MaxTaskExecutionDuration: 30,
		AMQP: &config.AMQPConfig{
			Url: amqpURL(), Exchange: "obs_it_exchange_" + id, ExchangeType: "direct",
			BindingKey: "obs_it_tasks_" + id, DelayedQueue: "obs_it_delayed_" + id,
			FailedQueue: "obs_it_failed_" + id, TimeoutQueue: "obs_it_timeout_" + id,
			PrefetchCount: 2, ConnectionPoolSize: 2, HeartBeatInterval: 5,
			ConnectionTimeout: 5, PublishConfirmTimeout: 10,
		},
	}
	pool, err := workerpool.NewWorkerPoolWithConfig(struct{}{}, 2, "obs-it", cfg)
	if err != nil {
		t.Skipf("no RabbitMQ at %s: %v", amqpURL(), err)
	}

	const task = "CreateTimeline"
	handled := make(chan trace.SpanContext, 1)
	if err := pool.RegisterTasks(map[string]interface{}{
		task: amqptrace.Wrap(amqptrace.ConsumerConfig{Queue: cfg.TaskQueueName}, task,
			func(s *schema.Signature) map[string]string { return s.Headers },
			func(ctx context.Context, s *schema.Signature) error {
				handled <- trace.SpanContextFromContext(ctx)
				return nil
			}),
	}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- pool.Start() }()
	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			pool.Stop()
			select {
			case <-done:
			case <-time.After(60 * time.Second):
				t.Error("worker pool did not shut down")
			}
		})
	}
	defer stop()

	// The HTTP request that publishes.
	ctx, request := tp.Tracer("test").Start(context.Background(), "POST /Tasks", trace.WithSpanKind(trace.SpanKindServer))
	sig := &schema.Signature{Name: task, RetryCount: 1, RawArgs: []byte(`{"task":"WT1"}`)}
	pubCtx, end := amqptrace.StartPublish(ctx, cfg.TaskQueueName, task, &sig.Headers)
	_, err = pool.SendTaskWithContext(pubCtx, sig)
	end(err)
	request.End()
	if err != nil {
		t.Fatalf("publish: %v", err)
	}

	var consumerCtx trace.SpanContext
	select {
	case consumerCtx = <-handled:
	case <-time.After(30 * time.Second):
		t.Fatal("message not consumed")
	}
	stop()

	traceID := request.SpanContext().TraceID()
	if consumerCtx.TraceID() != traceID {
		t.Fatalf("consumer ran in trace %s, want the request's %s", consumerCtx.TraceID(), traceID)
	}
	var publish, process sdktrace.ReadOnlySpan
	for _, s := range rec.Ended() {
		if s.SpanContext().TraceID() != traceID {
			continue
		}
		switch s.Name() {
		case task + " publish":
			publish = s
		case task + " process":
			process = s
		}
	}
	if publish == nil || process == nil {
		t.Fatalf("publish %v / process %v span missing", publish != nil, process != nil)
	}
	if publish.Parent().SpanID() != request.SpanContext().SpanID() {
		t.Error("publish span is not a child of the request")
	}
	if process.Parent().SpanID() != publish.SpanContext().SpanID() || !process.Parent().IsRemote() {
		t.Error("process span is not a remote child of the publish span")
	}
	if process.SpanContext().SpanID() != consumerCtx.SpanID() {
		t.Error("handler ctx does not carry the process span")
	}
	t.Logf("trace %s: request %s -> publish %s -> process %s", traceID,
		request.SpanContext().SpanID(), publish.SpanContext().SpanID(), process.SpanContext().SpanID())
}
