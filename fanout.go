// Package main implements an HTTP request fan-out service that can either:
// 1. Echo back incoming requests (when TARGETS=localonly)
// 2. Fan out/multiplex requests to multiple configured endpoints
package main

import (
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const (
	defaultPort             = "8080"
	defaultMaxBodySize      = 10 * 1024 * 1024 // 10MB
	maxLogPayload           = 1024             // Maximum payload size to log before truncation
	defaultRequestTimeout   = 30 * time.Second
	defaultClientTimeout    = 10 * time.Second
	defaultEndpointPath     = "/fanout"
	defaultMaxRetries       = 3
	initialRetryBackoff     = 100 * time.Millisecond
	maxRetryBackoff         = 1 * time.Second
	defaultSensitiveHeaders = "Authorization,Cookie"
	defaultEchoResponse     = "simple"
	defaultLogLevel         = "info"
	defaultLogFormat        = "text"
)

// Build-time version metadata injected via -ldflags.
var (
	Version   = "dev"
	GitCommit = "unknown"
	BuildTime = "unknown"
)

// hopByHopHeaders lists RFC 7230/9110 hop-by-hop and transport-managed headers
// that must not be blindly forwarded to downstream targets.
var hopByHopHeaders = []string{
	"Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Te",
	"Trailer",
	"Trailers",
	"Transfer-Encoding",
	"Upgrade",
	"Host",
	"Content-Length",
}

// Config holds validated runtime configuration loaded from environment variables.
type Config struct {
	Port                  string
	Targets               []*url.URL
	EchoMode              bool
	EchoModeHeader        bool
	EchoModeResponse      string
	EndpointPath          string
	MaxBodySize           int64
	MaxResponseBodySize   int64
	RequestTimeout        time.Duration
	ClientTimeout         time.Duration
	MaxRetries            int
	MaxConcurrency        int
	MetricsEnabled        bool
	SensitiveHeaders      map[string]bool
	StripSensitiveHeaders bool
	FollowRedirects       bool
	LogLevel              string
	LogFormat             string
}

// Metrics holds Prometheus collectors registered against a dedicated Registerer.
type Metrics struct {
	requestsTotal       *prometheus.CounterVec
	targetRequestsTotal *prometheus.CounterVec
	requestDuration     *prometheus.HistogramVec
	activeRequests      prometheus.Gauge
	bodySize            *prometheus.HistogramVec
	retriesTotal        *prometheus.CounterVec
	retrySuccess        *prometheus.CounterVec
}

// Server encapsulates FanOut's HTTP handlers, client, metrics, and concurrency limits.
type Server struct {
	cfg        Config
	logger     *slog.Logger
	metrics    *Metrics
	gatherer   prometheus.Gatherer
	httpClient *http.Client
	sem        chan struct{}
}

// Response holds the result of a single fan-out request to one target.
// Latency is expressed in seconds as a float64 for easy consumption.
type Response struct {
	Target    string  `json:"target"`
	Status    int     `json:"status"`
	Body      string  `json:"body,omitempty"`
	Error     string  `json:"error,omitempty"`
	Latency   float64 `json:"latency_seconds"`
	Attempts  int     `json:"attempts,omitempty"`
	Truncated bool    `json:"truncated,omitempty"`
}

func newLogger(levelStr, formatStr string, out io.Writer) *slog.Logger {
	if out == nil {
		out = os.Stdout
	}

	var lvl slog.Level
	switch strings.ToLower(strings.TrimSpace(levelStr)) {
	case "debug":
		lvl = slog.LevelDebug
	case "info", "":
		lvl = slog.LevelInfo
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}

	opts := &slog.HandlerOptions{Level: lvl}
	if strings.EqualFold(strings.TrimSpace(formatStr), "json") {
		return slog.New(slog.NewJSONHandler(out, opts))
	}
	return slog.New(slog.NewTextHandler(out, opts))
}

func parseBoolEnv(getenv func(string) string, key string, logger *slog.Logger) bool {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return false
	}
	v, err := strconv.ParseBool(strings.ToLower(raw))
	if err != nil {
		if logger != nil {
			logger.Warn("Invalid boolean env var, using default", "env", key, "value", raw, "default", false)
		}
		return false
	}
	return v
}

func parseByteSize(raw string, fallback int64, envName string, logger *slog.Logger) int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback
	}
	size, err := humanize.ParseBytes(raw)
	if err != nil {
		logger.Warn("Invalid byte size env var, using default", "env", envName, "value", raw, "default", fallback, "error", err)
		return fallback
	}
	if size == 0 || size >= math.MaxInt64 {
		logger.Warn("Byte size env var out of range, using default", "env", envName, "value", raw, "default", fallback)
		return fallback
	}
	return int64(size)
}

