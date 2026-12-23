# Copilot instructions — FanOut

This file gives targeted, repository-specific guidance for future Copilot sessions working on FanOut (Go, single-binary HTTP fan-out service).

---

## Build, test, and lint commands

Build (release):

    go build -trimpath -ldflags="-w -s" -o fanout

Run locally (echo mode for development):

    TARGETS=localonly go run fanout.go

Run with production targets:

    TARGETS="https://a.example/,https://b.example/" PORT=8080 go run fanout.go

Run the full test suite (with race detector):

    go test -v -race -cover ./...

Run a single test (exact name):

    go test -run '^TestSendRequest$' -v -race .

Formatting / vet:

    gofmt -w .
    go vet ./...

Security scan (used by CI):

    docker run --rm -v "$(pwd):/src" -w /src ghcr.io/securego/gosec:2.31.0 ./...

Docker (local):

    docker build -t fanout:dev .

CI workflows:

- `.github/workflows/ci.yml`
- `.github/workflows/docker-image.yml`
- `.github/workflows/binary-release.yml`
- `.github/workflows/codeql.yml`
- `.github/workflows/scorecard.yml`

---

## High-level architecture (big picture)

- Single-file production code: `fanout.go` — keep production code in `fanout.go` so `go run fanout.go` continues to work.
- No `init()` or mutable package-level config/metrics globals:
  - `newLogger(levelStr, formatStr, out)` creates a `log/slog` logger (`text` or valid `json`).
  - `loadConfig(getenv, logger)` parses all env vars into a `Config` struct, warning on invalid boolean/enum values (`parseBoolEnv` uses `strconv.ParseBool`).
  - `validateConfig(cfg)` enforces valid `PORT` range (`1`–`65535`), prevents `ENDPOINT_PATH` collisions with `/health`/`/version`/`/metrics`, and requires targets outside echo mode (called in `main()`).
  - `newMetrics(reg)` registers Prometheus collectors via `promauto.With(reg)` so tests can use isolated `prometheus.NewRegistry()` instances.
  - `newServer(cfg, logger, reg, gatherer)` creates the `Server` with a tuned `*http.Transport`, redirect policy, optional concurrency semaphore, and `Handler()` returning a dedicated `*http.ServeMux` with JSON `404` responses listing active endpoints (when `ENDPOINT_PATH != "/"`).
- Endpoints:
  - `ENDPOINT_PATH` (default `/fanout`) — `echoHandler` (when `TARGETS=localonly`, with `X-Request-ID` and Prometheus metrics parity) or `multiplex`.
  - `/health` — simple health check (`200 OK`).
  - `/version` — binary/version metadata.
  - `/metrics` — Prometheus handler (enabled when `METRICS_ENABLED=true`).
- CLI flags (`-h`/`--help`, `-version`/`--version`, `-healthcheck`/`--healthcheck`) are parsed by `handleCLI` at the start of `main()` before logger/config/server initialization; unknown flags or extra positional args exit `2` with usage on `stderr`.
- Graceful shutdown: `main()` uses `signal.NotifyContext` (`SIGINT`, `SIGTERM`) and `http.Server.Shutdown`.

---

## Key repository conventions and gotchas

- Header handling (`sanitizeHeaders`):
  - Deep-copies with `original.Clone()`, deletes RFC hop-by-hop headers and any headers nominated in `Connection`.
  - Logs `WARN` for headers listed in `SENSITIVE_HEADERS` (default `Authorization,Cookie`). Forwards them unless `STRIP_SENSITIVE_HEADERS=true`.
- Target URL handling:
  - `buildTargetURL` forwards incoming query parameters merged with any target query parameters.
  - `redactTargetURL` strips userinfo, query string, and fragment from `Response.Target`, logs, and Prometheus labels.
- Body handling:
  - `readRequestBody` bounds incoming request bodies to `MAX_BODY_SIZE` and closes `r.Body`.
  - `sendRequest` recreates `bytes.NewReader(bodyBytes)` on every attempt and bounds responses to `MAX_RESPONSE_BODY_SIZE` (reading `+1` byte to detect truncation accurately).
  - Mid-stream response body read errors return synthesized status `502` (`http.StatusBadGateway`) with `Error` populated.
- Retry behavior:
  - Controlled via `MAX_RETRIES` (default `3`). Retries all methods on retryable network errors and `5xx` responses with exponential backoff + jitter. Adds `X-Retry-Count` on retries.
- Metrics naming and labels:
  - Keep exact `fanout_*` metric names and label keys.
  - `requestsTotal` and `bodySize` use `cfg.EndpointPath` and `normalizeMethod(r.Method)` to prevent cardinality explosion.
- Concurrency expectations:
  - `multiplex` fans out concurrently and returns responses in deterministic `TARGETS` order via an indexed slice.
  - Optional `MAX_CONCURRENCY` enforces an inbound semaphore returning `503` with `Retry-After: 1` and `X-Request-ID` if cancelled while waiting.
  - `multiplex` does not mutate `r.Header`; `X-Request-ID` is set on the response before semaphore acquisition and added to cloned `baseHeaders`.
  - `Response.Attempts` is populated on all `sendRequest` outcomes (success, read error, request-build error, transport failure, backoff cancellation, and nil-response guard).
- Versioning variables:
  - `Version`, `GitCommit`, and `BuildTime` are populated at build time via `-ldflags`.

---

## Where to look

- Core: `fanout.go`
- Unit tests: `fanout_test.go`, `fanout_additional_test.go`
- Container: `Dockerfile`, `compose.yml`
- CI: `.github/workflows/*`
