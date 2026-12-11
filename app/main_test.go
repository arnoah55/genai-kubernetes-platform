package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestLoadConfigAndRedaction(t *testing.T) {
	t.Run("normalizes base url and reads API_KEY, LOG_LEVEL, CORS, timeout, rate limits", func(t *testing.T) {
		env := map[string]string{
			"BASE_URL":            "http://localhost:11434/v1",
			"MODEL":               "qwen2.5:0.5b",
			"API_KEY":             "local-test-key",
			"LOG_LEVEL":           "debug",
			"CORS_ALLOWED_ORIGIN": "https://chat.example.com",
			"CHAT_TIMEOUT":        "45s",
			"RATE_LIMIT_RPS":      "5",
			"RATE_LIMIT_BURST":    "10",
		}
		cfg, err := loadConfig(func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("expected no error, got %v", err)
		}
		if cfg.BaseURL != "http://localhost:11434/v1/" {
			t.Fatalf("expected trailing slash on BaseURL, got %q", cfg.BaseURL)
		}
		if cfg.Model != "qwen2.5:0.5b" || cfg.APIKey != "local-test-key" || cfg.Port != "8080" {
			t.Fatalf("unexpected core config: %+v", cfg)
		}
		if cfg.LogLevel != slog.LevelDebug || cfg.CORSOrigin != "https://chat.example.com" {
			t.Fatalf("unexpected logging/CORS config: %+v", cfg)
		}
		if cfg.ChatTimeout != 45*time.Second || cfg.RateLimitRPS != 5 || cfg.RateLimitBurst != 10 {
			t.Fatalf("unexpected timeout/rate limit config: %+v", cfg)
		}
	})

	t.Run("requires BASE_URL and MODEL and rejects bad duration", func(t *testing.T) {
		if _, err := loadConfig(func(string) string { return "" }); err == nil {
			t.Fatal("expected error when BASE_URL is missing")
		}
		if _, err := loadConfig(func(k string) string {
			if k == "BASE_URL" {
				return "http://localhost:11434/v1"
			}
			return ""
		}); err == nil {
			t.Fatal("expected error when MODEL is missing")
		}
		if _, err := loadConfig(func(k string) string {
			switch k {
			case "BASE_URL":
				return "http://localhost:11434/v1"
			case "MODEL":
				return "qwen2.5:0.5b"
			case "CHAT_TIMEOUT":
				return "not-a-duration"
			default:
				return ""
			}
		}); err == nil {
			t.Fatal("expected error for invalid CHAT_TIMEOUT")
		}
	})

	t.Run("redacts embedded URL credentials", func(t *testing.T) {
		redacted := redactURL("https://alice:supersecret@llm.example.com/v1/")
		if strings.Contains(redacted, "supersecret") {
			t.Fatalf("expected password to be redacted in %q", redacted)
		}
	})
}

