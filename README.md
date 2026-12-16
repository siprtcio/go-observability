# go-observability

Shared observability for siprtc's Go services. It covers logs that carry the trace,
OpenTelemetry setup, and tracing for inbound HTTP, outbound HTTP, MySQL and RabbitMQ,
with no business types.

It was extracted from taskrouter (`feature/observability-tracing`), where it was
verified end to end on DEV. It is meant to be adopted by taskrouter,
contactcenterservice and msteamservice.

| Package | What it gives you |
|---|---|
| `otelsetup` | `Init`: OTLP gRPC traces and metrics, resource, sampler, propagator, idempotent shutdown. `FailSpan`, `MarkError` |
| `logging` | `log/slog` logger (JSON/text). `trace_id`/`span_id` from ctx, secret redaction, value size caps, logrus level names, `Emit` for facades, paota `Printer` |
| `logging/sinks` | Optional syslog and Sentry handlers (Sentry is only compiled where imported) |
| `echoobs` | Echo request log, active-requests gauge, `/healthz` and `/readyz`, recover logging, `Quiet` routes |
| `httptrace` | Outbound HTTP client spans for `net/http` and resty |
| `beegosql` | beego ORM databases opened through otelsql: query spans and pool metrics |
| `amqptrace` | W3C trace context across RabbitMQ (`StartPublish`, `Wrap` consumer), message metrics |
| `gobind` | **Opt-in** fallback: binds a span to the current goroutine for code that does not pass `ctx` yet |

Requires Go 1.24 or later. The module pins OTel v1.39, but a service on OTel v1.48
or Go 1.26 can bump it, and that combination is tested too
([07-testing-report](docs/observability-analysis/07-testing-report.md)).

```sh
go get github.com/siprtcio/go-observability@v0.1.0
```

## Principles

- **`ctx` is the carrier.** Spans, logs, SQL, HTTP and AMQP all read the active span from `context.Context`. `gobind` is only a bridge for legacy call chains and is off until a service calls it.
- **No orphan client spans.** The sampler is `ParentBased(TraceIDRatioBased)`, except that a *client* or *producer* span with no parent is dropped. Background SQL, Redis and HTTP calls don't flood the backend with one-span traces.
- **Telemetry never fails a request.** The collector connection is lazy. If it is down at startup, `Init` neither blocks nor fails, and export errors go to OTel's error handler.
- **The module never reads the environment.** Each service maps its own config into the `Config` structs.
- **Log keys are stable.** They match the services' earlier logrus output (`time level msg file func host tag version service environment trace_id span_id`), so SigNoz log pipelines keep parsing them.

## 1. Telemetry setup (`otelsetup`)

```go
shutdown, err := otelsetup.Init(ctx, otelsetup.Config{
    ServiceName:    cfg.OtelServiceName,  // e.g. "taskrouter-api"
    ServiceVersion: version,              // build number via -ldflags "-X main.version=…"
    Environment:    cfg.Environment,      // deployment.environment: DEV, QA, PROD
    CollectorAddr:  cfg.TraceCollector,   // host:port of the OTLP gRPC collector
    SampleRatio:    cfg.OtelSampleRatio,  // 0..1, root spans only; children follow their parent
    Metrics:        cfg.OtelMetrics,      // also export metrics (default 30s interval)
})
if err != nil {
    slog.Error("telemetry disabled", "error", err) // keep serving, untraced
    otelsetup.InstallPropagator()                  // still forward incoming trace headers
}                                                  // on success Init also sets otelsetup.Enabled()
```

`Init` may run once per process. A second call returns `ErrAlreadyInitialized`.
The returned `Shutdown` flushes metrics, then traces, then closes the collector connection; it is safe to call more than once.

The resource carries `service.name`, `service.version`, `deployment.environment` and
`host.name`, plus anything in `OTEL_RESOURCE_ATTRIBUTES`.

Marking errors:

```go
otelsetup.MarkError(ctx, err)               // error status + exception event on ctx's span, no-op if nil
otelsetup.FailSpan(span, err, "load task")  // same, on a span you hold
```

## 2. Logging (`logging`)

