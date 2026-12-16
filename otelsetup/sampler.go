package otelsetup

import (
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// NewSampler keeps ratio of new traces and follows the parent's decision for
// the rest, like ParentBased(TraceIDRatioBased(ratio)). On top of that it
// drops client spans that have no parent: a database, Redis or HTTP call made
// with context.Background() (schedulers, timers, code that does not pass ctx
// yet) would otherwise become a one-span trace of its own and flood the
// backend.
func NewSampler(ratio float64) sdktrace.Sampler {
	return orphanClientSampler{next: sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio))}
}

type orphanClientSampler struct{ next sdktrace.Sampler }

func (s orphanClientSampler) ShouldSample(p sdktrace.SamplingParameters) sdktrace.SamplingResult {
	parent := trace.SpanContextFromContext(p.ParentContext)
	if !parent.IsValid() && p.Kind == trace.SpanKindClient {
		return sdktrace.SamplingResult{Decision: sdktrace.Drop, Tracestate: parent.TraceState()}
	}
	return s.next.ShouldSample(p)
}

func (s orphanClientSampler) Description() string {
	return "DropOrphanClientSpans{" + s.next.Description() + "}"
}
