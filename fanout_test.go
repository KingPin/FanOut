package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

func envMap(m map[string]string) func(string) string {
	return func(k string) string {
		return m[k]
	}
}

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("url.Parse(%q) failed: %v", raw, err)
	}
	return u
}

func newTestServer(t *testing.T, env map[string]string) (*Server, *bytes.Buffer, *prometheus.Registry) {
	t.Helper()
	var buf bytes.Buffer
	logger := newLogger(env["LOG_LEVEL"], "json", &buf)
	cfg := loadConfig(envMap(env), logger)
	reg := prometheus.NewRegistry()
	srv := newServer(cfg, logger, reg, reg)
	return srv, &buf, reg
}

func TestNewLogger(t *testing.T) {
	t.Run("json format produces valid json", func(t *testing.T) {
		var buf bytes.Buffer
		logger := newLogger("info", "json", &buf)
		logger.Debug("hidden debug")
		logger.Info("visible info", "key", "value")

		lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
		if len(lines) != 1 {
			t.Fatalf("expected 1 log line, got %d: %q", len(lines), buf.String())
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(lines[0]), &entry); err != nil {
			t.Fatalf("log output is not valid JSON: %v (line=%q)", err, lines[0])
		}
		if entry["level"] != "INFO" || entry["msg"] != "visible info" || entry["key"] != "value" {
			t.Errorf("unexpected JSON log entry: %+v", entry)
		}
	})

	t.Run("text format and level filtering", func(t *testing.T) {
		tests := []struct {
			level      string
			logFn      func(*slog.Logger)
			shouldShow bool
		}{
			{"debug", func(l *slog.Logger) { l.Debug("d") }, true},
			{"info", func(l *slog.Logger) { l.Debug("d") }, false},
			{"info", func(l *slog.Logger) { l.Info("i") }, true},
			{"warn", func(l *slog.Logger) { l.Info("i") }, false},
			{"warn", func(l *slog.Logger) { l.Warn("w") }, true},
			{"error", func(l *slog.Logger) { l.Warn("w") }, false},
			{"error", func(l *slog.Logger) { l.Error("e") }, true},
			{"unknown", func(l *slog.Logger) { l.Debug("d") }, false},
			{"unknown", func(l *slog.Logger) { l.Info("i") }, true},
		}

		for _, tc := range tests {
			var buf bytes.Buffer
			logger := newLogger(tc.level, "text", &buf)
			tc.logFn(logger)
			got := buf.Len() > 0
			if got != tc.shouldShow {
				t.Errorf("level=%q: got output=%v, want %v (buf=%q)", tc.level, got, tc.shouldShow, buf.String())
			}
		}
	})
}

