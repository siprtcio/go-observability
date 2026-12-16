package logging

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

var timeNow = time.Now

// Emit writes one record to l at level with fields sorted by key. pc is the
// caller's program counter, from which file and func are written; 0 writes
// neither. It is the back end for a service facade such as
// logger.Info(msg, LogFields):
//
//	func Info(msg string, f LogFields) {
//		logging.Emit(context.Background(), current(), logging.CallerPC(1), logging.LevelInfo, msg, f)
//	}
//
// Field names that clash with the line's own keys are renamed (see
// RenameReserved).
func Emit(ctx context.Context, l *slog.Logger, pc uintptr, level slog.Level, msg string, fields map[string]any) {
	if ctx == nil {
		ctx = context.Background()
	}
	if l == nil || !l.Enabled(ctx, level) {
		return
	}
	r := slog.NewRecord(timeNow(), level, msg, pc)
	if pc != 0 {
		r.AddAttrs(callerAttrs(pc)...)
	}
	if len(fields) > 0 {
		keys := make([]string, 0, len(fields))
		for k := range fields {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			r.AddAttrs(slog.Any(RenameReserved(k), fields[k]))
		}
	}
	_ = l.Handler().Handle(ctx, r)
}

// CallerPC returns the program counter skip frames above its caller: 0 is
// the function calling CallerPC, 1 that function's caller, and so on.
func CallerPC(skip int) uintptr {
	var pcs [1]uintptr
	if runtime.Callers(skip+2, pcs[:]) == 0 {
		return 0
	}
	return pcs[0]
}

func callerAttrs(pc uintptr) []slog.Attr {
	frame, _ := runtime.CallersFrames([]uintptr{pc}).Next()
	file, fn := "?", "?()"
	if frame.File != "" {
		file = fmt.Sprintf("%s:%d", filepath.Base(frame.File), frame.Line)
	}
	if frame.Function != "" {
		fn = strings.TrimLeft(filepath.Ext(frame.Function), ".") + "()"
	}
	return []slog.Attr{slog.String("file", file), slog.String("func", fn)}
}
