# 04: Shared module architecture

```
github.com/siprtcio/go-observability          go 1.24, OTel v1.39 (works up to v1.48 / Go 1.26)
├── otelsetup/      Init, Config, Shutdown, NewSampler, InstallPropagator, NewResource, Enabled, MarkError, FailSpan
├── logging/        New, Config, NewHandler, Emit, CallerPC, Fanout, Level*, ParseLevel, RedactURL, NewPrinter, TraceFields
│   └── sinks/      NewSyslog, NewSentry
├── echoobs/        RequestLog, ActiveRequests, Liveness, Readiness, Check, RecoverLog, Quiet, SkipProbes, RouteTemplate
├── httptrace/      WrapTransport, Instrument, InstrumentDefaultTransport, NewRestyClient, WrapHTTPClient
├── beegosql/       Register, Ping, WithInterpolateParams
├── amqptrace/      Inject, Extract, StartPublish, Wrap[T], ConsumerConfig
├── gobind/         Bind, Context, SpanContext, Resolve, BindRequest, Transport   (opt-in)
└── integration/    separate module: real RabbitMQ round trip through paota
```

## Dependency graph (inside the module)

```
logging ──► gobind (fallback span lookup)
echoobs ──► logging
httptrace ─► gobind (Instrument only)
amqptrace ─► gobind (Resolve before Inject; BindGoroutine)
otelsetup, beegosql: no internal dependencies
```

## Trace flow across services

```
client ─HTTP traceparent─► taskrouter-api  [server span: otelecho]
                             ├─ TaskMgr.CreateTask          [internal]
                             │   ├─ sql.conn.query ×N        [client: beegosql/otelsql]
                             │   ├─ redis INCR               [client: redisotel]
                             │   └─ mongo insert             [client: otelmongo]
                             ├─ GET contactcenter-api/…      [client: httptrace] ─traceparent─► contactcenter-api [server]
                             └─ publish <queue>               [producer: amqptrace.StartPublish]
                                    │ AMQP header "traceparent" (paota Signature.Headers)
                                    ▼
                           consumer process <task>            [consumer: amqptrace.Wrap]
                                    └─ sql / http / logs with the same trace_id
```

## RabbitMQ propagation: paota change

The fork `siprtcio/paota` (from `samcode4u/paota@66e48fe`, which is upstream v1.1.14 plus one fix) adds:

- `schema.Signature.Headers map[string]string` (JSON `Headers,omitempty`).
- **Publish** (`broker/amqp.prepareMessageBodyAndHeaders`): custom headers are merged into the AMQP table, **never overwriting** paota's own keys (`uuid`, `task_name`, `retry_count`, …; see `schema.IsReservedHeader`). In body mode the serialized copy has reserved keys removed. The caller's Signature is not mutated.
- **Consume:**
  - Header mode: `SignatureFromAmqpHeadersAndBody` copies the non-reserved string headers into `Headers`.
  - Body mode: the body's `Headers` (with reserved keys removed) is used, and wire-only custom headers are added. The body's values win.

The change is backward compatible: old publishers send no headers, and old consumers ignore them. Tagged `v1.1.15` (commit `876c1ac`). Each service adds:

```
replace github.com/surendratiwari3/paota => github.com/siprtcio/paota v1.1.15
```

## Lifecycle

```
main
 ├─ logging.New → slog.SetDefault
 ├─ otelsetup.Init (lazy gRPC; never blocks on the collector)
 ├─ beegosql.Register / redisotel / otelmongo / httptrace.InstrumentDefaultTransport
 ├─ echo middleware + probes, or paota consumers via amqptrace.Wrap
 └─ on SIGTERM: echo.Shutdown → pool.Stop → otelsetup Shutdown (metrics, traces, conn)
```

## Concurrency and safety

- `otelsetup.Init` uses a mutex and a started flag. Shutdown runs through `sync.Once`.
- The `gobind` registry is a `sync.Map` keyed by goroutine ID, with an atomic "active" flag. It costs nothing until the first `Bind`.
- `amqptrace` instruments are created once per `Wrap` and per process (publish counter via `sync.Once`).
- Logging is a standard `slog.Handler`. Cleaning allocates per record but holds no shared mutable state, and the race tests cover concurrent logging.
