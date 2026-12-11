package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/openai/openai-go"
	"github.com/openai/openai-go/option"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Message represents a single chat turn sent by the client.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// ChatRequest is the JSON payload accepted by POST /chat.
type ChatRequest struct {
	Messages []Message `json:"messages"`
	Message  string    `json:"message"`
}

type appConfig struct {
	BaseURL        string
	Model          string
	APIKey         string
	Port           string
	StaticDir      string
	LogLevel       slog.Level
	CORSOrigin     string
	ChatTimeout    time.Duration
	RateLimitRPS   float64
	RateLimitBurst int
}

type appMetrics struct {
	registry          *prometheus.Registry
	httpRequestsTotal *prometheus.CounterVec
	httpDuration      *prometheus.HistogramVec
	llmRequestsTotal  *prometheus.CounterVec
	llmDuration       *prometheus.HistogramVec
	llmFirstToken     *prometheus.HistogramVec
	llmInFlight       *prometheus.GaugeVec
	llmTokensTotal    *prometheus.CounterVec
	llmTokensPerSec   *prometheus.HistogramVec
}

func newAppMetrics() *appMetrics {
	reg := prometheus.NewRegistry()
	reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)

	latencyBuckets := []float64{0.005, 0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120}

	m := &appMetrics{
		registry: reg,
		httpRequestsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "genai_http_requests_total",
			Help: "Total HTTP requests handled by route, method, and status code.",
		}, []string{"route", "method", "status"}),
		httpDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "genai_http_request_duration_seconds",
			Help:    "HTTP request latency distribution in seconds.",
			Buckets: latencyBuckets,
		}, []string{"route", "method", "status"}),
		llmRequestsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "genai_llm_requests_total",
			Help: "Total upstream LLM completion requests by model and outcome.",
		}, []string{"model", "status"}),
		llmDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "genai_llm_request_duration_seconds",
			Help:    "End-to-end upstream LLM streaming completion duration in seconds.",
			Buckets: latencyBuckets,
		}, []string{"model", "status"}),
		llmFirstToken: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "genai_llm_first_token_duration_seconds",
			Help:    "Time to first token received from the upstream LLM backend in seconds.",
			Buckets: latencyBuckets,
		}, []string{"model"}),
		llmInFlight: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "genai_llm_in_flight_requests",
			Help: "Current number of active streaming requests to the upstream LLM backend.",
		}, []string{"model"}),
		llmTokensTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "genai_llm_tokens_total",
			Help: "Total prompt and completion tokens reported by the LLM backend.",
		}, []string{"model", "type"}),
		llmTokensPerSec: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "genai_llm_tokens_per_second",
			Help:    "Observed completion token generation throughput in tokens per second.",
			Buckets: []float64{1, 5, 10, 20, 40, 80, 150, 300},
		}, []string{"model"}),
	}

	reg.MustRegister(
		m.httpRequestsTotal,
		m.httpDuration,
		m.llmRequestsTotal,
		m.llmDuration,
		m.llmFirstToken,
		m.llmInFlight,
		m.llmTokensTotal,
		m.llmTokensPerSec,
	)
	return m
}

func parseLogLevel(raw string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "[INVALID_URL]"
	}
	return u.Redacted()
}

func newLogger(out io.Writer, level slog.Level) *slog.Logger {
	return slog.New(slog.NewJSONHandler(out, &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			key := strings.ToLower(a.Key)
			if key == "api_key" || key == "apikey" || key == "authorization" || key == "secret" || key == "password" || key == "token" {
				return slog.String(a.Key, "[REDACTED]")
			}
			return a
		},
	}))
}