func TestHandlersMetricsAndHardening(t *testing.T) {
	var capturedAuth string
	var capturedPath string

	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedAuth = r.Header.Get("Authorization")
		capturedPath = r.URL.Path

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		chunks := []string{
			`data: {"id":"1","object":"chat.completion.chunk","created":1,"model":"qwen2.5:0.5b","choices":[{"index":0,"delta":{"content":"Hello"}}]}`,
			`data: {"id":"1","object":"chat.completion.chunk","created":1,"model":"qwen2.5:0.5b","choices":[{"index":0,"delta":{"content":" world"}}]}`,
			`data: {"id":"1","object":"chat.completion.chunk","created":1,"model":"qwen2.5:0.5b","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14}}`,
			`data: [DONE]`,
		}
		for _, chunk := range chunks {
			_, _ = w.Write([]byte(chunk + "\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer mockLLM.Close()

	cfg, err := loadConfig(func(k string) string {
		switch k {
		case "BASE_URL":
			return mockLLM.URL + "/v1"
		case "MODEL":
			return "qwen2.5:0.5b"
		case "API_KEY":
			return "super-secret-token"
		case "CORS_ALLOWED_ORIGIN":
			return "https://app.example.com"
		case "RATE_LIMIT_RPS":
			return "1"
		case "RATE_LIMIT_BURST":
			return "2"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}

	var logBuf bytes.Buffer
	logger := newLogger(&logBuf, slog.LevelInfo)
	metrics := newAppMetrics()
	handler := newRouter(newOpenAIClient(cfg), cfg.Model, routerOptions{
		CORSOrigin:     cfg.CORSOrigin,
		ChatTimeout:    cfg.ChatTimeout,
		RateLimitRPS:   cfg.RateLimitRPS,
		RateLimitBurst: cfg.RateLimitBurst,
	}, logger, metrics)

	t.Run("health returns 200 ok with configured CORS", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rec.Code)
		}
		if rec.Header().Get("Access-Control-Allow-Origin") != "https://app.example.com" {
			t.Fatalf("unexpected CORS header: %q", rec.Header().Get("Access-Control-Allow-Origin"))
		}
	})

	t.Run("chat rejects empty message", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/chat", strings.NewReader(`{"message":"   "}`))
		req.RemoteAddr = "10.0.0.1:1234"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d", rec.Code)
		}
	})

	t.Run("chat streams tokens, records token metrics, enforces rate limit, and redacts logs", func(t *testing.T) {
		body, _ := json.Marshal(ChatRequest{
			Messages: []Message{{Role: "user", Content: "Hi"}},
			Message:  "Say hello",
		})
		req := httptest.NewRequest(http.MethodPost, "/chat", bytes.NewReader(body))
		req.RemoteAddr = "10.0.0.2:1234"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
		}
		if rec.Body.String() != "Hello world" {
			t.Fatalf("expected streamed content %q, got %q", "Hello world", rec.Body.String())
		}
		if capturedPath != "/v1/chat/completions" || capturedAuth != "Bearer super-secret-token" {
			t.Fatalf("unexpected upstream call: path=%q auth=%q", capturedPath, capturedAuth)
		}

		// Exhaust burst=2 and verify 3rd rapid request from same IP receives 429
		req2 := httptest.NewRequest(http.MethodPost, "/chat", bytes.NewReader(body))
		req2.RemoteAddr = "10.0.0.2:1234"
		rec2 := httptest.NewRecorder()
		handler.ServeHTTP(rec2, req2)
		if rec2.Code != http.StatusOK {
			t.Fatalf("expected 2nd burst request 200, got %d", rec2.Code)
		}

		req3 := httptest.NewRequest(http.MethodPost, "/chat", bytes.NewReader(body))
		req3.RemoteAddr = "10.0.0.2:1234"
		rec3 := httptest.NewRecorder()
		handler.ServeHTTP(rec3, req3)
		if rec3.Code != http.StatusTooManyRequests {
			t.Fatalf("expected 429 after burst exhausted, got %d", rec3.Code)
		}

		// Verify /metrics reports HTTP, LLM, and token throughput counters
		mReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		mRec := httptest.NewRecorder()
		handler.ServeHTTP(mRec, mReq)
		if mRec.Code != http.StatusOK {
			t.Fatalf("expected /metrics 200, got %d", mRec.Code)
		}
		bodyText, _ := io.ReadAll(mRec.Result().Body)
		metricsOut := string(bodyText)
		for _, expected := range []string{
			`genai_http_requests_total{method="POST",route="/chat",status="200"} 2`,
			`genai_http_requests_total{method="POST",route="/chat",status="429"} 1`,
			`genai_llm_requests_total{model="qwen2.5:0.5b",status="success"} 2`,
			`genai_llm_first_token_duration_seconds_count`,
			`genai_llm_tokens_total{model="qwen2.5:0.5b",type="prompt"} 20`,
			`genai_llm_tokens_total{model="qwen2.5:0.5b",type="completion"} 8`,
			`genai_llm_tokens_per_second_count{model="qwen2.5:0.5b"} 2`,
		} {
			if !strings.Contains(metricsOut, expected) {
				t.Fatalf("expected metric %q in /metrics output", expected)
			}
		}

		logger.Info("redaction check", "api_key", cfg.APIKey)
		if strings.Contains(logBuf.String(), "super-secret-token") {
			t.Fatal("secret leaked into logs")
		}
	})
}
