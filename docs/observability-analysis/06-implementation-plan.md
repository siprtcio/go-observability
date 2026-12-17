# 06: Implementation plan

## Status

| Stage | Status |
|---|---|
| A: source inventory | done ([01](01-git-diff-analysis.md), [02](02-observability-change-inventory.md)) |
| B: reusable components | done ([03](03-reusable-components.md)) |
| C: source-to-target mapping | done ([05](05-source-target-mapping.md)) |
| D: architecture | approved ([04](04-shared-module-architecture.md)) |
| E: module and paota fork | **done**: `go-observability` v0.1.0 and `siprtcio/paota` v1.1.15 published |
| F: integrate into services | pending |
| G: validation | module and paota done ([07](07-testing-report.md)); services pending |
| H: final report | [08](08-final-summary.md), updated as F and G finish |

## Stage E: publish (done)

1. **Done:** Create the public repo `siprtcio/go-observability`, push `main`, tag `v0.1.0`.
2. **Done:** Fork `samcode4u/paota` as `siprtcio/paota`, push branch `feature/signature-headers` (commit "Carry custom headers on Signature"), tag `v1.1.15`.
3. **Done:** Switch `integration/go.mod` from the local `replace … => ../../paota` to `github.com/siprtcio/paota v1.1.15` and re-run the integration test.

## Stage F: per-service integration

Order: **msteamservice → contactcenterservice → taskrouter**. Each gets a branch `feature/observability` from `origin/dev` and a PR to `dev`.

Per service:

1. **Deps:** `go get github.com/siprtcio/go-observability@v0.1.0`; add the paota replace to the fork; `go mod tidy`.
2. **Logger:** keep the package and its `X(msg, LogFields)` API; replace the logrus internals with `logging.New` + `logging.Emit`; add `XCtx(ctx, …)` variants and `Version`; route paota logs through `logging.NewPrinter`.
3. **main.go:**
   - Run `otelsetup.Init` in every mode.
   - Middleware order: RequestID → otelecho (`SkipProbes`) → `gobind.BindRequest` → `ActiveRequests` → `RequestLog` → Recover (`RecoverLog`).
   - Add `/healthz` and `/readyz` with MySQL, Redis and Mongo checks.
   - Shutdown order: echo, then paota, then telemetry.
4. **Config:** `OTEL_SERVICE_NAME`, `OTEL_TRACES_SAMPLER_ARG`, `OTEL_METRICS_ENABLED`, `HTTP_ACCESS_LOG` (taskrouter defaults).
5. **Instrumentation:**
   - `beegosql.Register`;
   - `redisotel.InstrumentTracing`;
   - `otelmongo.NewMonitor()`;
   - `resty.New()` → `httptrace.NewRestyClient()`;
   - producer → `amqptrace.StartPublish`;
   - consumers → `amqptrace.Wrap`.
6. **ctx:** 2–3 hot endpoints end to end with `*WithCtx` and `...Ctx` wrappers that keep the old signatures.
7. **Build:** Dockerfile `ARG VERSION` → `-ldflags "-X main.version=${VERSION}"`; workflow `build-args: VERSION=<build number>`.
8. **Remove** the in-repo `tracing` package once nothing imports it.

## Stage G: validation per service

- `go build`, `go vet`, `go test -race ./...`, with failures compared to `origin/dev` (pre-existing failures noted, not fixed here).
- A new e2e trace test with a shared span recorder and MySQL in docker: request → manager span → SQL spans; publish → consume in the same trace.
- After a DEV deploy: query QA SigNoz ClickHouse read-only for one trace across taskrouter → contactcenter-api with SQL children and a publish → process link; `service.version` equal to the build number; `trace_id` on log lines.

## Hand-offs (not committed by the agent)

- Gitops values (`dev-apistack` env vars, probes) are handed to the user as a diff.
- `qa-apistack` stays unchanged until the user says otherwise.

## Rollback

Each service PR is self-contained. Reverting it restores logrus and the old `tracing.Init`. The paota fork is wire compatible both ways, so mixed old and new publishers and consumers interoperate.