func loadConfig(getenv func(string) string) (appConfig, error) {
	baseURL := strings.TrimSpace(getenv("BASE_URL"))
	if baseURL == "" {
		return appConfig{}, errors.New("BASE_URL environment variable is required")
	}
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return appConfig{}, fmt.Errorf("BASE_URL must be a valid HTTP(S) URL: %q", redactURL(baseURL))
	}
	// openai-go resolves relative paths via url.URL.Parse, so a trailing slash
	// preserves path segments like /v1 when appending chat/completions.
	if !strings.HasSuffix(baseURL, "/") {
		baseURL += "/"
	}

	model := strings.TrimSpace(getenv("MODEL"))
	if model == "" {
		return appConfig{}, errors.New("MODEL environment variable is required")
	}

	port := strings.TrimSpace(getenv("PORT"))
	if port == "" {
		port = "8080"
	}

	corsOrigin := strings.TrimSpace(getenv("CORS_ALLOWED_ORIGIN"))
	if corsOrigin == "" {
		corsOrigin = "*"
	}

	chatTimeout := 120 * time.Second
	if rawTimeout := strings.TrimSpace(getenv("CHAT_TIMEOUT")); rawTimeout != "" {
		d, err := time.ParseDuration(rawTimeout)
		if err != nil || d <= 0 {
			return appConfig{}, fmt.Errorf("CHAT_TIMEOUT must be a positive duration: %q", rawTimeout)
		}
		chatTimeout = d
	}

	rps := 10.0
	if rawRPS := strings.TrimSpace(getenv("RATE_LIMIT_RPS")); rawRPS != "" {
		v, err := strconv.ParseFloat(rawRPS, 64)
		if err != nil || v < 0 {
			return appConfig{}, fmt.Errorf("RATE_LIMIT_RPS must be >= 0: %q", rawRPS)
		}
		rps = v
	}

	burst := 20
	if rawBurst := strings.TrimSpace(getenv("RATE_LIMIT_BURST")); rawBurst != "" {
		v, err := strconv.Atoi(rawBurst)
		if err != nil || v < 1 {
			return appConfig{}, fmt.Errorf("RATE_LIMIT_BURST must be >= 1: %q", rawBurst)
		}
		burst = v
	}

	return appConfig{
		BaseURL:        baseURL,
		Model:          model,
		APIKey:         strings.TrimSpace(getenv("API_KEY")),
		Port:           port,
		StaticDir:      strings.TrimSpace(getenv("STATIC_DIR")),
		LogLevel:       parseLogLevel(getenv("LOG_LEVEL")),
		CORSOrigin:     corsOrigin,
		ChatTimeout:    chatTimeout,
		RateLimitRPS:   rps,
		RateLimitBurst: burst,
	}, nil
}

func newOpenAIClient(cfg appConfig) *openai.Client {
	opts := []option.RequestOption{
		option.WithBaseURL(cfg.BaseURL),
	}
	if cfg.APIKey != "" {
		opts = append(opts, option.WithAPIKey(cfg.APIKey))
	}
	return openai.NewClient(opts...)
}

func setCORSHeaders(w http.ResponseWriter, origin string) {
	w.Header().Set("Access-Control-Allow-Origin", origin)
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
	if origin != "*" {
		w.Header().Set("Vary", "Origin")
	}
}

func buildChatMessages(history []Message, latest string) []openai.ChatCompletionMessageParamUnion {
	messages := make([]openai.ChatCompletionMessageParamUnion, 0, len(history)+1)
	for _, msg := range history {
		switch msg.Role {
		case "user":
			messages = append(messages, openai.UserMessage(msg.Content))
		case "assistant":
			messages = append(messages, openai.AssistantMessage(msg.Content))
		case "system":
			messages = append(messages, openai.SystemMessage(msg.Content))
		}
	}
	return append(messages, openai.UserMessage(latest))
}

type tokenBucket struct {
	tokens   float64
	lastSeen time.Time
}

type ipRateLimiter struct {
	mu      sync.Mutex
	rps     float64
	burst   float64
	buckets map[string]*tokenBucket
	now     func() time.Time
}

func newIPRateLimiter(rps float64, burst int) *ipRateLimiter {
	return &ipRateLimiter{
		rps:     rps,
		burst:   float64(burst),
		buckets: make(map[string]*tokenBucket),
		now:     time.Now,
	}
}

func (l *ipRateLimiter) allow(ip string) bool {
	if l == nil || l.rps <= 0 {
		return true
	}

	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()

	if len(l.buckets) > 10000 {
		for k, b := range l.buckets {
			if now.Sub(b.lastSeen) > 5*time.Minute {
				delete(l.buckets, k)
			}
		}
	}

	b, ok := l.buckets[ip]
	if !ok {
		l.buckets[ip] = &tokenBucket{tokens: l.burst - 1, lastSeen: now}
		return true
	}

	elapsed := now.Sub(b.lastSeen).Seconds()
	b.tokens += elapsed * l.rps
	if b.tokens > l.burst {
		b.tokens = l.burst
	}
	b.lastSeen = now

	if b.tokens < 1 {
		return false
	}
	b.tokens -= 1
	return true
}

func clientIP(r *http.Request) string {
	if fwd := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); fwd != "" {
		first, _, _ := strings.Cut(fwd, ",")
		if ip := strings.TrimSpace(first); ip != "" {
			return ip
		}
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	return r.RemoteAddr
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(p)
	r.bytes += n
	return n, err
}