func parsePositiveDuration(raw string, fallback time.Duration, envName string, logger *slog.Logger) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		logger.Warn("Invalid duration env var, using default", "env", envName, "value", raw, "default", fallback.String())
		return fallback
	}
	return d
}

func parseNonNegativeInt(raw string, fallback int, envName string, logger *slog.Logger) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 0 {
		logger.Warn("Invalid integer env var, using default", "env", envName, "value", raw, "default", fallback)
		return fallback
	}
	return v
}

func loadConfig(getenv func(string) string, logger *slog.Logger) Config {
	if logger == nil {
		logger = slog.Default()
	}

	rawLogLevel := strings.TrimSpace(getenv("LOG_LEVEL"))
	logLevel := strings.ToLower(rawLogLevel)
	switch logLevel {
	case "debug", "info", "warn", "error":
	case "":
		logLevel = defaultLogLevel
	default:
		logger.Warn("Invalid LOG_LEVEL env var, using default", "env", "LOG_LEVEL", "value", rawLogLevel, "default", defaultLogLevel)
		logLevel = defaultLogLevel
	}

	rawLogFormat := strings.TrimSpace(getenv("LOG_FORMAT"))
	logFormat := strings.ToLower(rawLogFormat)
	switch logFormat {
	case "json", "text":
	case "":
		logFormat = defaultLogFormat
	default:
		logger.Warn("Invalid LOG_FORMAT env var, using default", "env", "LOG_FORMAT", "value", rawLogFormat, "default", defaultLogFormat)
		logFormat = defaultLogFormat
	}

	port := strings.TrimSpace(getenv("PORT"))
	if port == "" {
		port = defaultPort
	}

	maxBodySize := parseByteSize(getenv("MAX_BODY_SIZE"), defaultMaxBodySize, "MAX_BODY_SIZE", logger)
	maxResponseBodySize := parseByteSize(getenv("MAX_RESPONSE_BODY_SIZE"), maxBodySize, "MAX_RESPONSE_BODY_SIZE", logger)

	requestTimeout := parsePositiveDuration(getenv("REQUEST_TIMEOUT"), defaultRequestTimeout, "REQUEST_TIMEOUT", logger)
	clientTimeout := parsePositiveDuration(getenv("CLIENT_TIMEOUT"), defaultClientTimeout, "CLIENT_TIMEOUT", logger)
	if clientTimeout > requestTimeout {
		logger.Warn("CLIENT_TIMEOUT exceeds REQUEST_TIMEOUT, clamping to REQUEST_TIMEOUT",
			"client_timeout", clientTimeout.String(),
			"request_timeout", requestTimeout.String())
		clientTimeout = requestTimeout
	}

	sensitiveHeaders := make(map[string]bool)
	headersStr := strings.TrimSpace(getenv("SENSITIVE_HEADERS"))
	if headersStr == "" {
		headersStr = defaultSensitiveHeaders
	}
	for _, h := range strings.Split(headersStr, ",") {
		trimmed := strings.TrimSpace(h)
		if trimmed != "" {
			sensitiveHeaders[http.CanonicalHeaderKey(trimmed)] = true
		}
	}

	endpointPath := strings.TrimSpace(getenv("ENDPOINT_PATH"))
	if endpointPath == "" {
		endpointPath = defaultEndpointPath
	} else if !strings.HasPrefix(endpointPath, "/") {
		endpointPath = "/" + endpointPath
	}

	rawTargets := strings.TrimSpace(getenv("TARGETS"))
	echoMode := rawTargets == "localonly"

	var targets []*url.URL
	if rawTargets != "" && !echoMode {
		for _, u := range strings.Split(rawTargets, ",") {
			trimmed := strings.TrimSpace(u)
			if trimmed == "" {
				continue
			}
			parsed, err := url.Parse(trimmed)
			if err != nil || !parsed.IsAbs() || parsed.Host == "" ||
				(parsed.Scheme != "http" && parsed.Scheme != "https") {
				logger.Warn("Skipping invalid target URL (must be absolute http/https with non-empty host)", "target", redactRawURL(trimmed))
				continue
			}
			targets = append(targets, parsed)
		}
	}

	rawEchoModeResponse := strings.TrimSpace(getenv("ECHO_MODE_RESPONSE"))
	echoModeResponse := strings.ToLower(rawEchoModeResponse)
	switch echoModeResponse {
	case "simple", "full":
	case "":
		echoModeResponse = defaultEchoResponse
	default:
		logger.Warn("Invalid ECHO_MODE_RESPONSE env var, using default", "env", "ECHO_MODE_RESPONSE", "value", rawEchoModeResponse, "default", defaultEchoResponse)
		echoModeResponse = defaultEchoResponse
	}

	return Config{
		Port:                  port,
		Targets:               targets,
		EchoMode:              echoMode,
		EchoModeHeader:        parseBoolEnv(getenv, "ECHO_MODE_HEADER", logger),
		EchoModeResponse:      echoModeResponse,
		EndpointPath:          endpointPath,
		MaxBodySize:           maxBodySize,
		MaxResponseBodySize:   maxResponseBodySize,
		RequestTimeout:        requestTimeout,
		ClientTimeout:         clientTimeout,
		MaxRetries:            parseNonNegativeInt(getenv("MAX_RETRIES"), defaultMaxRetries, "MAX_RETRIES", logger),
		MaxConcurrency:        parseNonNegativeInt(getenv("MAX_CONCURRENCY"), 0, "MAX_CONCURRENCY", logger),
		MetricsEnabled:        parseBoolEnv(getenv, "METRICS_ENABLED", logger),
		SensitiveHeaders:      sensitiveHeaders,
		StripSensitiveHeaders: parseBoolEnv(getenv, "STRIP_SENSITIVE_HEADERS", logger),
		FollowRedirects:       parseBoolEnv(getenv, "FOLLOW_REDIRECTS", logger),
		LogLevel:              logLevel,
		LogFormat:             logFormat,
	}
}