func TestLoadConfig(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		var buf bytes.Buffer
		cfg := loadConfig(envMap(nil), newLogger("info", "json", &buf))
		if cfg.Port != "8080" {
			t.Errorf("Port = %q, want 8080", cfg.Port)
		}
		if cfg.EndpointPath != "/fanout" {
			t.Errorf("EndpointPath = %q, want /fanout", cfg.EndpointPath)
		}
		if cfg.MaxBodySize != defaultMaxBodySize || cfg.MaxResponseBodySize != defaultMaxBodySize {
			t.Errorf("body sizes = (%d, %d), want %d", cfg.MaxBodySize, cfg.MaxResponseBodySize, defaultMaxBodySize)
		}
		if cfg.RequestTimeout != 30*time.Second || cfg.ClientTimeout != 10*time.Second {
			t.Errorf("timeouts = (%s, %s), want (30s, 10s)", cfg.RequestTimeout, cfg.ClientTimeout)
		}
		if cfg.MaxRetries != 3 || cfg.MaxConcurrency != 0 {
			t.Errorf("retries/concurrency = (%d, %d), want (3, 0)", cfg.MaxRetries, cfg.MaxConcurrency)
		}
		if cfg.EchoMode || cfg.EchoModeHeader || cfg.EchoModeResponse != "simple" {
			t.Errorf("unexpected echo defaults: %+v", cfg)
		}
		if cfg.StripSensitiveHeaders || cfg.FollowRedirects || cfg.MetricsEnabled {
			t.Errorf("expected boolean flags false by default")
		}
		if !cfg.SensitiveHeaders["Authorization"] || !cfg.SensitiveHeaders["Cookie"] {
			t.Errorf("unexpected default SensitiveHeaders: %+v", cfg.SensitiveHeaders)
		}
		if cfg.LogLevel != "info" || cfg.LogFormat != "text" {
			t.Errorf("log config = (%q, %q), want (info, text)", cfg.LogLevel, cfg.LogFormat)
		}
		if buf.Len() != 0 {
			t.Errorf("expected no warnings for defaults, got: %s", buf.String())
		}
	})

	t.Run("valid overrides and target filtering", func(t *testing.T) {
		var buf bytes.Buffer
		cfg := loadConfig(envMap(map[string]string{
			"PORT":                    "9090",
			"TARGETS":                 " https://a.example , ftp://bad.example , , not-a-url , http://b.example/path?k=v ",
			"ENDPOINT_PATH":           "api/fanout",
			"MAX_BODY_SIZE":           "2MB",
			"MAX_RESPONSE_BODY_SIZE":  "512KB",
			"REQUEST_TIMEOUT":         "5s",
			"CLIENT_TIMEOUT":          "20s", // should clamp to REQUEST_TIMEOUT
			"MAX_RETRIES":             "5",
			"MAX_CONCURRENCY":         "16",
			"METRICS_ENABLED":         "true",
			"SENSITIVE_HEADERS":       "x-api-key, authorization",
			"STRIP_SENSITIVE_HEADERS": "TRUE",
			"FOLLOW_REDIRECTS":        "True",
			"ECHO_MODE_HEADER":        "true",
			"ECHO_MODE_RESPONSE":      "FULL",
			"LOG_LEVEL":               "DEBUG",
			"LOG_FORMAT":              "JSON",
		}), newLogger("warn", "json", &buf))

		if cfg.Port != "9090" {
			t.Errorf("Port = %q", cfg.Port)
		}
		if cfg.EndpointPath != "/api/fanout" {
			t.Errorf("EndpointPath = %q, want /api/fanout", cfg.EndpointPath)
		}
		if len(cfg.Targets) != 2 {
			t.Fatalf("len(Targets) = %d, want 2 (%v)", len(cfg.Targets), cfg.Targets)
		}
		if cfg.ClientTimeout != 5*time.Second {
			t.Errorf("ClientTimeout = %s, want clamped 5s", cfg.ClientTimeout)
		}
		if cfg.MaxBodySize >= defaultMaxBodySize || cfg.MaxResponseBodySize >= cfg.MaxBodySize {
			t.Errorf("unexpected sizes: body=%d resp=%d", cfg.MaxBodySize, cfg.MaxResponseBodySize)
		}
		if cfg.MaxRetries != 5 || cfg.MaxConcurrency != 16 {
			t.Errorf("retries=%d concurrency=%d", cfg.MaxRetries, cfg.MaxConcurrency)
		}
		if !cfg.MetricsEnabled || !cfg.StripSensitiveHeaders || !cfg.FollowRedirects || !cfg.EchoModeHeader {
			t.Errorf("expected boolean overrides to be true")
		}
		if cfg.EchoModeResponse != "full" || cfg.LogLevel != "debug" || cfg.LogFormat != "json" {
			t.Errorf("unexpected strings: echo=%q level=%q format=%q", cfg.EchoModeResponse, cfg.LogLevel, cfg.LogFormat)
		}
		if !cfg.SensitiveHeaders["X-Api-Key"] || !cfg.SensitiveHeaders["Authorization"] || cfg.SensitiveHeaders["Cookie"] {
			t.Errorf("unexpected SensitiveHeaders: %+v", cfg.SensitiveHeaders)
		}
		if !strings.Contains(buf.String(), "Skipping invalid target URL") || !strings.Contains(buf.String(), "clamping") {
			t.Errorf("expected warnings in log buffer, got: %s", buf.String())
		}
	})

	t.Run("invalid values fall back to defaults", func(t *testing.T) {
		var buf bytes.Buffer
		cfg := loadConfig(envMap(map[string]string{
			"TARGETS":                "localonly",
			"MAX_BODY_SIZE":          "not-a-size",
			"MAX_RESPONSE_BODY_SIZE": "0",
			"REQUEST_TIMEOUT":        "0s",
			"CLIENT_TIMEOUT":         "-5s",
			"MAX_RETRIES":            "-1",
			"MAX_CONCURRENCY":        "abc",
			"LOG_LEVEL":              "bogus",
			"LOG_FORMAT":             "xml",
			"ECHO_MODE_RESPONSE":     "verbose",
			"METRICS_ENABLED":        "yes",
		}), newLogger("warn", "json", &buf))

		if !cfg.EchoMode || len(cfg.Targets) != 0 {
			t.Errorf("expected echo mode with 0 targets")
		}
		if cfg.MaxBodySize != defaultMaxBodySize || cfg.MaxResponseBodySize != defaultMaxBodySize {
			t.Errorf("expected default body sizes, got %d / %d", cfg.MaxBodySize, cfg.MaxResponseBodySize)
		}
		if cfg.RequestTimeout != defaultRequestTimeout || cfg.ClientTimeout != defaultClientTimeout {
			t.Errorf("expected default timeouts, got %s / %s", cfg.RequestTimeout, cfg.ClientTimeout)
		}
		if cfg.MaxRetries != defaultMaxRetries || cfg.MaxConcurrency != 0 {
			t.Errorf("expected default retries/concurrency, got %d / %d", cfg.MaxRetries, cfg.MaxConcurrency)
		}
		if cfg.LogLevel != "info" || cfg.LogFormat != "text" {
			t.Errorf("expected default log level/format, got %q / %q", cfg.LogLevel, cfg.LogFormat)
		}
		if cfg.EchoModeResponse != "simple" {
			t.Errorf("expected default EchoModeResponse simple, got %q", cfg.EchoModeResponse)
		}
		if cfg.MetricsEnabled {
			t.Errorf("expected invalid METRICS_ENABLED to fall back to false")
		}
		logs := buf.String()
		for _, want := range []string{"LOG_LEVEL", "LOG_FORMAT", "ECHO_MODE_RESPONSE", "METRICS_ENABLED"} {
			if !strings.Contains(logs, want) {
				t.Errorf("expected warning for %s in logs, got: %s", want, logs)
			}
		}
	})

	t.Run("numeric boolean env vars", func(t *testing.T) {
		var buf bytes.Buffer
		cfg := loadConfig(envMap(map[string]string{
			"TARGETS":          "localonly",
			"METRICS_ENABLED":  "1",
			"FOLLOW_REDIRECTS": "0",
		}), newLogger("warn", "json", &buf))
		if !cfg.MetricsEnabled {
			t.Errorf("expected METRICS_ENABLED=1 to parse true")
		}
		if cfg.FollowRedirects {
			t.Errorf("expected FOLLOW_REDIRECTS=0 to parse false")
		}
		if buf.Len() != 0 {
			t.Errorf("expected no warnings for 1/0 bool values, got: %s", buf.String())
		}
	})

	t.Run("overflow byte size falls back", func(t *testing.T) {
		var buf bytes.Buffer
		size := parseByteSize("999999999999999999999B", defaultMaxBodySize, "MAX_BODY_SIZE", newLogger("warn", "json", &buf))
		if size != defaultMaxBodySize {
			t.Errorf("expected fallback %d, got %d", defaultMaxBodySize, size)
		}
		size = parseByteSize("10000000000000000000B", defaultMaxBodySize, "MAX_BODY_SIZE", newLogger("warn", "json", &buf))
		if size != defaultMaxBodySize {
			t.Errorf("expected overflow fallback %d, got %d", defaultMaxBodySize, size)
		}
		size = parseByteSize("9223372036854775807B", defaultMaxBodySize, "MAX_BODY_SIZE", newLogger("warn", "json", &buf))
		if size != defaultMaxBodySize {
			t.Errorf("expected MaxInt64 fallback %d, got %d", defaultMaxBodySize, size)
		}
	})
}

