package sinks

import (
	"context"
	"log/slog"
	"os"
	"time"

	"github.com/getsentry/sentry-go"
	"github.com/siprtcio/go-observability/logging"
)

// NewSentry returns a handler reporting error, fatal and panic records to
// Sentry, tagged with tag and the hostname.
func NewSentry(dsn, tag string) (slog.Handler, error) {
	client, err := sentry.NewClient(sentry.ClientOptions{Dsn: dsn})
	if err != nil {
		return nil, err
	}
	scope := sentry.NewScope()
	host, _ := os.Hostname()
	scope.SetTags(map[string]string{"tag": tag, "hostname": host})
	return sentryHandler{hub: sentry.NewHub(client, scope)}, nil
}

type sentryHandler struct {
	hub   *sentry.Hub
	attrs []slog.Attr
}

func (h sentryHandler) Enabled(_ context.Context, l slog.Level) bool { return l >= logging.LevelError }

func (h sentryHandler) Handle(_ context.Context, r slog.Record) error {
	ev := sentry.NewEvent()
	ev.Message = r.Message
	ev.Timestamp = r.Time
	ev.Level = sentry.LevelError
	if r.Level >= logging.LevelFatal {
		ev.Level = sentry.LevelFatal
	}
	extra := make(map[string]interface{}, len(h.attrs)+r.NumAttrs())
	add := func(a slog.Attr) bool {
		v := a.Value.Resolve().Any()
		if err, ok := v.(error); ok {
			v = err.Error()
		}
		extra[a.Key] = v
		return true
	}
	for _, a := range h.attrs {
		add(a)
	}
	r.Attrs(add)
	ev.Extra = extra
	h.hub.CaptureEvent(ev)
	if r.Level >= logging.LevelFatal {
		h.hub.Flush(2 * time.Second) // the process is about to exit
	}
	return nil
}

func (h sentryHandler) WithAttrs(as []slog.Attr) slog.Handler {
	return sentryHandler{hub: h.hub, attrs: append(append([]slog.Attr{}, h.attrs...), as...)}
}

func (h sentryHandler) WithGroup(string) slog.Handler { return h }