func validateConfig(cfg Config) error {
	port, err := strconv.Atoi(cfg.Port)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("invalid PORT %q: must be an integer between 1 and 65535", cfg.Port)
	}

	trimmed := strings.TrimRight(cfg.EndpointPath, "/")
	if trimmed == "/health" || trimmed == "/version" || trimmed == "/metrics" {
		return fmt.Errorf("ENDPOINT_PATH %q conflicts with reserved endpoint", cfg.EndpointPath)
	}

	if !cfg.EchoMode && len(cfg.Targets) == 0 {
		return errors.New("no valid target URLs configured in TARGETS environment variable")
	}

	return nil
}

func newMetrics(reg prometheus.Registerer) *Metrics {
	factory := promauto.With(reg)
	return &Metrics{
		requestsTotal: factory.NewCounterVec(
			prometheus.CounterOpts{
				Name: "fanout_requests_total",
				Help: "The total number of processed requests",
			},
			[]string{"path", "method"},
		),
		targetRequestsTotal: factory.NewCounterVec(
			prometheus.CounterOpts{
				Name: "fanout_target_requests_total",
				Help: "The total number of requests sent to targets",
			},
			[]string{"target", "status"},
		),
		requestDuration: factory.NewHistogramVec(
			prometheus.HistogramOpts{
				Name:    "fanout_request_duration_seconds",
				Help:    "The request latencies in seconds",
				Buckets: prometheus.ExponentialBuckets(0.01, 2, 10),
			},
			[]string{"target"},
		),
		activeRequests: factory.NewGauge(
			prometheus.GaugeOpts{
				Name: "fanout_active_requests",
				Help: "The number of requests currently being processed",
			},
		),
		bodySize: factory.NewHistogramVec(
			prometheus.HistogramOpts{
				Name:    "fanout_request_body_size_bytes",
				Help:    "Size of request bodies in bytes",
				Buckets: prometheus.ExponentialBuckets(1024, 2, 10),
			},
			[]string{"path"},
		),
		retriesTotal: factory.NewCounterVec(
			prometheus.CounterOpts{
				Name: "fanout_retries_total",
				Help: "The total number of retry attempts",
			},
			[]string{"target", "status"},
		),
		retrySuccess: factory.NewCounterVec(
			prometheus.CounterOpts{
				Name: "fanout_retry_success_total",
				Help: "The total number of successful requests after retry",
			},
			[]string{"target", "attempts"},
		),
	}
}