func TestValidateConfig(t *testing.T) {
	tests := []struct {
		name    string
		cfg     Config
		wantErr string
	}{
		{
			name: "valid multiplex",
			cfg: Config{
				Port:         "8080",
				EndpointPath: "/fanout",
				Targets:      []*url.URL{mustParseURL(t, "https://example.com")},
			},
		},
		{
			name: "valid echo mode",
			cfg: Config{
				Port:         "8080",
				EndpointPath: "/fanout",
				EchoMode:     true,
			},
		},
		{
			name: "valid root endpoint",
			cfg: Config{
				Port:         "8080",
				EndpointPath: "/",
				EchoMode:     true,
			},
		},
		{
			name: "missing targets",
			cfg: Config{
				Port:         "8080",
				EndpointPath: "/fanout",
			},
			wantErr: "no valid target URLs",
		},
		{
			name: "non-numeric port",
			cfg: Config{
				Port:         "abc",
				EndpointPath: "/fanout",
				EchoMode:     true,
			},
			wantErr: "invalid PORT",
		},
		{
			name: "zero port",
			cfg: Config{
				Port:         "0",
				EndpointPath: "/fanout",
				EchoMode:     true,
			},
			wantErr: "invalid PORT",
		},
		{
			name: "port out of range",
			cfg: Config{
				Port:         "70000",
				EndpointPath: "/fanout",
				EchoMode:     true,
			},
			wantErr: "invalid PORT",
		},
		{
			name: "reserved /health",
			cfg: Config{
				Port:         "8080",
				EndpointPath: "/health",
				EchoMode:     true,
			},
			wantErr: "conflicts with reserved endpoint",
		},
		{
			name: "reserved /version",
			cfg: Config{
				Port:         "8080",
				EndpointPath: "/version",
				EchoMode:     true,
			},
			wantErr: "conflicts with reserved endpoint",
		},
		{
			name: "reserved /metrics",
			cfg: Config{
				Port:         "8080",
				EndpointPath: "/metrics",
				EchoMode:     true,
			},
			wantErr: "conflicts with reserved endpoint",
		},
		{
			name: "reserved /health/",
			cfg: Config{
				Port:         "8080",
				EndpointPath: "/health/",
				EchoMode:     true,
			},
			wantErr: "conflicts with reserved endpoint",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateConfig(tc.cfg)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got err=%v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestHandleCLI(t *testing.T) {
	t.Run("no args returns unhandled", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		handled, code := handleCLI(nil, &out, &errBuf, func() int { return 0 })
		if handled || code != 0 || out.Len() != 0 || errBuf.Len() != 0 {
			t.Errorf("got handled=%v code=%d out=%q err=%q", handled, code, out.String(), errBuf.String())
		}
	})

	for _, arg := range []string{"-version", "--version"} {
		t.Run(arg, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			handled, code := handleCLI([]string{arg}, &out, &errBuf, func() int { return 0 })
			if !handled || code != 0 || !strings.Contains(out.String(), "FanOut ") || errBuf.Len() != 0 {
				t.Errorf("got handled=%v code=%d out=%q err=%q", handled, code, out.String(), errBuf.String())
			}
		})
	}

	for _, arg := range []string{"-h", "--help"} {
		t.Run(arg, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			handled, code := handleCLI([]string{arg}, &out, &errBuf, func() int { return 0 })
			if !handled || code != 0 || !strings.Contains(out.String(), "Usage: fanout") || errBuf.Len() != 0 {
				t.Errorf("got handled=%v code=%d out=%q err=%q", handled, code, out.String(), errBuf.String())
			}
		})
	}

	t.Run("healthcheck exit codes", func(t *testing.T) {
		for _, want := range []int{0, 1} {
			var out, errBuf bytes.Buffer
			handled, code := handleCLI([]string{"-healthcheck"}, &out, &errBuf, func() int { return want })
			if !handled || code != want {
				t.Errorf("want=%d: got handled=%v code=%d", want, handled, code)
			}
		}
	})

	t.Run("unknown flag exits 2 with usage on stderr", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		handled, code := handleCLI([]string{"--bogus"}, &out, &errBuf, func() int { return 0 })
		if !handled || code != 2 || out.Len() != 0 || !strings.Contains(errBuf.String(), "Usage: fanout") {
			t.Errorf("got handled=%v code=%d out=%q err=%q", handled, code, out.String(), errBuf.String())
		}
	})

	t.Run("unexpected positional arg exits 2 with usage on stderr", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		handled, code := handleCLI([]string{"extra"}, &out, &errBuf, func() int { return 0 })
		if !handled || code != 2 || out.Len() != 0 || !strings.Contains(errBuf.String(), "unexpected arguments") || !strings.Contains(errBuf.String(), "Usage: fanout") {
			t.Errorf("got handled=%v code=%d out=%q err=%q", handled, code, out.String(), errBuf.String())
		}
	})
}

