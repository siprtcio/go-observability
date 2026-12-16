// Package otelsetup installs the process-wide OpenTelemetry providers: traces
// and, optionally, metrics, exported over OTLP/gRPC to a collector.
//
// Call Init once from main and defer the returned Shutdown so buffered spans
// and metrics are flushed on exit. The W3C propagator (traceparent, tracestate
// and baggage) is installed even when Init is not called or fails, so an
// incoming trace context is still passed on to downstream services.
package otelsetup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.24.0"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// Config configures Init. ServiceName and CollectorAddr are required.
type Config struct {
	ServiceName    string
	ServiceVersion string
	Environment    string // deployment.environment, such as DEV, QA, PROD

	// CollectorAddr is host:port of the collector's OTLP gRPC receiver.
	CollectorAddr string

	// SampleRatio is the fraction of new (root) traces kept, 0..1. Spans that
	// have a parent follow the parent's decision. Zero keeps no new traces.
	SampleRatio float64

	// Metrics also installs a MeterProvider exporting every MetricInterval
	// (default 30s).
	Metrics        bool
	MetricInterval time.Duration

	// ExportTimeout bounds one export call (default 10s).
	ExportTimeout time.Duration
}

// Shutdown flushes and stops the providers Init created. It is safe to call
// more than once.
type Shutdown func(context.Context) error

var (
	initMu  sync.Mutex
	started bool
	enabled atomic.Bool
)

// ErrAlreadyInitialized is returned by a second call to Init in one process.
var ErrAlreadyInitialized = errors.New("otelsetup: already initialized")

// Enabled reports whether Init succeeded, so tracing is live. Client
// instrumentation (httptrace) uses it to stay out of the way otherwise.
func Enabled() bool { return enabled.Load() }

// SetEnabled overrides Enabled, for a service that installs its own provider
// instead of calling Init, and for tests.
func SetEnabled(v bool) { enabled.Store(v) }

// InstallPropagator makes otel read and write W3C traceparent/tracestate and
// baggage. Init calls it; call it directly when tracing is disabled.
func InstallPropagator() {
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))
}

// Init installs the global TracerProvider (and MeterProvider when
// cfg.Metrics). It may be called once per process; later calls return
// ErrAlreadyInitialized, so there is never more than one provider.
//
// The collector connection is made lazily: a collector that is down at
// startup neither blocks nor fails Init, and export errors later are reported
// through otel's error handler rather than to the caller's requests.
func Init(ctx context.Context, cfg Config) (Shutdown, error) {
	if cfg.ServiceName == "" {
		return nil, errors.New("otelsetup: service name is empty")
	}
	if cfg.CollectorAddr == "" {
		return nil, errors.New("otelsetup: collector address is empty")
	}
	if cfg.SampleRatio < 0 || cfg.SampleRatio > 1 {
		return nil, fmt.Errorf("otelsetup: sample ratio %v is outside 0..1", cfg.SampleRatio)
	}
	if cfg.MetricInterval <= 0 {
		cfg.MetricInterval = 30 * time.Second
	}
	if cfg.ExportTimeout <= 0 {
		cfg.ExportTimeout = 10 * time.Second
	}

	initMu.Lock()
	defer initMu.Unlock()
	if started {
		return nil, ErrAlreadyInitialized
	}

	InstallPropagator()

	// One connection for traces and metrics.
	conn, err := grpc.NewClient(cfg.CollectorAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("otelsetup: grpc client: %w", err)
	}

	res, err := NewResource(ctx, cfg)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}

	traceExp, err := otlptracegrpc.New(ctx, otlptracegrpc.WithGRPCConn(conn), otlptracegrpc.WithTimeout(cfg.ExportTimeout))
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("otelsetup: trace exporter: %w", err)
	}
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(traceExp, sdktrace.WithBatchTimeout(2*time.Second), sdktrace.WithExportTimeout(cfg.ExportTimeout)),
		sdktrace.WithSampler(NewSampler(cfg.SampleRatio)),
		sdktrace.WithResource(res),
	)
	shutdowns := []Shutdown{tp.Shutdown}

	var mp *sdkmetric.MeterProvider
	if cfg.Metrics {
		metricExp, err := otlpmetricgrpc.New(ctx, otlpmetricgrpc.WithGRPCConn(conn), otlpmetricgrpc.WithTimeout(cfg.ExportTimeout))
		if err != nil {
			_ = tp.Shutdown(ctx)
			_ = conn.Close()
			return nil, fmt.Errorf("otelsetup: metric exporter: %w", err)
		}
		mp = sdkmetric.NewMeterProvider(
			sdkmetric.WithReader(sdkmetric.NewPeriodicReader(metricExp,
				sdkmetric.WithInterval(cfg.MetricInterval), sdkmetric.WithTimeout(cfg.ExportTimeout))),
			sdkmetric.WithResource(res),
		)
		shutdowns = append(shutdowns, mp.Shutdown)
	}

	// Only now, with nothing left to fail, make the providers global.
	otel.SetTracerProvider(tp)
	if mp != nil {
		otel.SetMeterProvider(mp)
	}
	started = true
	enabled.Store(true)

	var once sync.Once
	var shutdownErr error
	return func(ctx context.Context) error {
		once.Do(func() {
			enabled.Store(false)
			var errs []error
			// Providers first, so they flush through the still-open connection.
			for i := len(shutdowns) - 1; i >= 0; i-- {
				errs = append(errs, shutdowns[i](ctx))
			}
			errs = append(errs, conn.Close())
			shutdownErr = errors.Join(errs...)
		})
		return shutdownErr
	}, nil
}

// NewResource describes the process: service.name, service.version,
// deployment.environment and host.name, plus OTEL_RESOURCE_ATTRIBUTES (for
// example k8s.pod.name set from the downward API).
func NewResource(ctx context.Context, cfg Config) (*resource.Resource, error) {
	host, _ := os.Hostname()
	res, err := resource.New(ctx,
		resource.WithAttributes(
			semconv.ServiceName(cfg.ServiceName),
			semconv.ServiceVersion(cfg.ServiceVersion),
			semconv.DeploymentEnvironment(cfg.Environment),
			semconv.HostName(host),
		),
		resource.WithFromEnv(),
	)
	if err != nil {
		return nil, fmt.Errorf("otelsetup: resource: %w", err)
	}
	return res, nil
}