```go
log, err := logging.New(logging.Config{
    Level: "info", Format: "json",                 // trace|debug|info|warn|error|fatal|panic ; json|text
    Service: "contactcenter-api", Version: version,
    Environment: "DEV", Tag: "contactcenter",
})
if err != nil { log.Warn(err.Error()) }            // unknown level: still a working logger at info
slog.SetDefault(log)

slog.InfoContext(ctx, "task created", "task_sid", sid) // carries trace_id and span_id of ctx's span
```

Each line is one JSON object:

```json
{"time":"2026-12-16T10:04:05.123Z","level":"info","msg":"task created","file":"manager/tasks.go:212",
 "func":"manager.CreateTask","version":"1757","host":"taskrouter-api-7c9…","tag":"taskrouter",
 "service":"taskrouter-api","environment":"DEV","task_sid":"WT…",
 "trace_id":"cf5c70b1d07b5ce8ef8687cbeb7f1713","span_id":"9a1e…"}
```

Every field is cleaned:
- Values of secret-looking keys (`password`, `token`, `authorization`, `secret`, `apikey`, …) become `[REDACTED]`.
- Credentials inside URLs and text are scrubbed.
- Long values are truncated.
- A value whose `String()` or `MarshalJSON()` panics is logged as that panic.
- Keys that clash with reserved ones (`msg`, `level`, `time`, …) are renamed (`RenameReserved`).

### Keeping an existing `logger.Info(msg, fields)` API

Services keep their logger package and its call sites, and swap its internals for `logging.Emit`:

```go
package logger

type LogFields map[string]interface{}

var Version = "dev"
var std atomic.Pointer[slog.Logger] // set in InitLogger from logging.New(...)

func Info(msg string, f LogFields)                       { emit(context.Background(), logging.LevelInfo, msg, f) }
func InfoCtx(ctx context.Context, msg string, f LogFields) { emit(ctx, logging.LevelInfo, msg, f) }

func emit(ctx context.Context, lvl slog.Level, msg string, f LogFields) {
    logging.Emit(ctx, std.Load(), logging.CallerPC(2), lvl, msg, f) // 0 emit, 1 Info, 2 its caller
}
```

`Emit` sorts the fields for a stable output order, sets `file` and `func` from the caller's PC, and is a no-op when the level is disabled.

### paota's logger

```go
paotaLogger.ApplyLogger(logging.NewPrinter(slog.Default, "paota")) // Printf/Infof/... → slog, URLs redacted
```

### Extra sinks (`logging/sinks`)

```go
var extra []slog.Handler
if addr := cfg.LoggingSyslog; addr != "" {        // e.g. "udp://10.0.0.5:514"
    h, err := sinks.NewSyslog(addr, "local0", "taskrouter", logging.LevelInfo)
    if err == nil { extra = append(extra, h) }
}
if dsn := cfg.LoggingSentry; dsn != "" {           // error+ only
    h, err := sinks.NewSentry(dsn, "taskrouter")
    if err == nil { extra = append(extra, h) }
}
log, _ := logging.New(logging.Config{ /* … */ Sinks: extra })
```

Both are optional. When logs already reach SigNoz through the cluster's log collector, leave them unset.

## 3. Inbound HTTP (echo)

```go
e := echo.New()
e.Use(middleware.RequestID())
e.Use(otelecho.Middleware(cfg.OtelServiceName, otelecho.WithSkipper(echoobs.SkipProbes)))
e.Use(gobind.BindRequest())                       // optional, see §7
e.Use(echoobs.ActiveRequests())                   // http.server.active_requests gauge
e.Use(echoobs.RequestLog(echoobs.RequestLogConfig{
    AccessLog:     cfg.HTTPAccessLog,             // successes at info (else debug)
    SlowRequest:   2 * time.Second,               // warning from here on
    AccountHeader: "X-Auth-ID",                   // logged as account_sid
}))
e.Use(middleware.RecoverWithConfig(middleware.RecoverConfig{LogErrorFunc: echoobs.RecoverLog(slog.Default())}))

e.GET(echoobs.LivenessPath, echoobs.Liveness)     // /healthz: process is serving
e.GET(echoobs.ReadinessPath, echoobs.Readiness(   // /readyz: dependencies, 3s budget
    echoobs.Check{Name: "mysql", Fn: func(ctx context.Context) error { return beegosql.Ping(ctx, "default") }},
    echoobs.Check{Name: "redis", Fn: func(ctx context.Context) error { return rdb.Ping(ctx).Err() }},
))

e.GET("/v1/Workspaces/:sid/Tasks", h.List, echoobs.Quiet) // a polled route: successes at debug
```