func TestNotFoundHandler(t *testing.T) {
	t.Run("metrics disabled omits /metrics", func(t *testing.T) {
		srv, _, _ := newTestServer(t, map[string]string{"TARGETS": "localonly"})
		h := srv.Handler()

		for _, path := range []string{"/", "/unknown"} {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
			if w.Code != http.StatusNotFound {
				t.Errorf("path=%q status=%d, want 404", path, w.Code)
			}
			if ct := w.Header().Get("Content-Type"); ct != "application/json" {
				t.Errorf("path=%q Content-Type=%q, want application/json", path, ct)
			}
			var body struct {
				Error     string   `json:"error"`
				Endpoints []string `json:"endpoints"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("path=%q decode failed: %v", path, err)
			}
			if body.Error != "Not found" {
				t.Errorf("path=%q error=%q, want Not found", path, body.Error)
			}
			joined := strings.Join(body.Endpoints, ",")
			if !strings.Contains(joined, "/fanout") || !strings.Contains(joined, "/health") || !strings.Contains(joined, "/version") {
				t.Errorf("path=%q missing expected endpoints: %v", path, body.Endpoints)
			}
			if strings.Contains(joined, "/metrics") {
				t.Errorf("path=%q should not list /metrics when disabled: %v", path, body.Endpoints)
			}
		}
	})

	t.Run("metrics enabled includes /metrics", func(t *testing.T) {
		srv, _, _ := newTestServer(t, map[string]string{
			"TARGETS":         "localonly",
			"METRICS_ENABLED": "true",
		})
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/missing", nil))
		if w.Code != http.StatusNotFound {
			t.Fatalf("status=%d, want 404", w.Code)
		}
		var body struct {
			Endpoints []string `json:"endpoints"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode failed: %v", err)
		}
		if !strings.Contains(strings.Join(body.Endpoints, ","), "/metrics") {
			t.Errorf("expected /metrics in endpoints list, got: %v", body.Endpoints)
		}
	})
}

func TestSanitizeHeaders(t *testing.T) {
	sensitive := map[string]bool{
		"Authorization": true,
		"Cookie":        true,
	}

	t.Run("deep copies and strips hop-by-hop and Connection-nominated headers", func(t *testing.T) {
		var buf bytes.Buffer
		logger := newLogger("warn", "json", &buf)
		orig := http.Header{
			"Content-Type":      {"application/json"},
			"Authorization":     {"Bearer secret"},
			"Connection":        {"keep-alive, X-Custom-Hop"},
			"Keep-Alive":        {"timeout=5"},
			"X-Custom-Hop":      {"drop-me"},
			"Transfer-Encoding": {"chunked"},
			"Host":              {"example.com"},
			"Content-Length":    {"42"},
			"Upgrade":           {"websocket"},
			"X-Keep":            {"a", "b"},
		}

		got := sanitizeHeaders(orig, sensitive, false, logger)
		got.Set("X-Keep", "mutated")

		if orig.Get("X-Keep") != "a" {
			t.Errorf("mutating clone modified original header slice: %v", orig["X-Keep"])
		}
		for _, drop := range []string{"Connection", "Keep-Alive", "X-Custom-Hop", "Transfer-Encoding", "Host", "Content-Length", "Upgrade"} {
			if got.Get(drop) != "" {
				t.Errorf("expected hop-by-hop header %q to be stripped, got %q", drop, got.Get(drop))
			}
		}
		if got.Get("Authorization") != "Bearer secret" {
			t.Errorf("expected Authorization forwarded when stripSensitive=false")
		}
		if !strings.Contains(buf.String(), `"level":"WARN"`) || !strings.Contains(buf.String(), "Sensitive header forwarded") {
			t.Errorf("expected WARN log for forwarded sensitive header, got: %s", buf.String())
		}
	})

	t.Run("strips sensitive headers when enabled", func(t *testing.T) {
		var buf bytes.Buffer
		logger := newLogger("warn", "json", &buf)
		orig := http.Header{
			"Authorization": {"Bearer secret"},
			"Cookie":        {"sid=123"},
			"Content-Type":  {"application/json"},
		}

		got := sanitizeHeaders(orig, sensitive, true, logger)
		if got.Get("Authorization") != "" || got.Get("Cookie") != "" {
			t.Errorf("expected sensitive headers stripped, got: %+v", got)
		}
		if got.Get("Content-Type") != "application/json" {
			t.Errorf("expected Content-Type preserved")
		}
		if !strings.Contains(buf.String(), "Sensitive header stripped") {
			t.Errorf("expected WARN log for stripped sensitive header, got: %s", buf.String())
		}
	})
}

func TestHelpers(t *testing.T) {
	if got := normalizeMethod("POST"); got != "POST" {
		t.Errorf("normalizeMethod(POST) = %q", got)
	}
	if got := normalizeMethod("CUSTOM_METHOD"); got != "OTHER" {
		t.Errorf("normalizeMethod(CUSTOM_METHOD) = %q, want OTHER", got)
	}

	base := mustParseURL(t, "https://user:pass@example.com/hook?token=secret#frag")
	if got := buildTargetURL(base, "a=1&b=2"); got != "https://user:pass@example.com/hook?token=secret&a=1&b=2#frag" {
		t.Errorf("buildTargetURL = %q", got)
	}
	if got := redactTargetURL(base); got != "https://example.com/hook" {
		t.Errorf("redactTargetURL = %q", got)
	}

	id1, id2 := generateRequestID(), generateRequestID()
	uuidV4 := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	if !uuidV4.MatchString(id1) || !uuidV4.MatchString(id2) || id1 == id2 {
		t.Errorf("invalid or duplicate UUIDv4: %q, %q", id1, id2)
	}
}

func TestIsRetryableError(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		retryable bool
	}{
		{"nil error", nil, false},
		{"connection refused", errors.New("dial tcp: connection refused"), true},
		{"timeout error", errors.New("context deadline exceeded (Client.Timeout exceeded)"), true},
		{"connection reset", errors.New("connection reset by peer"), true},
		{"no host error", errors.New("no such host"), true},
		{"non-retryable error", errors.New("some other error"), false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isRetryableError(tc.err); got != tc.retryable {
				t.Errorf("isRetryableError(%v) = %v, want %v", tc.err, got, tc.retryable)
			}
		})
	}
}

