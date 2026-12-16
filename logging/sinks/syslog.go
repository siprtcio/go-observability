//go:build !windows && !plan9

package sinks

import (
	"bytes"
	"context"
	"log/slog"
	"log/syslog"
	"sync"

	"github.com/siprtcio/go-observability/logging"
)

var facilities = map[string]syslog.Priority{
	"local0": syslog.LOG_LOCAL0,
	"local1": syslog.LOG_LOCAL1,
	"local2": syslog.LOG_LOCAL2,
	"local3": syslog.LOG_LOCAL3,
	"local4": syslog.LOG_LOCAL4,
	"local5": syslog.LOG_LOCAL5,
	"local6": syslog.LOG_LOCAL6,
	"local7": syslog.LOG_LOCAL7,
}

// NewSyslog returns a handler writing each record as one JSON line to the
// syslog server at addr over UDP, at the syslog severity matching its level.
// An unknown facility falls back to local0.
func NewSyslog(addr, facility, tag string, level slog.Leveler) (slog.Handler, error) {
	f, ok := facilities[facility]
	if !ok {
		f = syslog.LOG_LOCAL0
	}
	w, err := syslog.Dial("udp", addr, f|syslog.LOG_INFO, tag)
	if err != nil {
		return nil, err
	}
	s := &syslogShared{w: w}
	return syslogHandler{shared: s, inner: slog.NewJSONHandler(&s.buf, logging.HandlerOptions(level))}, nil
}

type syslogShared struct {
	mu  sync.Mutex
	buf bytes.Buffer
	w   *syslog.Writer
}

type syslogHandler struct {
	shared *syslogShared
	inner  slog.Handler
}

func (h syslogHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.inner.Enabled(ctx, l)
}

func (h syslogHandler) Handle(ctx context.Context, r slog.Record) error {
	s := h.shared
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf.Reset()
	if err := h.inner.Handle(ctx, r); err != nil {
		return err
	}
	line := s.buf.String()
	switch {
	case r.Level >= logging.LevelFatal:
		return s.w.Crit(line)
	case r.Level >= logging.LevelError:
		return s.w.Err(line)
	case r.Level >= logging.LevelWarn:
		return s.w.Warning(line)
	case r.Level >= logging.LevelInfo:
		return s.w.Info(line)
	default:
		return s.w.Debug(line)
	}
}

func (h syslogHandler) WithAttrs(as []slog.Attr) slog.Handler {
	return syslogHandler{shared: h.shared, inner: h.inner.WithAttrs(as)}
}

func (h syslogHandler) WithGroup(n string) slog.Handler {
	return syslogHandler{shared: h.shared, inner: h.inner.WithGroup(n)}
}
