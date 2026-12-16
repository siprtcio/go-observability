package otelsetup

import (
	"context"

	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// FailSpan records err on span and marks it failed with msg. A nil err does
// nothing, so it can be called unconditionally before returning.
func FailSpan(span trace.Span, err error, msg string) {
	if err == nil || span == nil {
		return
	}
	span.RecordError(err)
	span.SetStatus(codes.Error, msg)
}

// MarkError marks the span in ctx failed with err, for a handler that turns a
// backend error into a 4xx answer the HTTP instrumentation would not flag.
func MarkError(ctx context.Context, err error) {
	if err == nil {
		return
	}
	FailSpan(trace.SpanFromContext(ctx), err, err.Error())
}
