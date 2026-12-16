package logging

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/siprtcio/go-observability/gobind"
	"go.opentelemetry.io/otel/trace"
)

// lines decodes every JSON line in buf.
func lines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	sc := bufio.NewScanner(bytes.NewReader(buf.Bytes()))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("not JSON: %s: %v", sc.Text(), err)
		}
		out = append(out, m)
	}
	return out
}

func spanCtx(traceHex, spanHex string) context.Context {
	tid, _ := trace.TraceIDFromHex(traceHex)
	sid, _ := trace.SpanIDFromHex(spanHex)
	return trace.ContextWithSpanContext(context.Background(),
		trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled}))
}

func info(t *testing.T, cfg Config, ctx context.Context, msg string, fields map[string]any) map[string]any {
	t.Helper()
	var buf bytes.Buffer
	cfg.Output = &buf
	if cfg.Level == "" {
		cfg.Level = "debug"
	}
	l, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	Emit(ctx, l, CallerPC(0), LevelInfo, msg, fields)
	got := lines(t, &buf)
	if len(got) != 1 {
		t.Fatalf("want 1 line, got %d: %s", len(got), buf.String())
	}
	return got[0]
}

func TestJSONShape(t *testing.T) {
	m := info(t, Config{Service: "svc-api", Version: "1758", Environment: "DEV", Tag: "svc"}, context.Background(),
		"task created", map[string]any{"task_sid": "WT1", "count": 3})
	for k, want := range map[string]any{
		"level": "info", "msg": "task created", "service": "svc-api", "version": "1758",
		"environment": "DEV", "tag": "svc", "task_sid": "WT1", "count": float64(3),
	} {
		if m[k] != want {
			t.Errorf("%s = %v, want %v", k, m[k], want)
		}
	}
	for _, k := range []string{"time", "host", "file", "func"} {
		if m[k] == nil || m[k] == "" {
			t.Errorf("%s missing", k)
		}
	}
	if !strings.HasPrefix(m["file"].(string), "logging_test.go:") || m["func"] != "info()" {
		t.Errorf("caller = %v %v", m["file"], m["func"])
	}
	if _, ok := m["trace_id"]; ok {
		t.Error("trace_id written without an active span")
	}
}

func TestLevelFilterAndNames(t *testing.T) {
	var buf bytes.Buffer
	l, _ := New(Config{Level: "warn", Output: &buf})
	Emit(context.Background(), l, 0, LevelInfo, "dropped", nil)
	Emit(context.Background(), l, 0, LevelWarn, "kept", nil)
	Emit(context.Background(), l, 0, LevelFatal, "fatal", nil)
	got := lines(t, &buf)
	if len(got) != 2 || got[0]["level"] != "warning" || got[1]["level"] != "fatal" {
		t.Fatalf("got %v", got)
	}
	if _, ok := got[0]["file"]; ok {
		t.Error("pc 0 must not write file/func")
	}
	if _, err := New(Config{Level: "loud", Output: &buf}); err == nil {
		t.Error("unknown level not reported")
	}
}

func TestTraceIDsFromContext(t *testing.T) {
	m := info(t, Config{}, spanCtx("4bf92f3577b34da6a3ce929d0e0e4736", "00f067aa0ba902b7"), "x", nil)
	if m["trace_id"] != "4bf92f3577b34da6a3ce929d0e0e4736" || m["span_id"] != "00f067aa0ba902b7" {
		t.Fatalf("trace ids = %v %v", m["trace_id"], m["span_id"])
	}
}

func TestTraceIDsFromGoroutineBinding(t *testing.T) {
	defer gobind.Bind(spanCtx("11111111111111111111111111111111", "2222222222222222"))()
	m := info(t, Config{}, context.Background(), "x", nil)
	if m["trace_id"] != "11111111111111111111111111111111" {
		t.Fatalf("bound trace not used: %v", m["trace_id"])
	}
	// An explicit span still wins.
	m = info(t, Config{}, spanCtx("33333333333333333333333333333333", "4444444444444444"), "x", nil)
	if m["trace_id"] != "33333333333333333333333333333333" {
		t.Fatalf("explicit span lost to binding: %v", m["trace_id"])
	}
}

// A service's facade passes its own named map type.
type LogFields map[string]interface{}

