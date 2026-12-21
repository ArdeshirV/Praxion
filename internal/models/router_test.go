package models

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func testCfg() Config {
	return Config{
		Providers: []Provider{
			{Name: "local", BaseURL: "http://127.0.0.1:1/v1"},
			{Name: "remote", BaseURL: "http://127.0.0.1:2/v1", APIKeyEnv: "TEST_PROVIDER_KEY"},
		},
		Models: []Profile{
			{Name: "cheap-fast", Provider: "local", Capabilities: []string{"fast", "cheap"}, ContextWindow: 8000, CostPer1KIn: 0.1, CostPer1KOut: 0.2},
			{Name: "reasoning-large", Provider: "remote", Capabilities: []string{"reasoning", "code", "long-context"}, ContextWindow: 128000, CostPer1KIn: 3, CostPer1KOut: 15},
			{Name: "mid-code", Provider: "remote", Capabilities: []string{"code"}, ContextWindow: 32000, CostPer1KIn: 0.5, CostPer1KOut: 1.5},
			{Name: "cheap-code", Provider: "local", Capabilities: []string{"code", "cheap"}, ContextWindow: 16000, CostPer1KIn: 0.05, CostPer1KOut: 0.1},
		},
	}
}

func TestRouteCostAwareAndCapabilities(t *testing.T) {
	r, err := NewRouter(testCfg())
	if err != nil {
		t.Fatal(err)
	}
	// Simple code task picks the cheapest capable model.
	best, fallbacks, err := r.Route(Requirements{Capabilities: []string{"code"}})
	if err != nil || best.Name != "cheap-code" {
		t.Fatalf("best=%+v fallbacks=%v err=%v", best, fallbacks, err)
	}
	if len(fallbacks) != 2 || fallbacks[0].Name != "mid-code" || fallbacks[1].Name != "reasoning-large" {
		t.Fatalf("fallbacks order: %+v", fallbacks)
	}
	// High-risk reasoning task needs a capable model.
	best, _, err = r.Route(Requirements{Capabilities: []string{"reasoning", "code"}, MinContext: 64000})
	if err != nil || best.Name != "reasoning-large" {
		t.Fatalf("reasoning route: %+v err=%v", best, err)
	}
	// Cost ceiling excludes expensive models.
	best, _, err = r.Route(Requirements{Capabilities: []string{"reasoning"}, MaxCostPer1K: 1})
	if err == nil {
		t.Fatalf("expected no model under cost ceiling, got %s", best.Name)
	}
	// Impossible requirement.
	if _, _, err := r.Route(Requirements{Capabilities: []string{"vision"}}); err == nil {
		t.Fatal("unsatisfiable requirements must error")
	}
}

func TestRouterValidation(t *testing.T) {
	bad := []Config{
		{},
		{Providers: []Provider{{Name: "p", BaseURL: "http://x"}}, Models: []Profile{{Name: "m", Provider: "missing"}}},
		{Providers: []Provider{{Name: "p", BaseURL: "http://x"}}, Models: []Profile{{Name: "m", Provider: "p"}, {Name: "m", Provider: "p"}}},
		{Providers: []Provider{{Name: "p"}}, Models: []Profile{{Name: "m", Provider: "p"}}},
	}
	for i, cfg := range bad {
		if _, err := NewRouter(cfg); err == nil {
			t.Errorf("case %d: expected validation error", i)
		}
	}
}

func TestChatSuccessAndCost(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("path=%s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer test-secret" {
			t.Errorf("auth header=%q", r.Header.Get("Authorization"))
		}
		var req struct {
			Model    string    `json:"model"`
			Messages []Message `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("bad request: %v", err)
		}
		if req.Model != "reasoning-large" || len(req.Messages) != 1 {
			t.Errorf("unexpected request: %+v", req)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"hello from model"}}],"usage":{"prompt_tokens":1000,"completion_tokens":500}}`))
	}))
	defer ts.Close()

	cfg := testCfg()
	cfg.Providers[1].BaseURL = ts.URL + "/v1"
	r, err := NewRouter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_PROVIDER_KEY", "test-secret")
	res, err := r.Chat(context.Background(), "reasoning-large", []Message{{Role: "user", Content: "hi"}}, 100)
	if err != nil {
		t.Fatal(err)
	}
	if res.Content != "hello from model" || res.PromptTokens != 1000 || res.CompletionTokens != 500 {
		t.Fatalf("result=%+v", res)
	}
	// cost = 1.0*3 + 0.5*15 = 10.5
	if res.Cost != 10.5 {
		t.Fatalf("cost=%v want 10.5", res.Cost)
	}
}