func newServer(cfg Config, logger *slog.Logger, reg prometheus.Registerer, gatherer prometheus.Gatherer) *Server {
	if logger == nil {
		logger = newLogger(cfg.LogLevel, cfg.LogFormat, os.Stdout)
	}
	if reg == nil {
		r := prometheus.NewRegistry()
		reg = r
		if gatherer == nil {
			gatherer = r
		}
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = 256
	transport.MaxIdleConnsPerHost = 64
	transport.MaxConnsPerHost = 128
	transport.IdleConnTimeout = 90 * time.Second

	client := &http.Client{
		Timeout:   cfg.ClientTimeout,
		Transport: transport,
	}
	if !cfg.FollowRedirects {
		client.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
	}

	var sem chan struct{}
	if cfg.MaxConcurrency > 0 {
		sem = make(chan struct{}, cfg.MaxConcurrency)
	}

	return &Server{
		cfg:        cfg,
		logger:     logger,
		metrics:    newMetrics(reg),
		gatherer:   gatherer,
		httpClient: client,
		sem:        sem,
	}
}

// Handler returns a dedicated HTTP mux configured for this server.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	if s.cfg.EchoMode {
		mux.HandleFunc(s.cfg.EndpointPath, s.echoHandler)
	} else {
		mux.HandleFunc(s.cfg.EndpointPath, s.multiplex)
	}
	if s.cfg.EndpointPath != "/health" {
		mux.HandleFunc("/health", s.healthCheck)
	}
	if s.cfg.EndpointPath != "/version" {
		mux.HandleFunc("/version", s.versionHandler)
	}
	if s.cfg.MetricsEnabled && s.gatherer != nil && s.cfg.EndpointPath != "/metrics" {
		mux.Handle("/metrics", promhttp.HandlerFor(s.gatherer, promhttp.HandlerOpts{}))
	}
	if s.cfg.EndpointPath != "/" {
		endpoints := []string{s.cfg.EndpointPath, "/health", "/version"}
		if s.cfg.MetricsEnabled && s.gatherer != nil {
			endpoints = append(endpoints, "/metrics")
		}
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_ = writeJSON(w, map[string]any{
				"error":     "Not found",
				"endpoints": endpoints,
			}, s.logger)
		})
	}
	return mux
}

func normalizeMethod(method string) string {
	switch method {
	case http.MethodGet,
		http.MethodHead,
		http.MethodPost,
		http.MethodPut,
		http.MethodPatch,
		http.MethodDelete,
		http.MethodConnect,
		http.MethodOptions,
		http.MethodTrace:
		return method
	default:
		return "OTHER"
	}
}

func buildTargetURL(base *url.URL, rawQuery string) string {
	u := *base
	if rawQuery != "" {
		if u.RawQuery == "" {
			u.RawQuery = rawQuery
		} else {
			u.RawQuery += "&" + rawQuery
		}
	}
	return u.String()
}

func redactTargetURL(u *url.URL) string {
	redacted := *u
	redacted.User = nil
	redacted.RawQuery = ""
	redacted.Fragment = ""
	return redacted.String()
}

func redactRawURL(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return redactTargetURL(u)
	}
	return "<invalid>"
}

func sanitizeURLError(err error) error {
	if err == nil {
		return nil
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		sanitized := *ue
		sanitized.URL = redactRawURL(ue.URL)
		return &sanitized
	}
	return err
}

// sanitizeHeaders deep-copies request headers, strips hop-by-hop and
// Connection-nominated headers, and either strips or warns about sensitive headers.
func sanitizeHeaders(original http.Header, sensitive map[string]bool, stripSensitive bool, logger *slog.Logger) http.Header {
	cloned := original.Clone()
	if cloned == nil {
		cloned = make(http.Header)
	}

	// Remove any headers explicitly nominated by the Connection header (RFC 9110 §7.6.1).
	for _, connVal := range original.Values("Connection") {
		for _, field := range strings.Split(connVal, ",") {
			if name := strings.TrimSpace(field); name != "" {
				cloned.Del(http.CanonicalHeaderKey(name))
			}
		}
	}

	for _, h := range hopByHopHeaders {
		cloned.Del(h)
	}

	for k := range cloned {
		if sensitive[http.CanonicalHeaderKey(k)] {
			if stripSensitive {
				cloned.Del(k)
				if logger != nil {
					logger.Warn("Sensitive header stripped", "header", k)
				}
			} else if logger != nil {
				logger.Warn("Sensitive header forwarded", "header", k)
			}
		}
	}

	return cloned
}

func (s *Server) readRequestBody(r *http.Request) ([]byte, int, string) {
	if r.ContentLength > s.cfg.MaxBodySize {
		s.logger.Error("Request body size exceeds limit", "content_length", r.ContentLength, "limit", s.cfg.MaxBodySize)
		return nil, http.StatusRequestEntityTooLarge, "Payload too large"
	}
	if r.Body == nil {
		return nil, 0, ""
	}
	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, s.cfg.MaxBodySize+1))
	if cerr := r.Body.Close(); cerr != nil {
		s.logger.Warn("Failed to close request body after read", "error", cerr)
	}
	if err != nil {
		s.logger.Error("Error reading request body", "error", err)
		return nil, http.StatusBadRequest, "Failed to read request body"
	}
	if int64(len(bodyBytes)) > s.cfg.MaxBodySize {
		s.logger.Error("Request body size exceeds limit", "bytes_read", len(bodyBytes), "limit", s.cfg.MaxBodySize)
		return nil, http.StatusRequestEntityTooLarge, "Payload too large"
	}
	return bodyBytes, 0, ""
}

