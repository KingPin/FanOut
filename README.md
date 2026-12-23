# FanOut

![Go Version](https://img.shields.io/badge/go-1.26%2B-blue)
![Docker Ready](https://img.shields.io/badge/docker-ready-green)
[![Last Commit](https://img.shields.io/github/last-commit/KingPin/FanOut)](https://github.com/KingPin/FanOut/commits/main)
[![Go Report Card](https://goreportcard.com/badge/github.com/KingPin/FanOut)](https://goreportcard.com/report/github.com/KingPin/FanOut)
[![License](https://img.shields.io/github/license/KingPin/FanOut)](https://github.com/KingPin/FanOut/blob/main/LICENSE)
[![Issues](https://img.shields.io/github/issues/KingPin/FanOut)](https://github.com/KingPin/FanOut/issues)
[![Pull Requests](https://img.shields.io/github/issues-pr/KingPin/FanOut)](https://github.com/KingPin/FanOut/pulls)

A lightweight, single-binary Go HTTP fan-out service that concurrently forwards incoming requests to multiple configured targets and aggregates their responses as JSON.

## Features

- Concurrent per-target request fan-out with a tuned HTTP connection pool (`MaxIdleConnsPerHost: 64`)
- Query-string forwarding (merged with any query parameters already present on each target URL)
- Request correlation via `X-Request-ID` (propagated or generated as UUID v4)
- Retry with exponential backoff and jitter on network errors and `5xx` responses (`X-Retry-Count` header added on retries)
- Hop-by-hop and `Connection`-nominated header stripping (deep-cloned per request)
- Sensitive header detection with `WARN` logging and optional stripping (`STRIP_SENSITIVE_HEADERS=true`)
- Target URL redaction (userinfo, query string, and fragment removed from response payloads, logs, and metrics)
- Separate request and response body size caps (`MAX_BODY_SIZE` and `MAX_RESPONSE_BODY_SIZE`)
- Optional inbound concurrency limit (`MAX_CONCURRENCY`)
- Redirect following disabled by default (`FOLLOW_REDIRECTS=false`)
- Structured logging via Go's `log/slog` (`text` or valid `json`)
- Prometheus metrics at `/metrics` when `METRICS_ENABLED=true`
- Local echo mode (`TARGETS=localonly`) for testing and debugging
- Graceful shutdown on `SIGINT` / `SIGTERM`
- Minimal `FROM scratch` non-root container image with built-in `-healthcheck` and `-version` flags

## Quick Start

### Docker

```bash
docker pull ghcr.io/kingpin/fanout:latest

docker run -p 8080:8080 \
  -e TARGETS="https://api1.example.com,https://api2.example.com" \
  -e MAX_BODY_SIZE="10MB" \
  ghcr.io/kingpin/fanout:latest
```

### Local (Echo Mode)

```bash
TARGETS=localonly go run fanout.go
```

## Configuration

All configuration is read from environment variables at startup.

| Variable | Default | Description |
|----------|---------|-------------|
| `TARGETS` | `""` (required) | Comma-separated absolute `http`/`https` target URLs, or `localonly` for echo mode |
| `PORT` | `8080` | HTTP listen port (`1`–`65535`) |
| `ENDPOINT_PATH` | `/fanout` | Path for the fan-out or echo endpoint (leading `/` added if omitted; cannot be `/health`, `/version`, or `/metrics`) |
| `MAX_BODY_SIZE` | `10MB` | Maximum incoming request body size (human-readable format, must be `> 0`) |
| `MAX_RESPONSE_BODY_SIZE` | `MAX_BODY_SIZE` | Maximum per-target response body size before truncation (must be `> 0`) |
| `REQUEST_TIMEOUT` | `30s` | Global per-request timeout (Go duration, must be `> 0`) |
| `CLIENT_TIMEOUT` | `10s` | Per-target attempt timeout (Go duration, must be `> 0`; clamped to `REQUEST_TIMEOUT`) |
| `MAX_RETRIES` | `3` | Maximum retry attempts for network errors and `5xx` responses (`>= 0`) |
| `MAX_CONCURRENCY` | `0` | Maximum concurrent in-flight fan-out requests (`0` = unlimited) |
| `FOLLOW_REDIRECTS` | `false` | Follow `3xx` redirects returned by downstream targets |
| `METRICS_ENABLED` | `false` | Enable the Prometheus `/metrics` endpoint |
| `SENSITIVE_HEADERS` | `Authorization,Cookie` | Comma-separated header names that trigger a `WARN` log (or stripping) |
| `STRIP_SENSITIVE_HEADERS` | `false` | Strip headers listed in `SENSITIVE_HEADERS` instead of forwarding them |
| `ECHO_MODE_HEADER` | `false` | Add `X-Echo-Mode: active` header in echo mode responses |
| `ECHO_MODE_RESPONSE` | `simple` | Echo response format: `simple` (`202`) or `full` (`200` with headers and body) |
| `LOG_LEVEL` | `info` | Logging level (`debug`, `info`, `warn`, `error`) |
| `LOG_FORMAT` | `text` | Logging format (`text` or `json`) |
| `TZ` | `UTC` | Container timezone |

### Example `.env`

```env
# Core configuration
TARGETS=https://analytics.service,https://audit.service
PORT=8080
ENDPOINT_PATH=/api/v1/fanout

# Limits and timeouts
MAX_BODY_SIZE=10MB
MAX_RESPONSE_BODY_SIZE=2MB
REQUEST_TIMEOUT=15s
CLIENT_TIMEOUT=5s
MAX_RETRIES=2
MAX_CONCURRENCY=100
FOLLOW_REDIRECTS=false

# Security settings
SENSITIVE_HEADERS=Authorization,Cookie,X-API-Key
STRIP_SENSITIVE_HEADERS=false

# Monitoring and logging
METRICS_ENABLED=true
LOG_LEVEL=info
LOG_FORMAT=json
```

> **Note:** Boolean environment variables accept standard Go `strconv.ParseBool` literals (`true`/`false`, `1`/`0`, `t`/`f`) case-insensitively and log a `WARN` before defaulting to `false` on invalid values. Invalid `LOG_LEVEL`, `LOG_FORMAT`, and `ECHO_MODE_RESPONSE` values also log a `WARN` and fall back to their defaults.
>
> **Note:** To use echo mode instead of remote targets, set `TARGETS=localonly` (do not define `TARGETS` twice).

## API Endpoints

### Fan-out Endpoint (`ENDPOINT_PATH`, default `/fanout`)

Forwards the request method, headers (minus hop-by-hop headers), query parameters, and body concurrently to all configured targets. Results are returned in deterministic order matching `TARGETS`. When `MAX_CONCURRENCY` is saturated, returns `503 Service Unavailable` with `Retry-After: 1` and `X-Request-ID`.

```bash
curl -X POST "http://localhost:8080/fanout?source=app" \
  -H "Content-Type: application/json" \
  -d '{"event":"signup"}'
```

Response (`200 OK`):

```json
[
  {
    "target": "https://api1.example.com/hook",
    "status": 200,
    "body": "{\"ok\":true}",
    "latency_seconds": 0.142,
    "attempts": 1
  },
  {
    "target": "https://api2.example.com/hook",
    "status": 503,
    "error": "Request failed after 4 attempts: ...",
    "latency_seconds": 1.803,
    "attempts": 4
  }
]
```

Fields on each target result:
- `target`: Target URL with userinfo, query string, and fragment redacted.
- `status`: Downstream HTTP status code, or synthesized status (`502` on mid-stream response read error, `503` on transport failure, `504` on timeout/cancellation during backoff, `500` on request creation error).
- `body`: Response body string (omitted if empty).
- `error`: Error message when the target call failed (omitted on success).
- `latency_seconds`: Total elapsed seconds for that target, including retries.
- `attempts`: Total attempts made, including the initial request (omitted when 0).
- `truncated`: `true` if the target response exceeded `MAX_RESPONSE_BODY_SIZE` (omitted when `false`).

> **Retry Idempotency Caveat:** When `MAX_RETRIES > 0`, FanOut retries **all** HTTP methods (including `POST`, `PATCH`, and `DELETE`) on `5xx` responses and retryable network/timeout errors. If downstream endpoints are not idempotent, set `MAX_RETRIES=0` or ensure targets deduplicate via `X-Request-ID`.

### Echo Mode (`TARGETS=localonly`)

- `ECHO_MODE_RESPONSE=simple` (default): returns `202 Accepted` with `{"status":"echoed"}`.
- `ECHO_MODE_RESPONSE=full`: returns `200 OK` with `{"headers":{...},"body":"..."}`.
- `ECHO_MODE_HEADER=true`: sets `X-Echo-Mode: active`.
- Propagates or generates `X-Request-ID` and records Prometheus metrics (`fanout_requests_total`, `fanout_active_requests`, `fanout_request_body_size_bytes`) when `METRICS_ENABLED=true`.

### Unknown Routes (`404 Not Found`)

When `ENDPOINT_PATH` is not `/`, unmatched paths (including `/`) return `404 Not Found` with `Content-Type: application/json` and the list of active endpoints:

```json
{
  "error": "Not found",
  "endpoints": ["/fanout", "/health", "/version"]
}
```

### Health Check (`GET /health`)

Returns `200 OK` with `{"status":"healthy"}`.

### Version (`GET /version`)

Returns `200 OK` with `{"version":"...","git_commit":"...","build_time":"..."}`.

### Prometheus Metrics (`GET /metrics`)

Enabled when `METRICS_ENABLED=true`.

| Metric | Type | Labels | Description |
|--------|------|--------|-------------|
| `fanout_requests_total` | Counter | `path`, `method` | Total processed requests (`path` is `ENDPOINT_PATH`; unknown methods normalized to `OTHER`) |
| `fanout_target_requests_total` | Counter | `target`, `status` | Requests sent to targets (`target` URL is redacted) |
| `fanout_request_duration_seconds` | Histogram | `target` | Per-target request latency distribution in seconds |
| `fanout_active_requests` | Gauge | — | Requests currently being processed |
| `fanout_request_body_size_bytes` | Histogram | `path` | Incoming request body sizes in bytes |
| `fanout_retries_total` | Counter | `target`, `status` | Retry attempts by target and reason (`network_error`, `server_error`) |
| `fanout_retry_success_total` | Counter | `target`, `attempts` | Successful requests that required at least one retry |

## CLI Flags

Flags accept either single-dash (`-flag`) or double-dash (`--flag`) syntax. Unknown flags or unexpected positional arguments print usage to `stderr` and exit `2`.

- `-h`, `--help`: Print usage summary and exit `0`.
- `-version`, `--version`: Print build version, commit, and build time and exit `0`.
- `-healthcheck`, `--healthcheck`: Probe `http://127.0.0.1:$PORT/health` and exit `0` if HTTP `200`, else `1`.

## Docker Deployment

See [compose.yml](./compose.yml) for a full deployment configuration.

```bash
docker compose up -d
docker compose logs -f
```

### Build Arguments

```bash
docker build \
  --build-arg VERSION=1.3.0 \
  --build-arg GIT_COMMIT=$(git rev-parse --short HEAD) \
  --build-arg BUILD_TIME=$(date -u +%Y-%m-%dT%H:%M:%SZ) \
  -t fanout:custom .
```

### Runtime Details

- Non-root execution (`fanout:fanout`, UID/GID `1000`)
- Minimal `FROM scratch` image with CA certificates and timezone data
- Built-in `HEALTHCHECK` using `/fanout -healthcheck`
- Multi-arch images (`linux/amd64`, `linux/arm64`, `linux/arm/v7`)

## Development

### Prerequisites

- Go 1.26+
- Docker (for container builds and `gosec`)

### Commands

```bash
# Format, vet, and test with race detector
gofmt -l .
go vet ./...
go test -v -race -cover ./...

# Build binary
go build -trimpath -ldflags="-w -s" -o fanout

# Security scan
docker run --rm -v "$(pwd):/src" -w /src ghcr.io/securego/gosec:2.31.0 ./...

# Build container image
docker build -t fanout:dev .
```

## Security

- **Sensitive headers are forwarded by default** unless `STRIP_SENSITIVE_HEADERS=true` is set. When forwarded (or stripped), FanOut emits a `WARN` log with the header name (not its value).
- Target URL userinfo, query strings, and fragments are redacted from JSON responses, logs, and Prometheus labels.
- Redirects are not followed by default (`FOLLOW_REDIRECTS=false`).
- Inbound request bodies and downstream response bodies are bounded by `MAX_BODY_SIZE` and `MAX_RESPONSE_BODY_SIZE`.
- See [SECURITY.md](./SECURITY.md) for reporting vulnerabilities.

## Contributing

1. Fork the repository
2. Create a feature branch (`git checkout -b feature/improvement`)
3. Commit your changes
4. Push to the branch and open a Pull Request

## License

[MIT License](./LICENSE)