func TestAddJitter(t *testing.T) {
	baseDuration := 100 * time.Millisecond
	minD := float64(baseDuration) * 0.8
	maxD := float64(baseDuration) * 1.2

	for i := 0; i < 100; i++ {
		result := addJitter(baseDuration)
		if float64(result) < minD || float64(result) > maxD {
			t.Errorf("jitter out of range: got %v, want [%v, %v]", result, time.Duration(minD), time.Duration(maxD))
		}
	}
}

func TestWriteJSONAndError(t *testing.T) {
	w := httptest.NewRecorder()
	if err := writeJSON(w, Response{Target: "http://example.com", Status: 200, Body: "OK"}, nil); err != nil {
		t.Fatalf("writeJSON returned error: %v", err)
	}
	want := `{"target":"http://example.com","status":200,"body":"OK","latency_seconds":0}`
	if got := strings.TrimSpace(w.Body.String()); got != want {
		t.Errorf("writeJSON = %q, want %q", got, want)
	}

	w2 := httptest.NewRecorder()
	writeJSONError(w2, "Invalid input", http.StatusBadRequest, nil)
	if w2.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", w2.Code)
	}
	if got := strings.TrimSpace(w2.Body.String()); got != `{"error":"Invalid input"}` {
		t.Errorf("body = %q", got)
	}
}

func TestHealthAndVersionEndpoints(t *testing.T) {
	srv, _, _ := newTestServer(t, map[string]string{"TARGETS": "localonly"})
	h := srv.Handler()

	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"healthy"`) {
		t.Errorf("/health unexpected response: code=%d body=%s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/version", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"version"`) {
		t.Errorf("/version unexpected response: code=%d body=%s", w.Code, w.Body.String())
	}
}

func TestEchoHandler(t *testing.T) {
	t.Run("simple mode", func(t *testing.T) {
		srv, _, _ := newTestServer(t, map[string]string{
			"TARGETS":            "localonly",
			"ECHO_MODE_RESPONSE": "simple",
		})
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/fanout", strings.NewReader(`{"test":"data"}`))
		srv.Handler().ServeHTTP(w, req)

		if w.Code != http.StatusAccepted {
			t.Errorf("status = %d, want 202", w.Code)
		}
		if !strings.Contains(w.Body.String(), `"echoed"`) {
			t.Errorf("unexpected body: %s", w.Body.String())
		}
	})

	t.Run("full mode with header", func(t *testing.T) {
		srv, _, _ := newTestServer(t, map[string]string{
			"TARGETS":            "localonly",
			"ECHO_MODE_HEADER":   "true",
			"ECHO_MODE_RESPONSE": "full",
		})
		payload := `{"test":"data"}`
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/fanout", strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		srv.Handler().ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("status = %d, want 200", w.Code)
		}
		if w.Header().Get("X-Echo-Mode") != "active" {
			t.Errorf("missing X-Echo-Mode header")
		}
		var result map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatalf("failed to decode echo response: %v", err)
		}
		if result["body"] != payload {
			t.Errorf("body = %v, want %q", result["body"], payload)
		}
		if _, ok := result["headers"]; !ok {
			t.Errorf("missing headers field")
		}
	})

	t.Run("oversized body", func(t *testing.T) {
		srv, _, _ := newTestServer(t, map[string]string{
			"TARGETS":       "localonly",
			"MAX_BODY_SIZE": "10B",
		})
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/fanout", strings.NewReader("0123456789abcdef"))
		srv.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("status = %d, want 413", w.Code)
		}
		if w.Header().Get("X-Request-ID") == "" {
			t.Errorf("expected X-Request-ID on oversized echo response")
		}
	})

	t.Run("request id propagation and metrics", func(t *testing.T) {
		srv, _, _ := newTestServer(t, map[string]string{
			"TARGETS":         "localonly",
			"METRICS_ENABLED": "true",
		})
		h := srv.Handler()

		// Auto-generated X-Request-ID
		w1 := httptest.NewRecorder()
		h.ServeHTTP(w1, httptest.NewRequest(http.MethodPost, "/fanout", strings.NewReader("hello")))
		if w1.Code != http.StatusAccepted {
			t.Fatalf("w1 status = %d, want 202", w1.Code)
		}
		if w1.Header().Get("X-Request-ID") == "" {
			t.Errorf("expected generated X-Request-ID")
		}

		// Propagated X-Request-ID
		w2 := httptest.NewRecorder()
		req2 := httptest.NewRequest(http.MethodPost, "/fanout", strings.NewReader("world!"))
		req2.Header.Set("X-Request-ID", "custom-echo-id")
		h.ServeHTTP(w2, req2)
		if got := w2.Header().Get("X-Request-ID"); got != "custom-echo-id" {
			t.Errorf("X-Request-ID = %q, want custom-echo-id", got)
		}

		mw := httptest.NewRecorder()
		h.ServeHTTP(mw, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		metricsBody := mw.Body.String()
		if !strings.Contains(metricsBody, `fanout_requests_total{method="POST",path="/fanout"} 2`) {
			t.Errorf("expected echo requests metric, got:\n%s", metricsBody)
		}
		if !strings.Contains(metricsBody, `fanout_request_body_size_bytes_count{path="/fanout"} 2`) {
			t.Errorf("expected echo body size metric, got:\n%s", metricsBody)
		}
	})
}