func (s *Server) echoHandler(w http.ResponseWriter, r *http.Request) {
	if s.cfg.MetricsEnabled && s.metrics != nil {
		s.metrics.requestsTotal.WithLabelValues(s.cfg.EndpointPath, normalizeMethod(r.Method)).Inc()
		s.metrics.activeRequests.Inc()
		defer s.metrics.activeRequests.Dec()
	}

	requestID := r.Header.Get("X-Request-ID")
	if requestID == "" {
		requestID = generateRequestID()
	}
	w.Header().Set("X-Request-ID", requestID)

	bodyBytes, status, errMsg := s.readRequestBody(r)
	if status != 0 {
		writeJSONError(w, errMsg, status, s.logger)
		return
	}
	if s.cfg.MetricsEnabled && s.metrics != nil {
		s.metrics.bodySize.WithLabelValues(s.cfg.EndpointPath).Observe(float64(len(bodyBytes)))
	}

	if s.cfg.EchoModeHeader {
		w.Header().Set("X-Echo-Mode", "active")
	}

	w.Header().Set("Content-Type", "application/json")
	switch s.cfg.EchoModeResponse {
	case "full":
		echoData := map[string]any{
			"headers": r.Header,
			"body":    string(bodyBytes),
		}
		if err := writeJSON(w, echoData, s.logger); err != nil {
			return
		}
	default:
		w.WriteHeader(http.StatusAccepted)
		if err := writeJSON(w, map[string]string{"status": "echoed"}, s.logger); err != nil {
			return
		}
	}

	loggedBody := string(bodyBytes)
	if len(loggedBody) > maxLogPayload {
		loggedBody = loggedBody[:maxLogPayload] + "...[TRUNCATED]"
	}
	s.logger.Debug("Echo request received",
		"method", r.Method,
		"path", r.URL.Path,
		"remote", r.RemoteAddr,
		"body_length", len(bodyBytes),
		"body", loggedBody)
}

func (s *Server) healthCheck(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = writeJSON(w, map[string]string{"status": "healthy"}, s.logger)
}

func (s *Server) versionHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = writeJSON(w, map[string]string{
		"version":    Version,
		"git_commit": GitCommit,
		"build_time": BuildTime,
	}, s.logger)
}