func (r *statusRecorder) Flush() {
	if flusher, ok := r.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func observeRoute(route string, metrics *appMetrics, logger *slog.Logger, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next(rec, r)

		duration := time.Since(start).Seconds()
		statusStr := strconv.Itoa(rec.status)
		metrics.httpRequestsTotal.WithLabelValues(route, r.Method, statusStr).Inc()
		metrics.httpDuration.WithLabelValues(route, r.Method, statusStr).Observe(duration)

		logAttrs := []any{
			"route", route,
			"method", r.Method,
			"status", rec.status,
			"duration_ms", time.Since(start).Milliseconds(),
			"bytes", rec.bytes,
		}
		if route == "/health" || route == "/metrics" {
			logger.Debug("http request completed", logAttrs...)
			return
		}
		logger.Info("http request completed", logAttrs...)
	}
}

type routerOptions struct {
	StaticDir      string
	CORSOrigin     string
	ChatTimeout    time.Duration
	RateLimitRPS   float64
	RateLimitBurst int
}

func newRouter(client *openai.Client, model string, opts routerOptions, logger *slog.Logger, metrics *appMetrics) http.Handler {
	if metrics == nil {
		metrics = newAppMetrics()
	}
	if opts.CORSOrigin == "" {
		opts.CORSOrigin = "*"
	}
	if opts.ChatTimeout <= 0 {
		opts.ChatTimeout = 120 * time.Second
	}
	limiter := newIPRateLimiter(opts.RateLimitRPS, opts.RateLimitBurst)
	mux := http.NewServeMux()

	mux.Handle("/metrics", promhttp.HandlerFor(metrics.registry, promhttp.HandlerOpts{}))

	mux.HandleFunc("/health", observeRoute("/health", metrics, logger, func(w http.ResponseWriter, r *http.Request) {
		setCORSHeaders(w, opts.CORSOrigin)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))

	mux.HandleFunc("/chat", observeRoute("/chat", metrics, logger, func(w http.ResponseWriter, r *http.Request) {
		setCORSHeaders(w, opts.CORSOrigin)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !limiter.allow(clientIP(r)) {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "Rate limit exceeded", http.StatusTooManyRequests)
			return
		}

		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		var req ChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request body", http.StatusBadRequest)
			return
		}
		if strings.TrimSpace(req.Message) == "" {
			http.Error(w, "Message must not be empty", http.StatusBadRequest)
			return
		}

		param := openai.ChatCompletionNewParams{
			Messages:      openai.F(buildChatMessages(req.Messages, req.Message)),
			Model:         openai.F(model),
			StreamOptions: openai.F(openai.ChatCompletionStreamOptionsParam{IncludeUsage: openai.F(true)}),
		}

		ctx, cancel := context.WithTimeout(r.Context(), opts.ChatTimeout)
		defer cancel()

		llmStart := time.Now()
		metrics.llmInFlight.WithLabelValues(model).Inc()
		defer metrics.llmInFlight.WithLabelValues(model).Dec()

		stream := client.Chat.Completions.NewStreaming(ctx, param)
		defer stream.Close()

		flusher, hasFlusher := w.(http.Flusher)
		headersSent := false
		firstTokenRecorded := false
		var promptTokens, completionTokens int64

		for stream.Next() {
			chunk := stream.Current()
			if chunk.Usage.PromptTokens > 0 {
				promptTokens = chunk.Usage.PromptTokens
			}
			if chunk.Usage.CompletionTokens > 0 {
				completionTokens = chunk.Usage.CompletionTokens
			}

			if len(chunk.Choices) == 0 || chunk.Choices[0].Delta.Content == "" {
				continue
			}
			if !firstTokenRecorded {
				metrics.llmFirstToken.WithLabelValues(model).Observe(time.Since(llmStart).Seconds())
				firstTokenRecorded = true
			}
			if !headersSent {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Cache-Control", "no-cache")
				w.Header().Set("Connection", "keep-alive")
				headersSent = true
			}
			if _, err := fmt.Fprint(w, chunk.Choices[0].Delta.Content); err != nil {
				logger.Error("failed writing response stream", "error", err)
				metrics.llmRequestsTotal.WithLabelValues(model, "client_abort").Inc()
				metrics.llmDuration.WithLabelValues(model, "client_abort").Observe(time.Since(llmStart).Seconds())
				return
			}
			if hasFlusher {
				flusher.Flush()
			}
		}

		elapsed := time.Since(llmStart).Seconds()
		if err := stream.Err(); err != nil {
			status := "error"
			httpCode := http.StatusBadGateway
			if errors.Is(err, context.DeadlineExceeded) {
				status = "timeout"
				httpCode = http.StatusGatewayTimeout
			}
			logger.Error("upstream model stream failed", "error", err, "model", model, "status", status)
			metrics.llmRequestsTotal.WithLabelValues(model, status).Inc()
			metrics.llmDuration.WithLabelValues(model, status).Observe(elapsed)
			if !headersSent {
				http.Error(w, "Upstream model error", httpCode)
			}
			return
		}

		metrics.llmRequestsTotal.WithLabelValues(model, "success").Inc()
		metrics.llmDuration.WithLabelValues(model, "success").Observe(elapsed)
		if promptTokens > 0 {
			metrics.llmTokensTotal.WithLabelValues(model, "prompt").Add(float64(promptTokens))
		}
		if completionTokens > 0 {
			metrics.llmTokensTotal.WithLabelValues(model, "completion").Add(float64(completionTokens))
			if elapsed > 0 {
				metrics.llmTokensPerSec.WithLabelValues(model).Observe(float64(completionTokens) / elapsed)
			}
		}
	}))

	mux.HandleFunc("/", observeRoute("/", metrics, logger, newRootHandler(opts.StaticDir, opts.CORSOrigin)))
	return mux
}

