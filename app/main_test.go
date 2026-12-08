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
)

func TestLoadConfig(t *testing.T) {
	t.Run("normalizes base url and reads API_KEY and LOG_LEVEL", func(t *testing.T) {
		env := map[string]string{
			"BASE_URL":  "http://localhost:11434/v1",
			"MODEL":     "qwen2.5:0.5b",
			"API_KEY":   "local-test-key",
			"LOG_LEVEL": "debug",
		}
		cfg, err := loadConfig(func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("expected no error, got %v", err)
		}
		if cfg.BaseURL != "http://localhost:11434/v1/" {
			t.Fatalf("expected trailing slash on BaseURL, got %q", cfg.BaseURL)
		}
		if cfg.Model != "qwen2.5:0.5b" {
			t.Fatalf("unexpected model: %q", cfg.Model)
		}
		if cfg.APIKey != "local-test-key" {
			t.Fatalf("unexpected APIKey: %q", cfg.APIKey)
		}
		if cfg.Port != "8080" {
			t.Fatalf("expected default port 8080, got %q", cfg.Port)
		}
		if cfg.LogLevel != slog.LevelDebug {
			t.Fatalf("expected debug log level, got %v", cfg.LogLevel)
		}
	})

	t.Run("requires BASE_URL and MODEL", func(t *testing.T) {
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
	})
}

func TestHandlersAndPrometheusMetrics(t *testing.T) {
	var capturedAuth string
	var capturedPath string

	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedAuth = r.Header.Get("Authorization")
		capturedPath = r.URL.Path

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		chunks := []string{
			`data: {"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"Hello"}}]}`,
			`data: {"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":" world"}}]}`,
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
	handler := newRouter(newOpenAIClient(cfg), cfg.Model, "", logger, metrics)

	t.Run("health returns 200 ok", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rec.Code)
		}
		if !strings.Contains(rec.Body.String(), `"ok"`) {
			t.Fatalf("unexpected health body: %s", rec.Body.String())
		}
	})

	t.Run("chat rejects empty message", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/chat", strings.NewReader(`{"message":"   "}`))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d", rec.Code)
		}
	})

	t.Run("chat streams tokens and exposes metrics without leaking secrets", func(t *testing.T) {
		body, _ := json.Marshal(ChatRequest{
			Messages: []Message{{Role: "user", Content: "Hi"}},
			Message:  "Say hello",
		})
		req := httptest.NewRequest(http.MethodPost, "/chat", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
		}
		if rec.Body.String() != "Hello world" {
			t.Fatalf("expected streamed content %q, got %q", "Hello world", rec.Body.String())
		}
		if capturedPath != "/v1/chat/completions" {
			t.Fatalf("expected upstream path /v1/chat/completions, got %q", capturedPath)
		}
		if capturedAuth != "Bearer super-secret-token" {
			t.Fatalf("expected Bearer super-secret-token header, got %q", capturedAuth)
		}

		// Verify /metrics reports HTTP and LLM counters/histograms
		mReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		mRec := httptest.NewRecorder()
		handler.ServeHTTP(mRec, mReq)
		if mRec.Code != http.StatusOK {
			t.Fatalf("expected /metrics 200, got %d", mRec.Code)
		}
		bodyText, _ := io.ReadAll(mRec.Result().Body)
		metricsOut := string(bodyText)
		for _, expected := range []string{
			`genai_http_requests_total{method="POST",route="/chat",status="200"} 1`,
			`genai_http_request_duration_seconds_count`,
			`genai_llm_requests_total{model="qwen2.5:0.5b",status="success"} 1`,
			`genai_llm_request_duration_seconds_count`,
			`genai_llm_first_token_duration_seconds_count`,
		} {
			if !strings.Contains(metricsOut, expected) {
				t.Fatalf("expected metric %q in /metrics output", expected)
			}
		}

		// Verify secret never appears in structured logs
		logger.Info("redaction check", "api_key", cfg.APIKey)
		if strings.Contains(logBuf.String(), "super-secret-token") {
			t.Fatal("secret leaked into logs")
		}
	})
}