func TestSendRequest(t *testing.T) {
	t.Run("retries 5xx and succeeds", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Retry-Count") == "1" {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("Success after retry"))
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("Server error"))
		}))
		defer server.Close()

		srv, _, _ := newTestServer(t, map[string]string{
			"TARGETS":     server.URL,
			"MAX_RETRIES": "2",
		})
		req := httptest.NewRequest(http.MethodGet, "/fanout", nil)
		resp := srv.sendRequest(context.Background(), mustParseURL(t, server.URL), req, http.Header{}, nil)

		if resp.Status != http.StatusOK || resp.Attempts != 2 || resp.Body != "Success after retry" {
			t.Errorf("unexpected response: %+v", resp)
		}
		if resp.Latency <= 0 {
			t.Errorf("expected positive latency, got %f", resp.Latency)
		}
	})

	t.Run("network error returns 503", func(t *testing.T) {
		srv, _, _ := newTestServer(t, map[string]string{
			"TARGETS":        "http://127.0.0.1:1",
			"CLIENT_TIMEOUT": "100ms",
			"MAX_RETRIES":    "1",
		})
		req := httptest.NewRequest(http.MethodGet, "/fanout", nil)
		resp := srv.sendRequest(context.Background(), mustParseURL(t, "http://127.0.0.1:1"), req, http.Header{}, nil)

		if resp.Status != http.StatusServiceUnavailable || resp.Error == "" || resp.Attempts != 2 {
			t.Errorf("unexpected response (want status=503, attempts=2): %+v", resp)
		}
	})

	t.Run("context cancelled during backoff returns 504", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer server.Close()

		srv, _, _ := newTestServer(t, map[string]string{
			"TARGETS":     server.URL,
			"MAX_RETRIES": "3",
		})
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()

		req := httptest.NewRequest(http.MethodGet, "/fanout", nil)
		resp := srv.sendRequest(ctx, mustParseURL(t, server.URL), req, http.Header{}, nil)
		if resp.Status != http.StatusGatewayTimeout || resp.Attempts != 1 {
			t.Errorf("want status=504, attempts=1; got %+v", resp)
		}
	})

	t.Run("redacts target userinfo and query on transport error", func(t *testing.T) {
		targetRaw := "http://alice:secret@127.0.0.1:1/hook?token=supersecret"
		srv, logBuf, _ := newTestServer(t, map[string]string{
			"TARGETS":        targetRaw,
			"CLIENT_TIMEOUT": "100ms",
			"MAX_RETRIES":    "1",
		})
		req := httptest.NewRequest(http.MethodGet, "/fanout", nil)
		resp := srv.sendRequest(context.Background(), mustParseURL(t, targetRaw), req, http.Header{}, nil)

		if resp.Status != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want 503", resp.Status)
		}
		for _, leaked := range []string{"alice", "secret", "supersecret"} {
			if strings.Contains(resp.Error, leaked) {
				t.Errorf("resp.Error leaked %q: %s", leaked, resp.Error)
			}
			if strings.Contains(logBuf.String(), leaked) {
				t.Errorf("logs leaked %q: %s", leaked, logBuf.String())
			}
		}
	})

	t.Run("does not retry when parent context expires", func(t *testing.T) {
		unblock := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-unblock
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()
		defer close(unblock)

		srv, _, _ := newTestServer(t, map[string]string{
			"TARGETS":         server.URL,
			"MAX_RETRIES":     "2",
			"METRICS_ENABLED": "true",
		})
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()

		req := httptest.NewRequest(http.MethodGet, "/fanout", nil)
		resp := srv.sendRequest(ctx, mustParseURL(t, server.URL), req, http.Header{}, nil)
		if resp.Attempts != 1 || resp.Status != http.StatusServiceUnavailable {
			t.Errorf("want attempts=1, status=503; got %+v", resp)
		}

		mw := httptest.NewRecorder()
		srv.Handler().ServeHTTP(mw, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		if strings.Contains(mw.Body.String(), "fanout_retries_total") {
			t.Errorf("expected no fanout_retries_total metric when parent ctx expired, got:\n%s", mw.Body.String())
		}
	})

	t.Run("retry_success metric only increments on non-5xx recovery", func(t *testing.T) {
		t.Run("all 5xx attempts exhausted", func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer server.Close()

			srv, _, _ := newTestServer(t, map[string]string{
				"TARGETS":         server.URL,
				"MAX_RETRIES":     "1",
				"METRICS_ENABLED": "true",
			})
			req := httptest.NewRequest(http.MethodGet, "/fanout", nil)
			resp := srv.sendRequest(context.Background(), mustParseURL(t, server.URL), req, http.Header{}, nil)
			if resp.Status != http.StatusInternalServerError || resp.Attempts != 2 {
				t.Errorf("want status=500, attempts=2; got %+v", resp)
			}

			mw := httptest.NewRecorder()
			srv.Handler().ServeHTTP(mw, httptest.NewRequest(http.MethodGet, "/metrics", nil))
			body := mw.Body.String()
			if !strings.Contains(body, `fanout_retries_total{status="server_error"`) {
				t.Errorf("expected server_error retry metric, got:\n%s", body)
			}
			if strings.Contains(body, "fanout_retry_success_total") {
				t.Errorf("did not expect fanout_retry_success_total on exhausted 5xx, got:\n%s", body)
			}
		})

		t.Run("recovers to 200 on retry", func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Retry-Count") == "1" {
					w.WriteHeader(http.StatusOK)
					return
				}
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer server.Close()

			srv, _, _ := newTestServer(t, map[string]string{
				"TARGETS":         server.URL,
				"MAX_RETRIES":     "1",
				"METRICS_ENABLED": "true",
			})
			req := httptest.NewRequest(http.MethodGet, "/fanout", nil)
			resp := srv.sendRequest(context.Background(), mustParseURL(t, server.URL), req, http.Header{}, nil)
			if resp.Status != http.StatusOK || resp.Attempts != 2 {
				t.Errorf("want status=200, attempts=2; got %+v", resp)
			}

			mw := httptest.NewRecorder()
			srv.Handler().ServeHTTP(mw, httptest.NewRequest(http.MethodGet, "/metrics", nil))
			body := mw.Body.String()
			if !strings.Contains(body, `fanout_retry_success_total{attempts="2"`) {
				t.Errorf("expected fanout_retry_success_total with attempts=\"2\", got:\n%s", body)
			}
		})
	})
}

