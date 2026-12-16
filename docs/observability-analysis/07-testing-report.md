# 07: Testing report

All runs are in Docker (`golang:<version>` images, Linux amd64) against real dependencies:
- MySQL 8 at `127.0.0.1:33061`;
- RabbitMQ 3.13 at `127.0.0.1:5672`.

## Module on Go 1.24.4 (module baseline: OTel v1.39, otelsql v0.41, echo 4.15, beego 2.3.8)

```
## go version
go version go1.24.4 linux/amd64
## gofmt -l
## go mod tidy diff
(no diff)
## go vet ./...
(clean)
## go test -race -cover ./...
ok  	github.com/siprtcio/go-observability/amqptrace	1.044s	coverage: 90.4% of statements   (92.8% after TestMetricsByOutcome, below)
ok  	github.com/siprtcio/go-observability/beegosql	1.202s	coverage: 84.6% of statements
ok  	github.com/siprtcio/go-observability/echoobs	1.060s	coverage: 97.2% of statements
ok  	github.com/siprtcio/go-observability/gobind	1.034s	coverage: 95.8% of statements
ok  	github.com/siprtcio/go-observability/httptrace	1.163s	coverage: 100.0% of statements
ok  	github.com/siprtcio/go-observability/logging	1.248s	coverage: 64.4% of statements
ok  	github.com/siprtcio/go-observability/logging/sinks	1.100s	coverage: 76.4% of statements
ok  	github.com/siprtcio/go-observability/otelsetup	1.453s	coverage: 85.1% of statements
## integration (tag integration, RabbitMQ)
    rabbitmq_test.go:135: trace 9b594071d40d662c6677a7cfd5baaf7f: request 3b8d42bcabd0c309 -> publish bb822c96beee61a2 -> process aa99e2ba0a73c108
--- PASS: TestTraceCrossesRabbitMQ (0.10s)
ok  	github.com/siprtcio/go-observability/integration	1.163s
```

The MySQL tests in `beegosql` ran (`OBS_TEST_MYSQL_DSN` set).

## Module on Go 1.26.0 with taskrouter's versions (OTel v1.48, otelsql v0.44, otelhttp v0.73, echo 4.16.6, beego 2.3.10, sentry 0.44.1, resty 2.17.2)

This run used a copy of the module upgraded with `go get` and `go mod tidy`. It shows that a service on newer versions can consume v0.1.0 unchanged.

```
## go version
go version go1.26.0 linux/amd64
## go vet ./...
(clean)
## go test -race ./...
ok  	github.com/siprtcio/go-observability/amqptrace	1.022s
ok  	github.com/siprtcio/go-observability/beegosql	1.076s
ok  	github.com/siprtcio/go-observability/echoobs	1.050s
ok  	github.com/siprtcio/go-observability/gobind	1.023s
ok  	github.com/siprtcio/go-observability/httptrace	1.125s
ok  	github.com/siprtcio/go-observability/logging	1.153s
ok  	github.com/siprtcio/go-observability/logging/sinks	1.076s
ok  	github.com/siprtcio/go-observability/otelsetup	1.459s
```

## Added after the full run

`TestMetricsByOutcome` (amqptrace) was added after the gap was noticed while writing this report. It passes on Go 1.24.4 under `-race`; amqptrace coverage is 92.8%.

## What the tests cover

| Package | Notable tests |
|---|---|
| otelsetup | bad config rejected; lifecycle with an unreachable collector (`Init` succeeds, second `Init` → `ErrAlreadyInitialized`, shutdown idempotent); resource attributes, including `OTEL_RESOURCE_ATTRIBUTES`; sampler drops orphan client spans; ratio 0 still follows a sampled parent; `MarkError` and `FailSpan` |
| logging | JSON shape and text format; level filter and logrus level names; trace IDs from ctx and from `gobind`; redaction; long values cut; panicking values; reserved-key rename; concurrent logging under `-race`; `Printer` and `RedactURL` |
| logging/sinks | syslog sink receives cleaned lines (UDP listener); Sentry sink only takes errors; both fanned out through `logging.Config.Sinks` |
| echoobs | request log line (with account header) and levels (2xx, 4xx, 5xx, Quiet route); successes at debug with access log off; route template; probes not logged; readiness up and down; recovered panic logged once with stack and trace. The active-requests gauge is in the chain but its value is not asserted |
| httptrace | one client span per call; propagation makes the callee a child of the caller; no parent → no span and no `traceparent`; plain transport when tracing is disabled; error status; resty, `http.Client` and default-transport wrappers |
| gobind | binding visible on the same goroutine only; binding without a span is a no-op; concurrent bound requests never cross-link; `Resolve` prefers ctx; `BindRequest`; transport fallback |
| beegosql | `WithInterpolateParams`; unknown driver fails; **MySQL:** `InsertWithCtx` and `CountWithCtx` produce child spans with placeholders and no argument values; query error recorded; a query without ctx is not traced |
| amqptrace | inject→extract round trip; existing headers kept and nothing injected without a span; publish outside a trace has no span; publish uses a `gobind` span; publish→consume continuity; error and panic recorded; **`TestMetricsByOutcome`**: `messaging.client.sent.messages` (success 2, error 1, including the publish outside a trace) and `messaging.process.messages` (success, error, panic) |
| integration | real RabbitMQ through the patched paota: request → publish → process in one trace; handler ctx carries the consumer span |

## paota fork (`feature/signature-headers`, local commit `876c1ac`)

- Unit tests (`go test -race ./...`, with mocks generated by mockery v2.53.3 as in paota's CI): all 13 packages pass.
- Header tests:
  - `schema/headers_test.go`;
  - `internal/broker/amqp/headers_test.go` (merge never overwrites reserved keys; body mode drops reserved custom headers without mutating the caller's Signature);
  - registrar tests for header and body mode.
- Integration suite against RabbitMQ: PublishAndConsume, ConcurrentProcessing, GracefulShutdown, FailedTaskIsRetriedThenParked, UnregisteredTaskIsParked and **CustomHeadersRoundTrip** pass. The two restart tests are skipped because they need `PAOTA_TEST_RABBITMQ_CONTAINER`.
- `internal/provider` `TestCreateConnectionPool_InvalidConnectionPoolSize` fails **only** when a RabbitMQ is reachable on localhost (it also fails on unmodified upstream). It is environment-sensitive and not caused by this change.

## Defect found by testing

The first `CustomHeadersRoundTrip` run showed paota's reserved key `task_name` leaking into `Signature.Headers` in body mode. Fixed with `schema.CleanHeaders` on publish and consume, and covered by tests.

## Source service (taskrouter, f8df52a)

- 17 packages pass. The 3 `DockerE2E_Scheduler` failures (`date_status_changed cannot be null`) also fail on `main` and are not related.
- The e2e trace tests `TestAPI_E2E_QueuedTaskTrace` and `TestAPI_E2E_CreateTaskTrace` pass.
- Live on DEV (image 1757): trace `cf5c70b1d07b5ce8ef8687cbeb7f1713` runs Aggregator → UMS → taskrouter QueuedTask → `TaskMgr.GetWorkerPendingTasks` → 3 `sql.conn.query` spans.
