package echoobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
	"github.com/siprtcio/go-observability/logging"
	"go.opentelemetry.io/otel/trace"
)

func testLogger(t *testing.T) (*bytes.Buffer, *slog.Logger) {
	t.Helper()
	var buf bytes.Buffer
	l, err := logging.New(logging.Config{Level: "debug", Output: &buf})
	if err != nil {
		t.Fatal(err)
	}
	return &buf, l
}

func lastLine(t *testing.T, buf *bytes.Buffer) map[string]any {
	t.Helper()
	ls := strings.Split(strings.TrimSpace(buf.String()), "\n")
	var m map[string]any
	if err := json.Unmarshal([]byte(ls[len(ls)-1]), &m); err != nil {
		t.Fatalf("not JSON: %q", buf.String())
	}
	return m
}

func withSpan(r *http.Request) *http.Request {
	tid, _ := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
	sid, _ := trace.SpanIDFromHex("00f067aa0ba902b7")
	sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled})
	return r.WithContext(trace.ContextWithSpanContext(r.Context(), sc))
}

func newEcho(l *slog.Logger, accessLog bool) *echo.Echo {
	e := echo.New()
	e.Use(middleware.RequestID())
	e.Use(ActiveRequests())
	e.Use(RequestLog(RequestLogConfig{AccessLog: accessLog, AccountHeader: "X-Auth-ID", Logger: l}))
	e.Use(middleware.RecoverWithConfig(middleware.RecoverConfig{LogErrorFunc: RecoverLog(l)}))
	e.GET("/v1/:account_id/Tasks/:sid", func(c echo.Context) error { return c.String(http.StatusOK, "ok") })
	e.GET("/cron", func(c echo.Context) error { return c.NoContent(http.StatusOK) }, Quiet)
	e.GET("/fail", func(c echo.Context) error { return errors.New("backend down") })
	e.GET("/bad", func(c echo.Context) error { return echo.NewHTTPError(http.StatusBadRequest, "nope") })
	e.GET("/panic", func(c echo.Context) error { panic("kaboom") })
	e.GET(LivenessPath, Liveness)
	return e
}

func serve(e *echo.Echo, r *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, r)
	return rec
}

func TestRequestLogLine(t *testing.T) {
	buf, l := testLogger(t)
	req := withSpan(httptest.NewRequest(http.MethodGet, "/v1/AC123/Tasks/WT9?token=secret", nil))
	req.Header.Set("X-Auth-ID", "AC123")
	req.Header.Set("Authorization", "Bearer abcdefghijkl")
	if rec := serve(newEcho(l, true), req); rec.Code != 200 {
		t.Fatalf("status %d", rec.Code)
	}
	m := lastLine(t, buf)
	for k, want := range map[string]any{
		"msg": "HTTP request completed", "level": "info", "method": "GET", "path": "/v1/{account_id}/Tasks/{sid}",
		"status": float64(200), "account_sid": "AC123", "trace_id": "4bf92f3577b34da6a3ce929d0e0e4736",
	} {
		if m[k] != want {
			t.Errorf("%s = %v, want %v", k, m[k], want)
		}
	}
	if m["request_id"] == "" || m["duration_ms"] == nil {
		t.Error("request_id or duration_ms missing")
	}
	if s := buf.String(); strings.Contains(s, "secret") || strings.Contains(s, "abcdefghijkl") || strings.Contains(s, "WT9") {
		t.Errorf("raw URL, query or header leaked: %s", s)
	}
}

func TestRequestLogLevels(t *testing.T) {
	buf, l := testLogger(t)
	e := newEcho(l, true)
	for path, want := range map[string]struct {
		status int
		level  string
	}{
		"/fail": {500, "error"}, "/bad": {400, "warning"}, "/cron": {200, "debug"}, "/nope": {404, "warning"},
	} {
		buf.Reset()
		rec := serve(e, httptest.NewRequest(http.MethodGet, path, nil))
		m := lastLine(t, buf)
		if rec.Code != want.status || m["level"] != want.level || m["status"] != float64(want.status) {
			t.Errorf("%s: code %d, line %v; want %d at %s", path, rec.Code, m, want.status, want.level)
		}
	}
	buf.Reset()
	serve(e, httptest.NewRequest(http.MethodGet, "/fail", nil))
	if m := lastLine(t, buf); m["error"] != "backend down" {
		t.Errorf("handler error not logged: %v", m)
	}
	buf.Reset()
	serve(e, httptest.NewRequest(http.MethodGet, "/nope", nil))
	if m := lastLine(t, buf); m["path"] != "unmatched" {
		t.Errorf("unmatched route logged as %v", m["path"])
	}
}

func TestAccessLogOffLogsSuccessAtDebug(t *testing.T) {
	buf, l := testLogger(t)
	serve(newEcho(l, false), httptest.NewRequest(http.MethodGet, "/v1/AC1/Tasks/WT1", nil))
	if m := lastLine(t, buf); m["level"] != "debug" {
		t.Fatalf("level = %v", m["level"])
	}
}

func TestRecoveredPanicIsLoggedOnceWithStack(t *testing.T) {
	buf, l := testLogger(t)
	rec := serve(newEcho(l, true), withSpan(httptest.NewRequest(http.MethodGet, "/panic", nil)))
	if rec.Code != 500 {
		t.Fatalf("status %d", rec.Code)
	}
	var panics, requests int
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var m map[string]any
		_ = json.Unmarshal([]byte(line), &m)
		switch m["msg"] {
		case "panic recovered":
			panics++
			if !strings.Contains(m["stack"].(string), "goroutine") || m["trace_id"] == nil || m["route"] != "/panic" {
				t.Errorf("panic line = %v", m)
			}
		case "HTTP request completed":
			requests++
			if m["status"] != float64(500) {
				t.Errorf("request line status = %v", m["status"])
			}
		}
	}
	if panics != 1 || requests != 1 {
		t.Fatalf("panic lines %d, request lines %d", panics, requests)
	}
}

func TestProbesNotLoggedAndReadiness(t *testing.T) {
	buf, l := testLogger(t)
	e := newEcho(l, true)
	if rec := serve(e, httptest.NewRequest(http.MethodGet, LivenessPath, nil)); rec.Code != 200 {
		t.Fatalf("liveness %d", rec.Code)
	}
	if buf.Len() != 0 {
		t.Fatalf("probe was logged: %s", buf.String())
	}

	up := Check{Name: "mysql", Fn: func(context.Context) error { return nil }}
	down := Check{Name: "redis", Fn: func(context.Context) error { return errors.New("dial redis:6379 refused") }}
	e.GET(ReadinessPath, Readiness(up, down))
	rec := serve(e, httptest.NewRequest(http.MethodGet, ReadinessPath, nil))
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"redis":"down"`) || strings.Contains(rec.Body.String(), "6379") {
		t.Fatalf("readiness = %d %s", rec.Code, rec.Body.String())
	}
	e2 := echo.New()
	e2.GET(ReadinessPath, Readiness(up))
	if rec := serve(e2, httptest.NewRequest(http.MethodGet, ReadinessPath, nil)); rec.Code != 200 {
		t.Fatalf("all up: %d", rec.Code)
	}
	if !SkipProbes(e.NewContext(httptest.NewRequest(http.MethodGet, ReadinessPath, nil), rec)) {
		t.Error("SkipProbes missed the readiness path")
	}
}

func TestRouteTemplate(t *testing.T) {
	if got := RouteTemplate("/v1/:account_id/Workspaces/:workspace_sid"); got != "/v1/{account_id}/Workspaces/{workspace_sid}" {
		t.Fatal(got)
	}
}