The request log writes one line per request: `method`, `path` (the route template, such as `/v1/Workspaces/:sid`), `status`, `duration_ms`, `request_id`, `account_sid`, `error`, `trace_id` and `span_id`. Headers and bodies are never logged.

In handlers, use the request's context everywhere:

```go
ctx := c.Request().Context()
task, err := mgr.CreateTask(ctx, req)
if err != nil { otelsetup.MarkError(ctx, err) }
```

## 4. Outbound HTTP (`httptrace`)

```go
httptrace.InstrumentDefaultTransport()     // http.DefaultClient / http.Get
client := httptrace.NewRestyClient()       // replaces resty.New()
resp, err := client.R().SetContext(ctx).Get(url)

hc := httptrace.WrapHTTPClient(&http.Client{Timeout: 5 * time.Second})
```

There is one client span per call, and it is created only under a parent span, so health pollers stay silent. Trace headers (`traceparent`) are injected so the callee joins the trace. To also pick up a goroutine-bound span, use `httptrace.Instrument(base)`.

## 5. MySQL (`beegosql`)

```go
// instead of orm.RegisterDataBase("default", "mysql", dsn, orm.MaxIdleConnections(10), orm.MaxOpenConnections(50))
if err := beegosql.Register("default", "mysql", dsn, orm.MaxIdleConnections(10), orm.MaxOpenConnections(50)); err != nil {
    return err
}

o := orm.NewOrm()
err := o.QueryTable("tasks").Filter("sid", sid).OneWithCtx(ctx, &task) // span under ctx's span
_, err = o.InsertWithCtx(ctx, &log)
```

- Spans carry `db.statement` with `?` placeholders, never argument values. The DSN gets `interpolateParams=true`, which saves a prepare round trip per query.
- Pool metrics are exported as `db.sql.connection.*`.
- Only `*WithCtx` calls are traced under the request. A plain `One()` has no parent, so the sampler drops it.
- **Raw SQL:** in beego v2.3.x `RawWithCtx` ignores its context. Use the `*sql.DB` instead:

  ```go
  db, _ := orm.GetDB("default")
  _, err := db.ExecContext(ctx, "UPDATE worker_channel SET assigned_tasks = assigned_tasks + ? WHERE sid = ?", d, sid)
  ```

## 6. Redis and Mongo (no wrapper needed)

```go
rdb := redis.NewClient(opts)
_ = redisotel.InstrumentTracing(rdb)                                 // github.com/redis/go-redis/extra/redisotel/v9

clientOpts := options.Client().ApplyURI(uri).SetMonitor(otelmongo.NewMonitor()) // go.opentelemetry.io/contrib/.../mongo/otelmongo
```

Pass `ctx` to every command (`rdb.Get(ctx, k)`, `coll.InsertOne(ctx, doc)`).

## 7. RabbitMQ (`amqptrace`)

`amqptrace` works on plain `map[string]string` headers. With paota it needs
`Signature.Headers`, which the siprtcio fork adds (paota v1.1.15):

```
// go.mod
replace github.com/surendratiwari3/paota => github.com/siprtcio/paota v1.1.15
```

**Publish:**

```go
sig := &schema.Signature{Name: "SendNotification", Args: args, RoutingKey: queue}
ctx, end := amqptrace.StartPublish(ctx, queue, sig.Name, &sig.Headers) // producer span + traceparent header
_, err := pool.SendTaskWithContext(ctx, sig)
end(err)
```

**Consume:**

```go
handler := amqptrace.Wrap(amqptrace.ConsumerConfig{Queue: queue}, "SendNotification",
    func(s *schema.Signature) map[string]string { return s.Headers },
    func(ctx context.Context, s *schema.Signature) error {
        slog.InfoContext(ctx, "processing", "task", s.UUID) // in the publisher's trace
        return svc.Send(ctx, s)
    })
_ = pool.RegisterTasks(map[string]interface{}{"SendNotification": handler})
```