// generateRequestID returns an RFC 4122 UUID v4 string using crypto/rand.
// Falls back to a timestamp string if the random source fails.
func generateRequestID() string {
	var b [16]byte
	if _, err := cryptorand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func (s *Server) multiplex(w http.ResponseWriter, r *http.Request) {
	if s.cfg.MetricsEnabled && s.metrics != nil {
		s.metrics.requestsTotal.WithLabelValues(s.cfg.EndpointPath, normalizeMethod(r.Method)).Inc()
		s.metrics.activeRequests.Inc()
		defer s.metrics.activeRequests.Dec()
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.RequestTimeout)
	defer cancel()

	// Set or propagate X-Request-ID before concurrency checks so even 503 responses include it.
	requestID := r.Header.Get("X-Request-ID")
	if requestID == "" {
		requestID = generateRequestID()
	}
	w.Header().Set("X-Request-ID", requestID)

	if s.sem != nil {
		select {
		case s.sem <- struct{}{}:
			defer func() { <-s.sem }()
		case <-ctx.Done():
			w.Header().Set("Retry-After", "1")
			writeJSONError(w, "Server busy: concurrency limit reached", http.StatusServiceUnavailable, s.logger)
			return
		}
	}

	bodyBytes, status, errMsg := s.readRequestBody(r)
	if status != 0 {
		writeJSONError(w, errMsg, status, s.logger)
		return
	}
	if s.cfg.MetricsEnabled && s.metrics != nil {
		s.metrics.bodySize.WithLabelValues(s.cfg.EndpointPath).Observe(float64(len(bodyBytes)))
	}

	if len(s.cfg.Targets) == 0 {
		s.logger.Error("No targets configured")
		writeJSONError(w, "No targets configured", http.StatusServiceUnavailable, s.logger)
		return
	}

	// Sanitize and clone headers once per fan-out request to avoid duplicate warnings.
	baseHeaders := sanitizeHeaders(r.Header, s.cfg.SensitiveHeaders, s.cfg.StripSensitiveHeaders, s.logger)
	baseHeaders.Set("X-Request-ID", requestID)

	responses := make([]Response, len(s.cfg.Targets))
	var wg sync.WaitGroup

	for i, target := range s.cfg.Targets {
		wg.Add(1)
		go func(idx int, target *url.URL) {
			defer wg.Done()
			responses[idx] = s.sendRequest(ctx, target, r, baseHeaders, bodyBytes)
		}(i, target)
	}
	wg.Wait()

	w.Header().Set("Content-Type", "application/json")
	_ = writeJSON(w, responses, s.logger)
}

func (s *Server) sendRequest(ctx context.Context, target *url.URL, originalReq *http.Request, baseHeaders http.Header, bodyBytes []byte) (resp Response) {
	redactedTarget := redactTargetURL(target)
	targetURL := buildTargetURL(target, originalReq.URL.RawQuery)
	resp = Response{Target: redactedTarget}

	startTime := time.Now()
	defer func() {
		duration := time.Since(startTime).Seconds()
		resp.Latency = duration
		if s.cfg.MetricsEnabled && s.metrics != nil {
			s.metrics.requestDuration.WithLabelValues(redactedTarget).Observe(duration)
			status := strconv.Itoa(resp.Status)
			if resp.Status == 0 && resp.Error != "" {
				status = "error"
			}
			s.metrics.targetRequestsTotal.WithLabelValues(redactedTarget, status).Inc()
		}
	}()

	var response *http.Response
	attempts := 0
	backoff := initialRetryBackoff

	for attempts <= s.cfg.MaxRetries {
		if attempts > 0 {
			timer := time.NewTimer(addJitter(backoff))
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				resp.Status = http.StatusGatewayTimeout
				resp.Attempts = attempts
				resp.Error = fmt.Sprintf("Context cancelled during retry backoff: %v", ctx.Err())
				s.logger.Error("Context cancelled during retry backoff", "target", redactedTarget, "error", ctx.Err())
				return resp
			}
			backoff = min(backoff*2, maxRetryBackoff)
		}

		var bodyReader io.Reader
		if len(bodyBytes) > 0 {
			bodyReader = bytes.NewReader(bodyBytes)
		}

		// target scheme/host/path are validated as an absolute http/https URL when Config is loaded;
		// only the incoming query string is appended.
		// #nosec G107 G704 -- validated target URL at startup; query string forwarded
		req, err := http.NewRequestWithContext(ctx, originalReq.Method, targetURL, bodyReader)
		if err != nil {
			safeErr := sanitizeURLError(err)
			resp.Status = http.StatusInternalServerError
			resp.Attempts = attempts + 1
			resp.Error = fmt.Sprintf("Failed to create request: %v", safeErr)
			s.logger.Error("Failed to create downstream request", "target", redactedTarget, "error", safeErr)
			return resp
		}

		req.Header = baseHeaders.Clone()
		if len(bodyBytes) > 0 {
			req.ContentLength = int64(len(bodyBytes))
		}
		if attempts > 0 {
			req.Header.Set("X-Retry-Count", strconv.Itoa(attempts))
		}

		response, err = s.httpClient.Do(req) // #nosec G107 G704 -- target validated at startup
		if err != nil {
			if response != nil {
				if cerr := response.Body.Close(); cerr != nil {
					s.logger.Warn("Failed to close response body after error", "target", redactedTarget, "error", cerr)
				}
				response = nil
			}
			safeErr := sanitizeURLError(err)
			if ctx.Err() == nil && isRetryableError(err) && attempts < s.cfg.MaxRetries {
				s.logger.Warn("Network error, retrying request",
					"target", redactedTarget,
					"attempt", fmt.Sprintf("%d/%d", attempts+1, s.cfg.MaxRetries),
					"backoff", backoff.String(),
					"error", safeErr)
				if s.cfg.MetricsEnabled && s.metrics != nil {
					s.metrics.retriesTotal.WithLabelValues(redactedTarget, "network_error").Inc()
				}
				attempts++
				continue
			}

			resp.Status = http.StatusServiceUnavailable
			resp.Attempts = attempts + 1
			resp.Error = fmt.Sprintf("Request failed after %d attempts: %v", attempts+1, safeErr)
			s.logger.Error("Downstream request failed", "target", redactedTarget, "attempts", attempts+1, "error", safeErr)
			return resp
		}

		if ctx.Err() == nil && response.StatusCode >= 500 && attempts < s.cfg.MaxRetries {
			s.logger.Warn("Server error status, retrying request",
				"target", redactedTarget,
				"attempt", fmt.Sprintf("%d/%d", attempts+1, s.cfg.MaxRetries),
				"backoff", backoff.String(),
				"status", response.StatusCode)
			if cerr := response.Body.Close(); cerr != nil {
				s.logger.Warn("Failed to close response body after server error", "target", redactedTarget, "error", cerr)
			}
			if s.cfg.MetricsEnabled && s.metrics != nil {
				s.metrics.retriesTotal.WithLabelValues(redactedTarget, "server_error").Inc()
			}
			attempts++
			continue
		}

		break
	}

	if response == nil {
		resp.Status = http.StatusServiceUnavailable
		resp.Attempts = attempts
		resp.Error = fmt.Sprintf("Request failed after %d attempts (no response received)", attempts)
		s.logger.Error("Downstream request received no response", "target", redactedTarget, "attempts", attempts)
		return resp
	}
	defer func() {
		if cerr := response.Body.Close(); cerr != nil {
			s.logger.Warn("Failed to close response body", "target", redactedTarget, "error", cerr)
		}
	}()

	// Read one extra byte to distinguish an exact-limit response from a truncated one.
	respBody, readErr := io.ReadAll(io.LimitReader(response.Body, s.cfg.MaxResponseBodySize+1))
	if readErr != nil {
		resp.Status = http.StatusBadGateway
		resp.Error = fmt.Sprintf("Failed to read response body: %v", readErr)
		resp.Attempts = attempts + 1
		s.logger.Error("Failed to read downstream response body",
			"target", redactedTarget,
			"upstream_status", response.StatusCode,
			"error", readErr)
		return resp
	}

	if int64(len(respBody)) > s.cfg.MaxResponseBodySize {
		resp.Truncated = true
		respBody = respBody[:s.cfg.MaxResponseBodySize]
		s.logger.Warn("Response body truncated at limit", "target", redactedTarget, "limit", s.cfg.MaxResponseBodySize)
	}

	resp.Status = response.StatusCode
	resp.Body = string(respBody)
	resp.Attempts = attempts + 1

	if s.cfg.MetricsEnabled && s.metrics != nil && attempts > 0 && response.StatusCode < 500 {
		s.metrics.retrySuccess.WithLabelValues(redactedTarget, strconv.Itoa(attempts+1)).Inc()
	}

	s.logger.Debug("Request completed",
		"target", redactedTarget,
		"status", resp.Status,
		"attempts", resp.Attempts,
		"latency", time.Since(startTime).String())

	return resp
}