func newRootHandler(staticDir, corsOrigin string) http.HandlerFunc {
	if staticDir != "" {
		if info, err := os.Stat(staticDir); err == nil && info.IsDir() {
			fileServer := http.FileServer(http.Dir(staticDir))
			indexPath := filepath.Join(staticDir, "index.html")
			return func(w http.ResponseWriter, r *http.Request) {
				cleanPath := filepath.Clean("/" + r.URL.Path)
				target := filepath.Join(staticDir, cleanPath)
				if _, err := os.Stat(target); err != nil {
					http.ServeFile(w, r, indexPath)
					return
				}
				fileServer.ServeHTTP(w, r)
			}
		}
	}

	return func(w http.ResponseWriter, r *http.Request) {
		setCORSHeaders(w, corsOrigin)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
	}
}

func runHealthcheck(port string) error {
	if port == "" {
		port = "8080"
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%s/health", port))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected health status: %d", resp.StatusCode)
	}
	return nil
}

func main() {
	healthcheck := flag.Bool("healthcheck", false, "check local /health endpoint and exit")
	sleepDur := flag.Duration("sleep", 0, "sleep for the given duration and exit (for distroless preStop hooks)")
	flag.Parse()

	if *sleepDur > 0 {
		time.Sleep(*sleepDur)
		return
	}

	if *healthcheck {
		if err := runHealthcheck(strings.TrimSpace(os.Getenv("PORT"))); err != nil {
			fmt.Fprintf(os.Stderr, "healthcheck failed: %v\n", err)
			os.Exit(1)
		}
		return
	}

	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		newLogger(os.Stdout, slog.LevelInfo).Error("invalid configuration", "error", err)
		os.Exit(1)
	}

	logger := newLogger(os.Stdout, cfg.LogLevel)
	logger.Info("starting genai backend",
		"port", cfg.Port,
		"base_url", redactURL(cfg.BaseURL),
		"model", cfg.Model,
		"api_key_configured", cfg.APIKey != "",
		"log_level", cfg.LogLevel.String(),
		"cors_origin", cfg.CORSOrigin,
		"chat_timeout", cfg.ChatTimeout.String(),
		"rate_limit_rps", cfg.RateLimitRPS,
	)

	client := newOpenAIClient(cfg)
	metrics := newAppMetrics()
	handler := newRouter(client, cfg.Model, routerOptions{
		StaticDir:      cfg.StaticDir,
		CORSOrigin:     cfg.CORSOrigin,
		ChatTimeout:    cfg.ChatTimeout,
		RateLimitRPS:   cfg.RateLimitRPS,
		RateLimitBurst: cfg.RateLimitBurst,
	}, logger, metrics)

	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("server exited with error", "error", err)
			os.Exit(1)
		}
	case <-sigCtx.Done():
		logger.Info("received shutdown signal, draining in-flight requests")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			logger.Error("graceful shutdown failed", "error", err)
			os.Exit(1)
		}
		logger.Info("server shutdown complete")
	}
}