- The consumer span is a child of the producer span, so one trace runs from the HTTP request through processing.
- A message without trace headers starts a new trace.
- Metrics: `messaging.client.sent.messages`, `messaging.process.messages` and `messaging.process.duration`, by queue, task and outcome.
- A panic in the handler is recorded on the span and then re-raised.
- `Inject` never overwrites a header the application set.
- `ConsumerConfig.BindGoroutine: true` also binds the span with `gobind`, for handlers that don't pass `ctx` yet.

## 8. Goroutine fallback (`gobind`, opt-in)

For services where `ctx` doesn't reach every log call or HTTP client yet:

```go
e.Use(gobind.BindRequest())       // binds the request's span to the handler goroutine
unbind := gobind.Bind(ctx); defer unbind()
```

While something is bound, logs written without a span-carrying ctx take `trace_id`/`span_id` from the binding, and `httptrace.Instrument` / `amqptrace.Inject` parent on it.

It reads goroutine IDs from `runtime.Stack`, which is cheap but not free, and does nothing until the first `Bind`. Treat it as a migration aid: thread `ctx`, then remove it.

## 9. Graceful shutdown

```go
quit := make(chan os.Signal, 1)
signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
<-quit

ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
defer cancel()
_ = e.Shutdown(ctx)          // stop taking requests, finish in-flight
pool.Stop()                  // paota consumers, if any
_ = shutdown(ctx)            // flush spans and metrics last
```

## Service configuration (suggested env names)

The module reads no environment variables. These are the names the services map into `Config`:

| Env | Maps to | Default |
|---|---|---|
| `TRACE` | enable telemetry | `false` |
| `TRACE_COLLECTOR` | `otelsetup.Config.CollectorAddr` | n/a |
| `OTEL_SERVICE_NAME` | `ServiceName` | the service's name |
| `OTEL_TRACES_SAMPLER_ARG` | `SampleRatio` | `1.0` |
| `OTEL_METRICS_ENABLED` | `Metrics` | `true` |
| `OTEL_RESOURCE_ATTRIBUTES` | extra resource attributes (read by the SDK) | n/a |
| `ENVIRONMENT` | `Environment`, `logging.Config.Environment` | n/a |
| `LOG_LEVEL`, `LOG_FORMAT` | `logging.Config.Level`, `Format` | `info`, `json` |
| `HTTP_ACCESS_LOG` | `echoobs.RequestLogConfig.AccessLog` | `false` |
| `LOGGING_SYSLOG`, `LOGGING_SENTRY` | `sinks.NewSyslog`, `sinks.NewSentry` | unset |

Set the build version with `docker build --build-arg VERSION=<build>` and `-ldflags "-X main.version=${VERSION}"`.

## Per-service examples

**taskrouter (API and RabbitMQ consumer).** The source of this module. Its `tracing`, `httpmw`, `database/otel.go` and `consumer/otel.go` packages map one to one onto `otelsetup`/`httptrace`, `echoobs`, `beegosql` and `amqptrace`. Producer: `amqptrace.StartPublish` in `producer.rmqPublish`.

**contactcenterservice (API and 13 paota consumers).**
1. `logger/` becomes a facade over `logging.Emit`; its 1,722 call sites don't change.
2. `database.go` calls `beegosql.Register`.
3. The 40 `resty.New()` calls become `httptrace.NewRestyClient()`.
4. Each consumer registers through `amqptrace.Wrap`.

**msteamservice (API, paota producer only).**
1. Same logger facade.
2. `beegosql.Register`.
3. `amqptrace.StartPublish` in its publish helper.
4. paota moves from v1.1.11 to the fork v1.1.15.

## Development

```sh
go test -race -cover ./...                         # unit tests; MySQL tests need OBS_TEST_MYSQL_DSN
OBS_TEST_MYSQL_DSN='root:pw@tcp(127.0.0.1:33061)/test' go test ./beegosql/
cd integration && go test -tags=integration ./...  # real RabbitMQ round trip through paota
```

`integration/` is a separate module, so the main module never depends on paota.

Design and analysis notes are in [docs/observability-analysis](docs/observability-analysis).

## License

MIT