func isRetryableError(err error) bool {
	if err == nil {
		return false
	}

	// Note: net.Error.Temporary() is deprecated since Go 1.18 and intentionally omitted.
	var nerr net.Error
	if errors.As(err, &nerr) && nerr.Timeout() {
		return true
	}

	var ue *url.Error
	if errors.As(err, &ue) && ue.Timeout() {
		return true
	}

	errMsg := strings.ToLower(err.Error())
	return strings.Contains(errMsg, "connection refused") ||
		strings.Contains(errMsg, "timeout") ||
		strings.Contains(errMsg, "deadline exceeded") ||
		strings.Contains(errMsg, "connection reset") ||
		strings.Contains(errMsg, "no such host")
}

func addJitter(d time.Duration) time.Duration {
	// Non-crypto randomness is acceptable for backoff jitter.
	// #nosec G404 -- math/rand is sufficient for jitter in retry backoff
	jitter := float64(d) * (0.8 + 0.4*rand.Float64())
	return time.Duration(jitter)
}

func writeJSON(w http.ResponseWriter, v any, logger *slog.Logger) error {
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(v); err != nil {
		if logger != nil {
			logger.Error("Error encoding JSON", "error", err)
		}
		return err
	}
	return nil
}

func writeJSONError(w http.ResponseWriter, message string, status int, logger *slog.Logger) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = writeJSON(w, map[string]string{"error": message}, logger)
}

func runHealthcheck() int {
	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" {
		port = defaultPort
	}
	hcClient := &http.Client{Timeout: 5 * time.Second}
	// #nosec G107 G704 -- localhost-only health probe, port sourced from env
	hcResp, err := hcClient.Get("http://127.0.0.1:" + port + "/health")
	if err != nil {
		return 1
	}
	_ = hcResp.Body.Close()
	if hcResp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

func writeCLIUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, "Usage: fanout [flags]")
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, "Flags:")
	_, _ = fmt.Fprintln(w, "  -h, --help         Show this help message and exit")
	_, _ = fmt.Fprintln(w, "  -version           Print build version information and exit")
	_, _ = fmt.Fprintln(w, "  -healthcheck       Probe http://127.0.0.1:$PORT/health and exit")
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, "Core environment variables:")
	_, _ = fmt.Fprintln(w, "  TARGETS            Comma-separated http/https target URLs or \"localonly\" (required)")
	_, _ = fmt.Fprintln(w, "  PORT               HTTP listen port (default: 8080)")
	_, _ = fmt.Fprintln(w, "  ENDPOINT_PATH      Fan-out/echo route path (default: /fanout)")
	_, _ = fmt.Fprintln(w, "  METRICS_ENABLED    Enable Prometheus /metrics endpoint (default: false)")
	_, _ = fmt.Fprintln(w, "  LOG_LEVEL          debug, info, warn, error (default: info)")
	_, _ = fmt.Fprintln(w, "  LOG_FORMAT         text or json (default: text)")
}

func handleCLI(args []string, stdout, stderr io.Writer, healthcheckFn func() int) (handled bool, exitCode int) {
	fs := flag.NewFlagSet("fanout", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}

	versionFlag := fs.Bool("version", false, "Print build version information and exit")
	healthcheckFlag := fs.Bool("healthcheck", false, "Probe local /health endpoint and exit")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			writeCLIUsage(stdout)
			return true, 0
		}
		_, _ = fmt.Fprintf(stderr, "Error: %v\n\n", err)
		writeCLIUsage(stderr)
		return true, 2
	}

	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "Error: unexpected arguments: %s\n\n", strings.Join(fs.Args(), " "))
		writeCLIUsage(stderr)
		return true, 2
	}

	if *versionFlag {
		_, _ = fmt.Fprintf(stdout, "FanOut %s (commit: %s, built: %s)\n", Version, GitCommit, BuildTime)
		return true, 0
	}

	if *healthcheckFlag {
		return true, healthcheckFn()
	}

	return false, 0
}

func main() {
	// Handle CLI flags before logger, config, or server setup so they have no side effects.
	if handled, code := handleCLI(os.Args[1:], os.Stdout, os.Stderr, runHealthcheck); handled {
		if code != 0 {
			os.Exit(code)
		}
		return
	}

	logger := newLogger(os.Getenv("LOG_LEVEL"), os.Getenv("LOG_FORMAT"), os.Stdout)
	cfg := loadConfig(os.Getenv, logger)

	logger.Info("Starting FanOut service",
		"version", Version,
		"git_commit", GitCommit,
		"build_time", BuildTime,
		"log_level", cfg.LogLevel,
		"log_format", cfg.LogFormat)

	if err := validateConfig(cfg); err != nil {
		logger.Error("FATAL: Invalid configuration", "error", err)
		os.Exit(1)
	}

	srv := newServer(cfg, logger, prometheus.DefaultRegisterer, prometheus.DefaultGatherer)

	if cfg.EchoMode {
		logger.Info("Running in ECHO MODE", "endpoint", cfg.EndpointPath)
	} else {
		logger.Info("Running in MULTIPLEX MODE", "endpoint", cfg.EndpointPath, "targets", len(cfg.Targets))
	}
	logger.Info("Health check endpoint enabled", "path", "/health")
	if cfg.MetricsEnabled {
		logger.Info("Metrics endpoint enabled", "path", "/metrics")
	}
	logger.Info("Version endpoint enabled", "path", "/version")

	var maxBodyBytes, maxRespBodyBytes uint64
	if cfg.MaxBodySize > 0 {
		maxBodyBytes = uint64(cfg.MaxBodySize)
	}
	if cfg.MaxResponseBodySize > 0 {
		maxRespBodyBytes = uint64(cfg.MaxResponseBodySize)
	}
	logger.Info("Server starting",
		"addr", ":"+cfg.Port,
		"max_body", humanize.Bytes(maxBodyBytes),
		"max_response_body", humanize.Bytes(maxRespBodyBytes),
		"request_timeout", cfg.RequestTimeout.String(),
		"client_timeout", cfg.ClientTimeout.String(),
		"max_retries", cfg.MaxRetries,
		"max_concurrency", cfg.MaxConcurrency,
		"strip_sensitive_headers", cfg.StripSensitiveHeaders,
		"follow_redirects", cfg.FollowRedirects)

	httpServer := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       cfg.RequestTimeout + 5*time.Second,
		WriteTimeout:      cfg.RequestTimeout + 5*time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		if err != nil {
			logger.Error("Server error", "error", err)
			os.Exit(1)
		}
	case <-ctx.Done():
		logger.Info("Shutdown signal received, draining in-flight requests")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.RequestTimeout+5*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			logger.Error("Graceful shutdown failed", "error", err)
			os.Exit(1)
		}
		logger.Info("Server stopped cleanly")
	}
}