func TestChatErrors(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/chat/completions":
			// simulate a provider error
			http.Error(w, `{"error":"overloaded"}`, http.StatusServiceUnavailable)
		}
	}))
	defer ts.Close()

	cfg := testCfg()
	cfg.Providers[0].BaseURL = ts.URL + "/v1"
	r, _ := NewRouter(cfg)
	// non-200 must surface status and excerpt
	if _, err := r.Chat(context.Background(), "cheap-fast", []Message{{Role: "user", Content: "hi"}}, 10); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("expected 503 error, got %v", err)
	}
	// missing key env must fail before any request
	cfg.Providers[1].BaseURL = ts.URL + "/v1"
	r, _ = NewRouter(cfg)
	os.Unsetenv("TEST_PROVIDER_KEY")
	if _, err := r.Chat(context.Background(), "mid-code", nil, 10); err == nil || !strings.Contains(err.Error(), "TEST_PROVIDER_KEY") {
		t.Fatalf("expected missing-key error, got %v", err)
	}
	// unknown model
	if _, err := r.Chat(context.Background(), "nope", nil, 10); err == nil {
		t.Fatal("unknown model must error")
	}
}

func TestChatInvalidProviderResponse(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("not json"))
	}))
	defer ts.Close()
	cfg := testCfg()
	cfg.Providers[0].BaseURL = ts.URL + "/v1"
	r, _ := NewRouter(cfg)
	if _, err := r.Chat(context.Background(), "cheap-fast", nil, 10); err == nil {
		t.Fatal("invalid provider response must error")
	}
}

func TestChatStreamSuccess(t *testing.T) {
	var chunks []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("path=%s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer test-secret" {
			t.Errorf("auth header=%q", r.Header.Get("Authorization"))
		}
		var req struct {
			Model    string    `json:"model"`
			Messages []Message `json:"messages"`
			Stream   bool      `json:"stream"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("bad request: %v", err)
		}
		if req.Model != "reasoning-large" || !req.Stream {
			t.Errorf("unexpected request: %+v", req)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"Hello"}}]}` + "\n\n"))
		flusher.Flush()
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":" world"}}]}` + "\n\n"))
		flusher.Flush()
		_, _ = w.Write([]byte(`data: [DONE]` + "\n\n"))
		flusher.Flush()
	}))
	defer ts.Close()

	cfg := testCfg()
	cfg.Providers[1].BaseURL = ts.URL + "/v1"
	r, err := NewRouter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_PROVIDER_KEY", "test-secret")
	err = r.ChatStream(context.Background(), "reasoning-large", []Message{{Role: "user", Content: "hi"}}, 100, func(chunk string) {
		chunks = append(chunks, chunk)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(chunks) != 2 || chunks[0] != "Hello" || chunks[1] != " world" {
		t.Fatalf("chunks=%v", chunks)
	}
}

func TestChatStreamMultipleContentChunks(t *testing.T) {
	var chunks []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		for i := 0; i < 5; i++ {
			_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"token` + string(rune('0'+i)) + `"}}]}` + "\n\n"))
			flusher.Flush()
		}
		_, _ = w.Write([]byte(`data: [DONE]` + "\n\n"))
		flusher.Flush()
	}))
	defer ts.Close()

	cfg := testCfg()
	cfg.Providers[0].BaseURL = ts.URL + "/v1"
	r, _ := NewRouter(cfg)
	err := r.ChatStream(context.Background(), "cheap-fast", []Message{{Role: "user", Content: "hi"}}, 10, func(chunk string) {
		chunks = append(chunks, chunk)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(chunks) != 5 {
		t.Fatalf("expected 5 chunks, got %d: %v", len(chunks), chunks)
	}
	for i, c := range chunks {
		if c != "token"+string(rune('0'+i)) {
			t.Fatalf("chunk %d: expected token%d, got %q", i, i, c)
		}
	}
}

func TestChatStreamDoneMarker(t *testing.T) {
	var chunks []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"start"}}]}` + "\n\n"))
		flusher.Flush()
		_, _ = w.Write([]byte(`data: [DONE]` + "\n\n"))
		flusher.Flush()
	}))
	defer ts.Close()

	cfg := testCfg()
	cfg.Providers[0].BaseURL = ts.URL + "/v1"
	r, _ := NewRouter(cfg)
	err := r.ChatStream(context.Background(), "cheap-fast", []Message{{Role: "user", Content: "hi"}}, 10, func(chunk string) {
		chunks = append(chunks, chunk)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(chunks) != 1 || chunks[0] != "start" {
		t.Fatalf("chunks=%v", chunks)
	}
}

func TestChatStreamInvalidJSON(t *testing.T) {
	var chunks []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"ok"}}]}` + "\n\n"))
		flusher.Flush()
		_, _ = w.Write([]byte(`data: not valid json` + "\n\n"))
		flusher.Flush()
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"after"}}]}` + "\n\n"))
		flusher.Flush()
		_, _ = w.Write([]byte(`data: [DONE]` + "\n\n"))
		flusher.Flush()
	}))
	defer ts.Close()

	cfg := testCfg()
	cfg.Providers[0].BaseURL = ts.URL + "/v1"
	r, _ := NewRouter(cfg)
	err := r.ChatStream(context.Background(), "cheap-fast", []Message{{Role: "user", Content: "hi"}}, 10, func(chunk string) {
		chunks = append(chunks, chunk)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(chunks) != 2 || chunks[0] != "ok" || chunks[1] != "after" {
		t.Fatalf("chunks=%v", chunks)
	}
}

func TestChatStreamAuthFailure(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
	}))
	defer ts.Close()

	cfg := testCfg()
	cfg.Providers[0].BaseURL = ts.URL + "/v1"
	r, _ := NewRouter(cfg)
	err := r.ChatStream(context.Background(), "cheap-fast", []Message{{Role: "user", Content: "hi"}}, 10, func(string) {})
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected 401 error, got %v", err)
	}
}