func TestRedaction(t *testing.T) {
	m := info(t, Config{}, context.Background(), "login amqp://user:hunter2@mq:5672/ done", map[string]any{
		"password":   "hunter2",
		"authToken":  "abc",
		"fieldsName": "kept", // contains "dsn" only when not split on words
		"url":        "https://u:p4ss@host/x?token=t0k&a=1",
		"header":     "Bearer abcdefghijklmnop",
		"dsn_value":  "root:pw@tcp(db:3306)/app",
		"nested":     LogFields{"api_key": "k", "name": "n"},
		"err":        errors.New("connect root:pw@tcp(db:3306)/app failed"),
	})
	raw, _ := json.Marshal(m)
	for _, secret := range []string{"hunter2", "abc\"", "p4ss", "t0k", "abcdefghijklmnop", ":pw@", "\"k\""} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("secret %q leaked: %s", secret, raw)
		}
	}
	if m["fieldsName"] != "kept" {
		t.Errorf("fieldsName wrongly redacted: %v", m["fieldsName"])
	}
	if n, _ := m["nested"].(map[string]any); n["name"] != "n" || n["api_key"] != "[REDACTED]" {
		t.Errorf("nested named map = %v", m["nested"])
	}
}

func TestLongValuesAreCut(t *testing.T) {
	m := info(t, Config{}, context.Background(), strings.Repeat("m", 5000), map[string]any{"body": strings.Repeat("x", 10000)})
	if len(m["body"].(string)) > 2100 || !strings.Contains(m["body"].(string), "bytes cut") {
		t.Errorf("body not cut: %d bytes", len(m["body"].(string)))
	}
	if len(m["msg"].(string)) > 1100 {
		t.Errorf("message not cut: %d bytes", len(m["msg"].(string)))
	}
}

type boom struct{}

func (*boom) String() string { panic("nil deref") }

func TestPanickingValueDoesNotPanic(t *testing.T) {
	m := info(t, Config{}, context.Background(), "x", map[string]any{"v": (*boom)(nil)})
	if !strings.Contains(m["v"].(string), "panicked") {
		t.Fatalf("v = %v", m["v"])
	}
}

func TestReservedFieldNamesAreRenamed(t *testing.T) {
	m := info(t, Config{Service: "svc"}, context.Background(), "real", map[string]any{"msg": "dup", "service": "other", "trace_id": "fake"})
	if m["msg"] != "real" || m["detail"] != "dup" || m["service"] != "svc" || m["service_field"] != "other" || m["trace_id_field"] != "fake" {
		t.Fatalf("got %v", m)
	}
	if _, ok := m["trace_id"]; ok {
		t.Error("a caller field must not pose as the trace id")
	}
}

func TestConcurrentLogging(t *testing.T) {
	var mu sync.Mutex
	var buf bytes.Buffer
	l, _ := New(Config{Output: writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return buf.Write(p)
	})})
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			ctx := spanCtx("4bf92f3577b34da6a3ce929d0e0e4736", "00f067aa0ba902b7")
			for i := 0; i < 50; i++ {
				Emit(ctx, l, 0, LevelInfo, "tick", map[string]any{"g": g, "i": i})
			}
		}(g)
	}
	wg.Wait()
	if got := len(lines(t, &buf)); got != 16*50 {
		t.Fatalf("%d lines, want %d", got, 16*50)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestTextFormat(t *testing.T) {
	var buf bytes.Buffer
	l, _ := New(Config{Format: "text", Output: &buf})
	Emit(context.Background(), l, 0, LevelInfo, "hello", map[string]any{"password": "x"})
	if s := buf.String(); !strings.Contains(s, "msg=hello") || !strings.Contains(s, "level=info") || strings.Contains(s, "password=x") {
		t.Fatalf("text line = %q", s)
	}
}

func TestPrinterAndRedactURL(t *testing.T) {
	var buf bytes.Buffer
	l, _ := New(Config{Level: "debug", Output: &buf})
	p := NewPrinter(func() *slog.Logger { return l }, "paota")
	p.Infof("worker %d started", 3)
	p.Fatal("library wants out") // must not exit
	got := lines(t, &buf)
	if len(got) != 2 || got[0]["msg"] != "worker 3 started" || got[0]["component"] != "paota" || got[1]["level"] != "error" {
		t.Fatalf("got %v", got)
	}
	if RedactURL("amqp://u:secret@mq/") != "amqp://u:xxxxx@mq/" {
		t.Errorf("RedactURL = %s", RedactURL("amqp://u:secret@mq/"))
	}
	if RedactURL("::not a url") != "[unparseable url]" {
		t.Error("unparseable URL kept")
	}
}

func TestParseLevel(t *testing.T) {
	for in, want := range map[string]string{"": "info", "TRACE": "trace", "warning": "warning", "panic": "panic"} {
		l, ok := ParseLevel(in)
		if !ok || LevelName(l) != want {
			t.Errorf("ParseLevel(%q) = %v %v", in, LevelName(l), ok)
		}
	}
}
