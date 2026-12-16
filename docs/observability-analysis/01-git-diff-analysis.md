# 01: Git diff analysis (taskrouter)

**Source:** `siprtcio/taskrouter`, branch `feature/observability-tracing` (PR #453), head `f8df52a`.
**Compared with:** `origin/dev`, merge base `493ab98`. `origin/dev` has since moved to `dc78500`. Those later commits are not observability changes and are not part of this analysis.

```
git diff --stat origin/dev...feature/observability-tracing
49 files changed, 2338 insertions(+), 878 deletions(-)
```

## Commits on the branch since dev

| Commit | What |
|---|---|
| (series up to the merge) | slog logger with trace fields; OTLP traces and metrics; sampler; MySQL, Redis and Mongo instrumentation; request log and probes; consumer and producer telemetry; graceful flush |
| `04973c9` | merge of `origin/dev` (logger kept "ours") |
| `f8df52a` | CreateTask traced end to end (ctx through the manager, ORM `*WithCtx`, Redis, Mongo); `logger.Version` and Docker `VERSION` build arg |

## Files by area

| Area | Files | Change |
|---|---|---|
| OTel bootstrap | `tracing/tracing.go` (+165/−), `tracing/tracing_test.go` | `Init(ctx, Options)` with OTLP gRPC traces **and metrics**, a resource with service, version, environment and host, `NewSampler`, `InstallPropagator`, `Enabled`, flush on shutdown |
| Outbound HTTP | `tracing/http.go`, `tracing/transport.go`, `tracing/transport_test.go` | `WrapTransport` creates client spans only under a parent, `NewRestyClient`, `InstrumentDefaultTransport` |
| Logging | `logger/logger.go` (+416/−), `logger/clean.go`, `logger/sinks.go`, `logger/http.go`; removed `logger/handler.go`, `logger/http_test.go`, `logger/logger_trace_test.go` | logrus → `log/slog`; trace handler; redaction and size caps; syslog and Sentry sinks; paota printer; `Version` |
| HTTP middleware | `httpmw/httpmw.go`, `httpmw/httpmw_test.go` | request log, active-requests gauge, `/healthz`, `/readyz` |
| MySQL | `database/otel.go`, `database/dsn.go`, `database/dsn_test.go`, `database/database.go` | otelsql driver registered with beego through `AddAliasWthDB`, pool metrics, `interpolateParams`, `Ping` |
| Redis / Mongo | `cache/rediscache.go`, `mongoDatabase/*.go` (6 files) | `redisotel.InstrumentTracing`, `otelmongo.NewMonitor()` |
| RabbitMQ | `consumer/otel.go`, `consumer/otel_test.go`, `consumer/consumerservice.go`, `producer/producerservice.go` | consumer span and metrics per task, publish counter. **No context propagation** (paota had no headers) |
| Wiring | `main.go` (+117/−), `config/config.go`, `config/validate_test.go` | telemetry init, middleware order, `OTEL_*` and `HTTP_ACCESS_LOG` config, graceful shutdown |
| Error marking | `controller/otel.go`, `manager/otel.go` | `markSpanError`, `failSpan` |
| ctx threading | `controller/tasks.go`, `manager/tasks.go`, `manager/workspaces.go`, `manager/taskchannel.go`, `manager/workflow.go`, `manager/directslot.go`, `models/workerchannel.go`, `utility/taskLogs.go`, `mongoDatabase/taskLogs.go` | QueuedTask, TeamsQueuedTask and CreateTask on `*WithCtx`, with `...Ctx` variants that keep the old signatures |
| Build | `.github/workflows/main.yml` | `build-args: VERSION=<build number>` |
| Deps | `go.mod`, `go.sum` | OTel v1.48, otelsql, redisotel, otelmongo, otelecho |
| Tests and docs | `observability_e2e_test.go`, `docs/architecture-assessment.md` | e2e trace-tree tests (shared span recorder), assessment |

## Observations that shaped the extraction

1. **Logger, tracing, middleware and DB code are domain-free.** They mention only taskrouter's config struct and its logger's `LogFields`, so they extract cleanly once config comes in as plain structs.
2. **The consumer telemetry assumes taskrouter's task map** (`instrumentTasks(map[string]interface{})`). Generalised as a typed `Wrap[T]`.
3. **RabbitMQ never carried trace context.** `paota.schema.Signature` had no header field, so publish and consume were separate traces. This needs a paota change, not just a library.
4. **beego `RawWithCtx` ignores its ctx** (v2.3.8 and v2.3.10), so the raw SQL in `models.AdjustAssignedTasksCtx` is not traced. Documented in `beegosql`; fixed per service with `orm.GetDB().ExecContext`.
5. **The goroutine binding from dev** (`tracing/goroutine.go`) was kept in the branch for log lines that have no ctx. It is extracted as the opt-in `gobind`.
6. **OTel global delegation:** tracers obtained before the first `SetTracerProvider` stay bound to it. Tests must share one recorder per process. The module's tests do the same.