func TestMultiplex(t *testing.T) {
	t.Run("multi-target query forwarding and url redaction", func(t *testing.T) {
		var gotQuery1, gotQuery2, gotReqID1, gotReqID2 string
		s1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotQuery1 = r.URL.RawQuery
			gotReqID1 = r.Header.Get("X-Request-ID")
			_, _ = w.Write([]byte("one"))
		}))
		defer s1.Close()

		s2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotQuery2 = r.URL.RawQuery
			gotReqID2 = r.Header.Get("X-Request-ID")
			_, _ = w.Write([]byte("two"))
		}))
		defer s2.Close()

		target1 := s1.URL + "/hook?token=supersecret"
		srv, _, _ := newTestServer(t, map[string]string{
			"TARGETS": target1 + "," + s2.URL + "/other",
		})

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/fanout?foo=bar", strings.NewReader("payload"))
		srv.Handler().ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", w.Code)
		}
		respReqID := w.Header().Get("X-Request-ID")
		if respReqID == "" || gotReqID1 != respReqID || gotReqID2 != respReqID {
			t.Errorf("request ID mismatch: resp=%q t1=%q t2=%q", respReqID, gotReqID1, gotReqID2)
		}
		if gotQuery1 != "token=supersecret&foo=bar" || gotQuery2 != "foo=bar" {
			t.Errorf("unexpected forwarded queries: q1=%q q2=%q", gotQuery1, gotQuery2)
		}

		var results []Response
		if err := json.Unmarshal(w.Body.Bytes(), &results); err != nil {
			t.Fatalf("decode failed: %v", err)
		}
		if len(results) != 2 {
			t.Fatalf("got %d responses, want 2", len(results))
		}
		if strings.Contains(w.Body.String(), "supersecret") {
			t.Errorf("target query token leaked in response body: %s", w.Body.String())
		}
	})

	t.Run("oversized body known and unknown content-length", func(t *testing.T) {
		srv, _, _ := newTestServer(t, map[string]string{
			"TARGETS":       "http://example.com",
			"MAX_BODY_SIZE": "8B",
		})

		// Known Content-Length
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/fanout", strings.NewReader("123456789"))
		srv.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("known length status = %d, want 413", w.Code)
		}

		// Unknown Content-Length
		w = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodPost, "/fanout", io.NopCloser(strings.NewReader("123456789")))
		req.ContentLength = -1
		srv.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("unknown length status = %d, want 413", w.Code)
		}
	})

	t.Run("response truncation distinguishes exact limit from overflow", func(t *testing.T) {
		exact := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("12345678"))
		}))
		defer exact.Close()

		over := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("123456789"))
		}))
		defer over.Close()

		srv, _, _ := newTestServer(t, map[string]string{
			"TARGETS":                exact.URL + "," + over.URL,
			"MAX_RESPONSE_BODY_SIZE": "8B",
		})

		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/fanout", nil))

		var results []Response
		if err := json.Unmarshal(w.Body.Bytes(), &results); err != nil {
			t.Fatalf("decode failed: %v", err)
		}
		for _, res := range results {
			if res.Target == exact.URL && res.Truncated {
				t.Errorf("exact limit response should not be truncated: %+v", res)
			}
			if res.Target == over.URL && (!res.Truncated || res.Body != "12345678") {
				t.Errorf("overflow response should be truncated to 8 bytes: %+v", res)
			}
		}
	})

	t.Run("mid-stream response read error returns 502", func(t *testing.T) {
		broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("short"))
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			hj, ok := w.(http.Hijacker)
			if !ok {
				return
			}
			conn, _, err := hj.Hijack()
			if err == nil {
				_ = conn.Close()
			}
		}))
		defer broken.Close()

		srv, _, _ := newTestServer(t, map[string]string{
			"TARGETS":     broken.URL,
			"MAX_RETRIES": "0",
		})
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/fanout", nil))

		var results []Response
		if err := json.Unmarshal(w.Body.Bytes(), &results); err != nil {
			t.Fatalf("decode failed: %v", err)
		}
		if len(results) != 1 || results[0].Status != http.StatusBadGateway || results[0].Error == "" {
			t.Errorf("expected 502 with error, got: %+v", results)
		}
	})

	t.Run("redirects not followed by default and followed when enabled", func(t *testing.T) {
		final := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("final"))
		}))
		defer final.Close()

		redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, final.URL, http.StatusFound)
		}))
		defer redir.Close()

		srvNoFollow, _, _ := newTestServer(t, map[string]string{"TARGETS": redir.URL})
		w := httptest.NewRecorder()
		srvNoFollow.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/fanout", nil))
		var r1 []Response
		_ = json.Unmarshal(w.Body.Bytes(), &r1)
		if len(r1) != 1 || r1[0].Status != http.StatusFound {
			t.Errorf("expected 302 when FOLLOW_REDIRECTS=false, got: %+v", r1)
		}

		srvFollow, _, _ := newTestServer(t, map[string]string{
			"TARGETS":          redir.URL,
			"FOLLOW_REDIRECTS": "true",
		})
		w = httptest.NewRecorder()
		srvFollow.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/fanout", nil))
		var r2 []Response
		_ = json.Unmarshal(w.Body.Bytes(), &r2)
		if len(r2) != 1 || r2[0].Status != http.StatusOK || r2[0].Body != "final" {
			t.Errorf("expected 200 final when FOLLOW_REDIRECTS=true, got: %+v", r2)
		}
	})

	t.Run("max concurrency returns 503 when saturated", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-started:
			default:
				close(started)
			}
			<-release
			_, _ = w.Write([]byte("done"))
		}))
		defer slow.Close()

		srv, _, _ := newTestServer(t, map[string]string{
			"TARGETS":         slow.URL,
			"MAX_CONCURRENCY": "1",
			"REQUEST_TIMEOUT": "2s",
		})

		done := make(chan int, 1)
		go func() {
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/fanout", nil))
			done <- w.Code
		}()

		<-started
		ctx2, cancel2 := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel2()
		req2 := httptest.NewRequest(http.MethodGet, "/fanout", nil).WithContext(ctx2)
		w2 := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w2, req2)
		close(release)
		<-done

		if w2.Code != http.StatusServiceUnavailable {
			t.Errorf("second concurrent request status = %d, want 503", w2.Code)
		}
		if got := w2.Header().Get("Retry-After"); got != "1" {
			t.Errorf("Retry-After = %q, want 1", got)
		}
		if w2.Header().Get("X-Request-ID") == "" {
			t.Errorf("expected X-Request-ID on saturated 503 response")
		}
	})

	t.Run("preserves target response order", func(t *testing.T) {
		fastDone := make(chan struct{})
		slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-fastDone
			_, _ = w.Write([]byte("slow-first"))
		}))
		defer slow.Close()

		fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("fast-second"))
			close(fastDone)
		}))
		defer fast.Close()

		srv, _, _ := newTestServer(t, map[string]string{
			"TARGETS": slow.URL + "," + fast.URL,
		})
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/fanout", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", w.Code)
		}
		var results []Response
		if err := json.Unmarshal(w.Body.Bytes(), &results); err != nil {
			t.Fatalf("decode failed: %v", err)
		}
		if len(results) != 2 || results[0].Body != "slow-first" || results[1].Body != "fast-second" {
			t.Errorf("responses out of TARGETS order: %+v", results)
		}
	})

	t.Run("empty targets returns 503", func(t *testing.T) {
		srv, _, _ := newTestServer(t, map[string]string{})
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/fanout", nil))
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want 503", w.Code)
		}
	})
}

func TestPrometheusMetrics(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer target.Close()

	srv, _, _ := newTestServer(t, map[string]string{
		"TARGETS":         target.URL + "/hook?secret=dontleak",
		"METRICS_ENABLED": "true",
	})
	h := srv.Handler()

	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("FOOBAR", "/fanout", strings.NewReader("hi")))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}

	mw := httptest.NewRecorder()
	h.ServeHTTP(mw, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if mw.Code != http.StatusOK {
		t.Fatalf("/metrics status = %d, want 200", mw.Code)
	}
	metricsBody := mw.Body.String()
	if !strings.Contains(metricsBody, `fanout_requests_total{method="OTHER",path="/fanout"} 1`) {
		t.Errorf("expected normalized method metric, got:\n%s", metricsBody)
	}
	if strings.Contains(metricsBody, "dontleak") {
		t.Errorf("secret query param leaked into /metrics:\n%s", metricsBody)
	}
}
