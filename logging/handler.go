package logging

import (
	"context"
	"log/slog"

	"github.com/siprtcio/go-observability/gobind"
	"go.opentelemetry.io/otel/trace"
)

// maxMessageBytes caps the message; field values are capped in clean.go.
const maxMessageBytes = 1024

// NewHandler wraps next so every record is cleaned (message and fields) and
// carries trace_id/span_id of the active span. New uses it; use it directly to
// put the same behaviour in front of a handler of your own.
func NewHandler(next slog.Handler) slog.Handler { return handler{next} }

type handler struct{ next slog.Handler }

func (h handler) Enabled(ctx context.Context, l slog.Level) bool { return h.next.Enabled(ctx, l) }

func (h handler) Handle(ctx context.Context, r slog.Record) error {
	out := slog.NewRecord(r.Time, r.Level, cut(scrub(r.Message), maxMessageBytes), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		out.AddAttrs(cleanAttr(a))
		return true
	})
	if sc, ok := SpanContext(ctx); ok {
		out.AddAttrs(slog.String("trace_id", sc.TraceID().String()), slog.String("span_id", sc.SpanID().String()))
	}
	return h.next.Handle(ctx, out)
}

func (h handler) WithAttrs(as []slog.Attr) slog.Handler {
	clean := make([]slog.Attr, 0, len(as))
	for _, a := range as {
		clean = append(clean, cleanAttr(a))
	}
	return handler{h.next.WithAttrs(clean)}
}

func (h handler) WithGroup(name string) slog.Handler { return handler{h.next.WithGroup(name)} }

// SpanContext returns the span context of the active span in ctx or, failing
// that, of the span gobind bound to the current goroutine.
func SpanContext(ctx context.Context) (trace.SpanContext, bool) {
	if ctx != nil {
		if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
			return sc, true
		}
	}
	return gobind.SpanContext()
}

// TraceFields returns "trace_id", id, "span_id", id for the active span (see
// SpanContext), or nil when there is none. IDs are never made up.
func TraceFields(ctx context.Context) []any {
	sc, ok := SpanContext(ctx)
	if !ok {
		return nil
	}
	return []any{"trace_id", sc.TraceID().String(), "span_id", sc.SpanID().String()}
}
