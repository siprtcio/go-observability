package logging

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
)

// RedactURL hides the password in a URL such as amqp://user:pass@host/ before
// it is logged. Unparseable input is replaced entirely.
func RedactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "[unparseable url]"
	}
	return u.Redacted()
}

// Printer adapts a logger to libraries that log with Print-style methods
// (Info(args...), Errorf(format, args...)), such as the paota worker pool.
// Every line carries component so it can be told apart from the service's own.
// Fatal and Panic are logged at error and do not stop the process: a library
// must not decide to exit the service.
type Printer struct {
	logger    func() *slog.Logger
	component string
}

// NewPrinter returns a Printer writing through the logger that get returns
// at each call (so a logger replaced after startup is picked up).
func NewPrinter(get func() *slog.Logger, component string) *Printer {
	return &Printer{logger: get, component: component}
}

func (p *Printer) log(level slog.Level, msg string) {
	Emit(context.Background(), p.logger(), 0, level, strings.TrimSpace(msg), map[string]any{"component": p.component})
}

func (p *Printer) Debug(args ...any)   { p.log(LevelDebug, fmt.Sprint(args...)) }
func (p *Printer) Info(args ...any)    { p.log(LevelInfo, fmt.Sprint(args...)) }
func (p *Printer) Warn(args ...any)    { p.log(LevelWarn, fmt.Sprint(args...)) }
func (p *Printer) Warning(args ...any) { p.log(LevelWarn, fmt.Sprint(args...)) }
func (p *Printer) Error(args ...any)   { p.log(LevelError, fmt.Sprint(args...)) }
func (p *Printer) Fatal(args ...any)   { p.log(LevelError, fmt.Sprint(args...)) }
func (p *Printer) Panic(args ...any)   { p.log(LevelError, fmt.Sprint(args...)) }

func (p *Printer) Debugln(args ...any)   { p.log(LevelDebug, fmt.Sprintln(args...)) }
func (p *Printer) Infoln(args ...any)    { p.log(LevelInfo, fmt.Sprintln(args...)) }
func (p *Printer) Warnln(args ...any)    { p.log(LevelWarn, fmt.Sprintln(args...)) }
func (p *Printer) Warningln(args ...any) { p.log(LevelWarn, fmt.Sprintln(args...)) }
func (p *Printer) Errorln(args ...any)   { p.log(LevelError, fmt.Sprintln(args...)) }
func (p *Printer) Fatalln(args ...any)   { p.log(LevelError, fmt.Sprintln(args...)) }
func (p *Printer) Panicln(args ...any)   { p.log(LevelError, fmt.Sprintln(args...)) }

func (p *Printer) Debugf(f string, args ...any)   { p.log(LevelDebug, fmt.Sprintf(f, args...)) }
func (p *Printer) Infof(f string, args ...any)    { p.log(LevelInfo, fmt.Sprintf(f, args...)) }
func (p *Printer) Warnf(f string, args ...any)    { p.log(LevelWarn, fmt.Sprintf(f, args...)) }
func (p *Printer) Warningf(f string, args ...any) { p.log(LevelWarn, fmt.Sprintf(f, args...)) }
func (p *Printer) Errorf(f string, args ...any)   { p.log(LevelError, fmt.Sprintf(f, args...)) }
func (p *Printer) Fatalf(f string, args ...any)   { p.log(LevelError, fmt.Sprintf(f, args...)) }
func (p *Printer) Panicf(f string, args ...any)   { p.log(LevelError, fmt.Sprintf(f, args...)) }
