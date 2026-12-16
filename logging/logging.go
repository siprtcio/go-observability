// Package logging builds structured log/slog loggers whose lines carry the
// trace_id and span_id of the active span, with secrets removed.
//
// Output is one JSON (or text) object per line with these keys, the same keys
// the services' earlier logrus loggers wrote, so existing log pipelines keep
// parsing them:
//
//	time, level (lowercase: trace, debug, info, warning, error, fatal, panic),
//	msg, file, func, host, tag, version, service, environment,
//	trace_id, span_id (only when a span is active), and the caller's fields.
//
// trace_id and span_id come from the span in the record's context or, when it
// has none and the service opted in, from gobind's goroutine binding. IDs are
// never generated.
//
// Every field is cleaned on the way out: values of secret-looking keys are
// redacted, credentials inside text are scrubbed, long values are cut and a
// value whose String or MarshalJSON panics is logged as that panic instead of
// crashing the caller.
package logging

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
)

// Levels. Trace, Fatal and Panic extend slog's set so logrus-style callers
// keep their meaning.
const (
	LevelTrace = slog.Level(-8)
	LevelDebug = slog.LevelDebug
	LevelInfo  = slog.LevelInfo
	LevelWarn  = slog.LevelWarn
	LevelError = slog.LevelError
	LevelFatal = slog.Level(12)
	LevelPanic = slog.Level(16)
)

// Config configures New.
type Config struct {
	Level  string    // trace, debug, info, warn, error, fatal, panic (default info)
	Format string    // "json" (default) or "text"
	Output io.Writer // default os.Stderr

	Service     string
	Version     string
	Environment string
	Tag         string

	// Sinks receive every record too, after cleaning and trace fields, for
	// example the syslog and Sentry handlers in logging/sinks.
	Sinks []slog.Handler
}

// New returns a logger as described in the package documentation. An unknown
// level falls back to info and is reported in the returned error together
// with a logger that works.
func New(cfg Config) (*slog.Logger, error) {
	level, ok := ParseLevel(cfg.Level)
	var err error
	if !ok {
		err = fmt.Errorf("logging: unknown level %q, using info", cfg.Level)
	}
	out := cfg.Output
	if out == nil {
		out = os.Stderr
	}
	opts := HandlerOptions(level)
	var base slog.Handler
	if strings.EqualFold(cfg.Format, "text") {
		base = slog.NewTextHandler(out, opts)
	} else {
		base = slog.NewJSONHandler(out, opts)
	}
	if len(cfg.Sinks) > 0 {
		base = Fanout(append([]slog.Handler{base}, cfg.Sinks...)...)
	}
	host, _ := os.Hostname()
	l := slog.New(NewHandler(base)).With(
		"version", cfg.Version,
		"host", host,
		"tag", cfg.Tag,
		"service", cfg.Service,
		"environment", cfg.Environment,
	)
	return l, err
}

// ParseLevel maps a level name to a level. An empty name is info.
func ParseLevel(name string) (slog.Level, bool) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "", "info":
		return LevelInfo, true
	case "trace":
		return LevelTrace, true
	case "debug":
		return LevelDebug, true
	case "warn", "warning":
		return LevelWarn, true
	case "error":
		return LevelError, true
	case "fatal":
		return LevelFatal, true
	case "panic":
		return LevelPanic, true
	}
	return LevelInfo, false
}

// HandlerOptions returns slog options for level that write logrus' level names.
func HandlerOptions(level slog.Leveler) *slog.HandlerOptions {
	return &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) == 0 && a.Key == slog.LevelKey {
				if l, ok := a.Value.Any().(slog.Level); ok {
					a.Value = slog.StringValue(LevelName(l))
				}
			}
			return a
		},
	}
}

// LevelName returns the lowercase logrus name of l.
func LevelName(l slog.Level) string {
	switch {
	case l >= LevelPanic:
		return "panic"
	case l >= LevelFatal:
		return "fatal"
	case l >= LevelError:
		return "error"
	case l >= LevelWarn:
		return "warning"
	case l >= LevelInfo:
		return "info"
	case l >= LevelDebug:
		return "debug"
	default:
		return "trace"
	}
}
