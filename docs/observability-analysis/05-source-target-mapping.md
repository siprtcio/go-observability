# 05: Source-to-target mapping

**Targets:**
- `siprtcio/contactcenterservice` (go 1.24.4, OTel v1.39, paota via the `samcode4u` fork replace).
- `siprtcio/msteamservice` (go 1.25, OTel v1.39, paota v1.1.11).

Both are on their `dev` branch.

## Current state of the targets

| | contactcenterservice | msteamservice |
|---|---|---|
| Tracing init | `tracing.Init(ctx, name, addr)`, traces only, sampler 1.0, resource = service.name; API mode only; shutdown only when `TRACE=true` with `log.Fatal` | same init; no shutdown |
| Logs | logrus, **no trace IDs**, 1,722 calls | logrus, `trace_id` from goroutine binding only, 230 calls |
| HTTP middleware | `middleware.Recover` only when `TRACE=true`; no probes | `/health` only |
| Outbound HTTP | 8 `NewRestyClient` (traced), **40 `resty.New()`** (untraced) | 9 traced, 2 untraced |
| MySQL | untraced; 148 `orm.NewOrm()` | untraced; 6 |
| Redis / Mongo | 1 / 2 clients, untraced | 1 / 1, untraced |
| RabbitMQ | paota producer and 13 consumer handlers | paota producer only |
| ctx threading | none (0 `WithCtx`) | none |
| Build version | not stamped | not stamped |
| Dockerfile | golang:1.24.4-alpine | golang:1.25.1-alpine |

## Mapping

| Capability | Module API | contactcenterservice change | msteamservice change |
|---|---|---|---|
| OTel init | `otelsetup.Init` | replace `tracing.Init`; run in API **and** consumer mode | replace `tracing.Init` |
| Shutdown | `Shutdown` | inside `waitForShutdown`, no `log.Fatal` | add signal handling and flush |
| Logs with trace IDs | `logging.New` + `logging.Emit` facade | `logger/` internals replaced; `*Ctx` variants added; call sites unchanged | same |
| paota logs | `logging.NewPrinter` | `paotaLogger.ApplyLogger` | same |
| Request log and probes | `echoobs.*` | add middleware chain, `/healthz`, `/readyz` | same; keep `/health` as an alias |
| Outbound HTTP | `httptrace.NewRestyClient` | 40 `resty.New()` → `httptrace.NewRestyClient()`; existing `tracing.NewRestyClient` → module | 2 + 9 |
| Goroutine fallback | `gobind.BindRequest` | keep (opt-in) until ctx is threaded | keep |
| MySQL | `beegosql.Register` | `database.go` | `database.go` |
| Redis / Mongo | redisotel / otelmongo | one line each | one line each |
| AMQP publish | `amqptrace.StartPublish` | producer helper | producer helper |
| AMQP consume | `amqptrace.Wrap` | 13 handler registrations | n/a |
| paota | fork v1.1.15 | replace `samcode4u` → `siprtcio` | v1.1.11 → fork v1.1.15 (check API diff) |
| ctx on hot paths | `*WithCtx` + `...Ctx` wrappers | 2–3 endpoints by QA p99 (likely `BussinessHoursFlow`, `Configurations/Workspace`, which taskrouter calls) | 2–3 endpoints |
| Build version | `-X main.version` | Dockerfile `ARG VERSION` + workflow `build-args` | same |
| OTel version | module ≥ v1.39 | bump to v1.48 optional | same |

## taskrouter (source) follow-up

- Replace the in-repo `tracing`, `httpmw`, `database/otel.go` and `consumer/otel.go` with module imports. The logger becomes a facade over `logging`.
- Add `amqptrace.StartPublish` to `producer.rmqPublish` and `amqptrace.Wrap` to consumer registration.
- Fix `models.AdjustAssignedTasksCtx` to use `orm.GetDB().ExecContext` so its raw SQL is traced.