func TestChatStreamProviderError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"rate limit"}`, http.StatusTooManyRequests)
	}))
	defer ts.Close()

	cfg := testCfg()
	cfg.Providers[0].BaseURL = ts.URL + "/v1"
	r, _ := NewRouter(cfg)
	err := r.ChatStream(context.Background(), "cheap-fast", []Message{{Role: "user", Content: "hi"}}, 10, func(string) {})
	if err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatalf("expected 429 error, got %v", err)
	}
}

func TestChatStreamContextCancellation(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		select {
		case <-r.Context().Done():
			return
		case <-time.After(5 * time.Second):
			_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"too late"}}]}` + "\n\n"))
			flusher.Flush()
		}
	}))
	defer ts.Close()

	cfg := testCfg()
	cfg.Providers[0].BaseURL = ts.URL + "/v1"
	r, _ := NewRouter(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel immediately
	err := r.ChatStream(ctx, "cheap-fast", []Message{{Role: "user", Content: "hi"}}, 10, func(string) {})
	if err == nil || !strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("expected context cancellation error, got %v", err)
	}
}

func TestChatStreamUnexpectedTermination(t *testing.T) {
	var chunks []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"partial"}}]}` + "\n\n"))
		flusher.Flush()
		// close connection without [DONE]
	}))
	defer ts.Close()

	cfg := testCfg()
	cfg.Providers[0].BaseURL = ts.URL + "/v1"
	r, _ := NewRouter(cfg)
	err := r.ChatStream(context.Background(), "cheap-fast", []Message{{Role: "user", Content: "hi"}}, 10, func(chunk string) {
		chunks = append(chunks, chunk)
	})
	if err != nil && !strings.Contains(err.Error(), "stream error") && !strings.Contains(err.Error(), "final marker") {
		t.Fatalf("unexpected error type: %v", err)
	}
	if len(chunks) != 1 || chunks[0] != "partial" {
		t.Fatalf("chunks=%v", chunks)
	}
}

func TestChatStreamMissingModel(t *testing.T) {
	cfg := testCfg()
	r, _ := NewRouter(cfg)
	err := r.ChatStream(context.Background(), "nonexistent", []Message{{Role: "user", Content: "hi"}}, 10, func(string) {})
	if err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("expected missing model error, got %v", err)
	}
}

func TestChatStreamMissingAPIKey(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer ts.Close()

	cfg := testCfg()
	cfg.Providers[1].BaseURL = ts.URL + "/v1"
	r, _ := NewRouter(cfg)
	os.Unsetenv("TEST_PROVIDER_KEY")
	err := r.ChatStream(context.Background(), "mid-code", []Message{{Role: "user", Content: "hi"}}, 10, func(string) {})
	if err == nil || !strings.Contains(err.Error(), "TEST_PROVIDER_KEY") {
		t.Fatalf("expected missing key error, got %v", err)
	}
}
