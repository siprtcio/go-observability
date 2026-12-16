// Package echoobs is echo middleware for request logs and metrics, plus the
// liveness and readiness handlers.
//
// Register it after the tracing middleware (otelecho) so each request's span
// is in its context and log lines carry trace_id/span_id:
//
//	e.Use(middleware.RequestID())
//	e.Use(otelecho.Middleware(name, otelecho.WithSkipper(echoobs.SkipProbes)))
//	e.Use(gobind.BindRequest()) // optional fallback
//	e.Use(echoobs.ActiveRequests())
//	e.Use(echoobs.RequestLog(echoobs.RequestLogConfig{AccessLog: true}))
//	e.Use(middleware.RecoverWithConfig(middleware.RecoverConfig{LogErrorFunc: echoobs.RecoverLog(nil)}))
//	e.GET(echoobs.LivenessPath, echoobs.Liveness)
//	e.GET(echoobs.ReadinessPath, echoobs.Readiness(checks...))
package echoobs

import (
	"context"
	"log/slog"
	"net/http"
	"regexp"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/siprtcio/go-observability/logging"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

const (
	LivenessPath  = "/healthz"
	ReadinessPath = "/readyz"

	scope    = "github.com/siprtcio/go-observability/echoobs"
	quietKey = "echoobs.quiet"
)

func isProbe(c echo.Context) bool {
	p := c.Request().URL.Path
	return p == LivenessPath || p == ReadinessPath
}

// SkipProbes is an echo Skipper that skips the probe paths, for middleware
// such as otelecho: probes are frequent and say nothing.
func SkipProbes(c echo.Context) bool { return isProbe(c) }

// Quiet marks a route whose successful requests are routine (cron endpoints
// called thousands of times an hour): RequestLog logs them at debug. Failures
// and slow requests on it are logged as usual.
func Quiet(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		c.Set(quietKey, true)
		return next(c)
	}
}

// IsQuiet reports whether the request's route was marked with Quiet.
func IsQuiet(c echo.Context) bool { return c.Get(quietKey) == true }

var routeParam = regexp.MustCompile(`:([A-Za-z0-9_]+)`)

// RouteTemplate renders an echo route as /v1/{account_id}/Workspaces/...,
// never the raw URL, which carries IDs. An unmatched route is "unmatched".
func RouteTemplate(path string) string {
	if path == "" {
		return "unmatched"
	}
	return routeParam.ReplaceAllString(path, "{$1}")
}

func orDefault(l *slog.Logger) func() *slog.Logger {
	if l != nil {
		return func() *slog.Logger { return l }
	}
	return slog.Default
}

// RequestLogConfig configures RequestLog.
type RequestLogConfig struct {
	// AccessLog logs successful requests at info; otherwise at debug.
	AccessLog bool
	// SlowRequest is the duration from which a request logs at warning
	// (default 2s).
	SlowRequest time.Duration
	// AccountHeader, when set, is logged as account_sid (for example
	// "X-Auth-ID").
	AccountHeader string
	// Logger defaults to slog.Default() at each request.
	Logger *slog.Logger
}

// RequestLog logs one line per request: method, path (route template), status,
// duration_ms, request_id, account_sid, error, and the span's trace ids.
// Headers and bodies are never logged. 5xx log as error; 4xx and slow
// requests as warning; the rest at info when AccessLog, else debug. Quiet
// routes log successes at debug. Probes are not logged.
func RequestLog(cfg RequestLogConfig) echo.MiddlewareFunc {
	if cfg.SlowRequest <= 0 {
		cfg.SlowRequest = 2 * time.Second
	}
	logger := orDefault(cfg.Logger)
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			if isProbe(c) {
				return next(c)
			}
			start := time.Now()
			err := next(c)
			if err != nil {
				c.Error(err) // write the response now so its status is known
			}
			elapsed := time.Since(start)
			status := c.Response().Status
			fields := map[string]any{
				"method":      c.Request().Method,
				"path":        RouteTemplate(c.Path()),
				"status":      status,
				"duration_ms": elapsed.Milliseconds(),
				"request_id":  c.Response().Header().Get(echo.HeaderXRequestID),
			}
			if cfg.AccountHeader != "" {
				if acc := c.Request().Header.Get(cfg.AccountHeader); acc != "" {
					fields["account_sid"] = acc
				}
			}
			if err != nil {
				fields["error"] = err.Error()
			}
			level := logging.LevelDebug
			switch {
			case status >= 500:
				level = logging.LevelError
			case status >= 400 || elapsed >= cfg.SlowRequest:
				level = logging.LevelWarn
			case cfg.AccessLog && !IsQuiet(c):
				level = logging.LevelInfo
			}
			logging.Emit(c.Request().Context(), logger(), 0, level, "HTTP request completed", fields)
			return nil // already handled by c.Error
		}
	}
}

// RecoverLog returns echo's Recover LogErrorFunc: a recovered panic is logged
// once, at error, with its stack. It runs inside the request, so the line
// carries the request's trace. A nil logger means slog.Default().
func RecoverLog(l *slog.Logger) func(c echo.Context, err error, stack []byte) error {
	logger := orDefault(l)
	return func(c echo.Context, err error, stack []byte) error {
		logging.Emit(c.Request().Context(), logger(), 0, logging.LevelError, "panic recovered", map[string]any{
			"error":  err,
			"method": c.Request().Method,
			"route":  RouteTemplate(c.Path()),
			"stack":  string(stack),
		})
		return err
	}
}

// ActiveRequests keeps the http.server.active_requests up-down counter by
// method. Probes are not counted.
func ActiveRequests() echo.MiddlewareFunc {
	active, err := otel.Meter(scope).Int64UpDownCounter("http.server.active_requests",
		metric.WithDescription("Number of in-flight HTTP server requests."),
		metric.WithUnit("{request}"))
	if err != nil {
		otel.Handle(err)
	}
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			if active == nil || isProbe(c) {
				return next(c)
			}
			attrs := metric.WithAttributes(attribute.String("http.request.method", c.Request().Method))
			ctx := c.Request().Context()
			active.Add(ctx, 1, attrs)
			defer active.Add(ctx, -1, attrs)
			return next(c)
		}
	}
}

// Check is one readiness dependency check.
type Check struct {
	Name string
	Fn   func(context.Context) error
}

// Liveness answers 200 while the process serves HTTP. It checks no
// dependency, so an outage of one does not get every pod restarted.
func Liveness(c echo.Context) error {
	return c.JSON(http.StatusOK, map[string]string{"status": "ok"})
}

// Readiness answers 200 when every check passes within 3s, else 503 with the
// failing names. Errors are logged at warning, not returned: they may hold
// hostnames.
func Readiness(checks ...Check) echo.HandlerFunc {
	return func(c echo.Context) error {
		ctx, cancel := context.WithTimeout(c.Request().Context(), 3*time.Second)
		defer cancel()
		result := make(map[string]string, len(checks))
		ok := true
		for _, ch := range checks {
			if err := ch.Fn(ctx); err != nil {
				ok = false
				result[ch.Name] = "down"
				logging.Emit(ctx, slog.Default(), 0, logging.LevelWarn, "readiness check failed",
					map[string]any{"check": ch.Name, "error": err.Error()})
			} else {
				result[ch.Name] = "up"
			}
		}
		if !ok {
			return c.JSON(http.StatusServiceUnavailable, result)
		}
		return c.JSON(http.StatusOK, result)
	}
}
