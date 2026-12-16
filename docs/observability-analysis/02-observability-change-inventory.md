# 02: Observability change inventory

Each capability added in taskrouter, and where it ended up in this module.

| # | Capability | taskrouter implementation | Module | Notes |
|---|---|---|---|---|
| 1 | Tracer and meter provider | `tracing.Init` | `otelsetup.Init` | Guarded so it runs once (`ErrAlreadyInitialized`); globals set only after success; idempotent shutdown |
| 2 | Sampler | `tracing.NewSampler` | `otelsetup.NewSampler` | ParentBased(ratio); parentless client and producer spans are dropped |
| 3 | Propagation | `tracing.InstallPropagator` | `otelsetup.InstallPropagator` | W3C TraceContext and Baggage |
| 4 | Resource | inline | `otelsetup.NewResource` | service.name, version, deployment.environment, host.name, `OTEL_RESOURCE_ATTRIBUTES` |
| 5 | Span error helpers | `controller.markSpanError`, `manager.failSpan` | `otelsetup.MarkError`, `FailSpan` | nil-safe |
| 6 | slog logger with trace IDs | `logger.InitLogger`, trace handler | `logging.New`, `logging.NewHandler` | ctx first, then the `gobind` fallback |
| 7 | Field cleaning | `logger/clean.go` | `logging/clean.go` | Also walks named string-keyed maps (a service's `LogFields`) |
| 8 | Facade emit with caller | `logger.log` | `logging.Emit`, `CallerPC` | Keeps `logger.X(msg, fields)` call sites as they are |
| 9 | Log levels | logrus names | `logging.Level*`, `LevelName` | trace, fatal and panic preserved |
| 10 | Syslog and Sentry | `logger/sinks.go` | `logging/sinks` | Separate package so sentry-go is linked only where used |
| 11 | paota logger | `logger.NewPaotaPrinter` | `logging.NewPrinter` | URLs redacted |
| 12 | Request log | `httpmw.RequestLog` | `echoobs.RequestLog` | Configurable account header and slow threshold |
| 13 | Active requests | `httpmw.ActiveRequests` | `echoobs.ActiveRequests` | |
| 14 | Probes | `httpmw` healthz and readyz | `echoobs.Liveness`, `Readiness(checks...)` | Checks injected by the service |
| 15 | Recover logging, Quiet routes, route template | `logger/http.go` | `echoobs.RecoverLog`, `Quiet`, `RouteTemplate` | |
| 16 | Outbound HTTP | `tracing.WrapTransport`, `NewRestyClient` | `httptrace.*` | Idempotent wrap |
| 17 | Goroutine binding | `tracing/goroutine.go` | `gobind` | Inactive until first `Bind` |
| 18 | MySQL | `database/otel.go`, `dsn.go` | `beegosql.Register`, `Ping`, `WithInterpolateParams` | |
| 19 | Redis | `redisotel.InstrumentTracing` | (none) | One line, documented in README |
| 20 | Mongo | `otelmongo.NewMonitor()` | (none) | One line, documented in README |
| 21 | Consumer span and metrics | `consumer/otel.go` | `amqptrace.Wrap[T]` | Generalised; panic recorded and re-raised |
| 22 | Publish counter | `producer` | `amqptrace.StartPublish` | Now also a producer span and header injection |
| 23 | **AMQP propagation** | not present | `amqptrace.Inject` / `Extract` + paota `Signature.Headers` | New |
| 24 | ctx threading | manager and controller changes | pattern only | Service-specific |
| 25 | Build version | workflow `build-args` | pattern only | |
| 26 | Config env | `config.go` | pattern only (README table) | The module never reads env |
