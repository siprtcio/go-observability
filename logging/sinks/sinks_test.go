//go:build !windows && !plan9

package sinks

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/siprtcio/go-observability/logging"
)

func TestSyslogSinkGetsCleanedLines(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()

	h, err := NewSyslog(pc.LocalAddr().String(), "local1", "svc", logging.LevelInfo)
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	l, _ := logging.New(logging.Config{Output: &stderr, Sinks: []slog.Handler{h}})
	logging.Emit(context.Background(), l, 0, logging.LevelError, "db down", map[string]any{"password": "hunter2"})

	_ = pc.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 4096)
	n, _, err := pc.ReadFrom(buf)
	if err != nil {
		t.Fatal(err)
	}
	got := string(buf[:n])
	if !strings.Contains(got, `"msg":"db down"`) || strings.Contains(got, "hunter2") {
		t.Fatalf("syslog line = %s", got)
	}
	if !strings.Contains(stderr.String(), "db down") {
		t.Fatal("the main output lost the line")
	}
}

func TestSentrySinkOnlyErrors(t *testing.T) {
	h, err := NewSentry("", "svc") // empty DSN: a disabled client, no network
	if err != nil {
		t.Fatal(err)
	}
	if h.Enabled(context.Background(), logging.LevelWarn) || !h.Enabled(context.Background(), logging.LevelError) {
		t.Fatal("Sentry must take error and worse only")
	}
	l, _ := logging.New(logging.Config{Output: &bytes.Buffer{}, Sinks: []slog.Handler{h}})
	logging.Emit(context.Background(), l, 0, logging.LevelError, "boom", map[string]any{"err": context.Canceled})
}
