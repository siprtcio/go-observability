# 03: Reusable components

What was judged reusable, what stays in each service, and why.

## Extracted

| Component | Why it is reusable | Domain coupling removed |
|---|---|---|
| OTel bootstrap (`otelsetup`) | Identical need in every service; today each has its own trace-only `tracing.Init` with a hard-coded 1.0 sampler | taskrouter `config.Config` became `otelsetup.Config` |
| Sampler | The orphan-client-span rule matters for every service that polls the DB or Redis in the background | none |
| Logging handler and cleaning | All three services log through a `logger.X(msg, LogFields)` facade over logrus; only the backend changes | `LogFields` type is the service's; cleaning walks any named `map[string]T` by reflection |
| Echo middleware | All three are echo v4 APIs | account header made configurable (`X-Auth-ID` in taskrouter) |
| HTTP client tracing | contactcenterservice has 40 untraced `resty.New()` and msteamservice 2 | none |
| beego otelsql registration | All three use beego ORM on MySQL | alias, driver and pool options passed through |
| AMQP propagation and consumer telemetry | All three use paota | header map access passed in as `headersOf func(T) map[string]string`, so no paota import |
| Goroutine binding | contactcenterservice and msteamservice already depend on it for trace IDs in logs | Kept, opt-in |

## Not extracted (stays per service)

| Item | Reason |
|---|---|
| `logger.X(msg, LogFields)` facade | 1,722 call sites in contactcenterservice and 230 in msteamservice. The API must stay identical, and its package path differs per repo. The facade is about 60 lines over `logging.Emit` |
| Config loading (`OTEL_*` env) | Each service has its own config struct and validation |
| Redis and Mongo instrumentation | One call each. A wrapper would only add a dependency on go-redis and mongo-driver versions |
| ctx threading of managers and models | Business code |
| Readiness checks | Each service knows its own dependencies |
| e2e trace-tree tests | Assert service-specific span trees |

## Design rules applied

1. No business types or names in the module.
2. The module never reads environment variables.
3. The main module does not import paota (avoids forcing a `replace` on consumers). paota is used only in `integration/`, a separate module.
4. Telemetry errors never fail a request. `Init` errors are returned to `main`, which may continue untraced.
5. One provider per process.
6. Log keys are unchanged from logrus output, so existing SigNoz pipelines keep working.
