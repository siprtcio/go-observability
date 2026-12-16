//go:build windows || plan9

package sinks

import (
	"errors"
	"log/slog"
)

// NewSyslog is not available on this platform.
func NewSyslog(addr, facility, tag string, level slog.Leveler) (slog.Handler, error) {
	return nil, errors.New("sinks: syslog is not supported on this platform")
}
