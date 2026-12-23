package models

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

func TestCompatibleDoesNotConsumeBreakerProbe(t *testing.T) {
	cfg := Config{
		Providers: []Provider{
			{Name: "primary", BaseURL: "http://127.0.0.1:1/v1"},
			{Name: "remote", BaseURL: "http://127.0.0.1:2/v1"},
		},
		Models: []Profile{
			{Name: "orig", Provider: "primary", Capabilities: []string{"code"}, ContextWindow: 8000},
			{Name: "alt", Provider: "remote", Capabilities: []string{"code", "cheap"}, ContextWindow: 8000},
		},
	}
	r, err := NewRouter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	mb := NewMemoryBreaker(BreakerPolicy{Threshold: 1, BaseCooldown: time.Minute, MaxCooldown: time.Minute})
	mb.RecordFailure("remote", string(KindServerError), 0) // remote OPEN
	r.Breaker = mb
	alts := r.Compatible("orig", nil)
	foundRemote := false
	for _, a := range alts {
		if a.Provider == "remote" {
			foundRemote = true
		}
	}
	if !foundRemote {
		t.Fatalf("Compatible must enumerate candidates without consuming breaker state: %+v", alts)
	}
	// The circuit remains OPEN; the actual Chat call is what enforces it.
	if ok, _, _ := mb.Allow("remote"); ok {
		t.Fatal("Compatible must not half-open the provider circuit")
	}
}

func TestCostCeilingRejectsEitherSideOverLimit(t *testing.T) {
	cfg := testCfg()
	cfg.Models = append(cfg.Models, Profile{Name: "skewed", Provider: "local", Capabilities: []string{"reasoning"}, CostPer1KIn: 2, CostPer1KOut: 0.1})
	r, err := NewRouter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range r.Eligible(Requirements{MaxCostPer1K: 1}) {
		if m.Name == "skewed" {
			t.Fatalf("model with input cost above ceiling must be excluded: %+v", m)
		}
	}
}

func TestPromptCompileStablePrefixAndDedup(t *testing.T) {
	stable := []PromptComponent{
		{ID: "z", Content: "second"},
		{ID: "a", Content: "first"},
		{ID: "dup", Content: "first"},
		{ID: "", Content: "ignored"},
		{ID: "empty", Content: "  "},
	}
	p1 := CompilePrompt(stable, "dynamic one")
	p2 := CompilePrompt([]PromptComponent{stable[1], stable[0]}, "dynamic two")
	if p1.StableText != p2.StableText || p1.StableHash != p2.StableHash {
		t.Fatalf("stable prefix must be deterministic and order-independent: %q vs %q", p1.StableText, p2.StableText)
	}
	if p1.DuplicatesRemoved != 1 || len(p1.Stable) != 2 {
		t.Fatalf("duplicate content not removed: %+v", p1)
	}
	if p1.Full != p1.StableText+"\n\n"+"dynamic one" {
		t.Fatalf("full prompt: %q", p1.Full)
	}
	if p1.StableTokensApprox == 0 {
		t.Fatal("stable token approximation must be reported")
	}
}

func TestProviderCacheControlOnlyForAnthropic(t *testing.T) {
	msgs := []Message{{Role: "system", Content: "stable"}, {Role: "user", Content: "dynamic"}}
	openai := requestMessages(Provider{Name: "o", PromptCache: "openai"}, msgs)
	if _, ok := openai[0].(Message); !ok {
		t.Fatalf("openai request must not inject cache_control: %#v", openai[0])
	}
	anth := requestMessages(Provider{Name: "a", PromptCache: "anthropic"}, msgs)
	m, ok := anth[0].(map[string]any)
	if !ok {
		t.Fatalf("anthropic system message must carry cache_control: %#v", anth[0])
	}
	out, _ := json.Marshal(m)
	if !strings.Contains(string(out), "cache_control") || !strings.Contains(string(out), "ephemeral") {
		t.Fatalf("cache_control missing: %s", out)
	}
	if _, isMsg := anth[1].(Message); !isMsg {
		t.Fatalf("user message must be unchanged: %#v", anth[1])
	}
}

func TestChatParsesOpenAICachedTokensAndCost(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":1000,"completion_tokens":100,"prompt_tokens_details":{"cached_tokens":400}}}`))
	}))
	defer ts.Close()
	cfg := testCfg()
	cfg.Providers[0].BaseURL = ts.URL + "/v1"
	cfg.Providers[0].PromptCache = "openai"
	cfg.Models[0].CostPer1KIn = 1
	cfg.Models[0].CostPer1KOut = 2
	cfg.Models[0].CacheCostPer1KIn = 0.25
	r, _ := NewRouter(cfg)
	res, err := r.Chat(context.Background(), "cheap-fast", []Message{{Role: "system", Content: "stable"}, {Role: "user", Content: "hi"}}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if !res.UsageMetricsReported || res.CachedPromptTokens != 400 {
		t.Fatalf("cache metrics not parsed: %+v", res)
	}
	// 600*1/1000 + 400*0.25/1000 + 100*2/1000 = 0.9
	if res.Cost < 0.899 || res.Cost > 0.901 {
		t.Fatalf("cost with cache pricing=%v want 0.9", res.Cost)
	}
	if res.CacheSavingsUSD < 0.299 || res.CacheSavingsUSD > 0.301 {
		t.Fatalf("savings=%v want 0.3", res.CacheSavingsUSD)
	}
	if res.CacheHitRatio < 0.399 || res.CacheHitRatio > 0.401 {
		t.Fatalf("hit ratio=%v want 0.4", res.CacheHitRatio)
	}
}

func TestChatWithoutCacheMetricsReportsNone(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":1000,"completion_tokens":100}}`))
	}))
	defer ts.Close()
	cfg := testCfg()
	cfg.Providers[0].BaseURL = ts.URL + "/v1"
	cfg.Models[0].CostPer1KIn = 1
	cfg.Models[0].CostPer1KOut = 2
	cfg.Models[0].CacheCostPer1KIn = 0.25
	r, _ := NewRouter(cfg)
	res, err := r.Chat(context.Background(), "cheap-fast", []Message{{Role: "user", Content: "hi"}}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if res.UsageMetricsReported || res.CachedPromptTokens != 0 || res.CacheHitRatio != 0 || res.CacheSavingsUSD != 0 {
		t.Fatalf("absent provider cache metrics must not be invented: %+v", res)
	}
	if res.Cost != 1.2 {
		t.Fatalf("cost=%v want 1.2", res.Cost)
	}
}

func TestChatParsesAnthropicCacheUsage(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":200,"completion_tokens":100,"cache_read_input_tokens":800,"cache_creation_input_tokens":100}}`))
	}))
	defer ts.Close()
	cfg := testCfg()
	cfg.Providers[0].BaseURL = ts.URL + "/v1"
	cfg.Providers[0].PromptCache = "anthropic"
	cfg.Models[0].CostPer1KIn = 1
	cfg.Models[0].CostPer1KOut = 2
	cfg.Models[0].CacheCostPer1KIn = 0.1
	r, _ := NewRouter(cfg)
	res, err := r.Chat(context.Background(), "cheap-fast", []Message{{Role: "system", Content: "stable"}, {Role: "user", Content: "hi"}}, 10)
	if err != nil {
		t.Fatal(err)
	}
	// total input = 200 uncached + 800 read + 100 creation = 1100
	if res.PromptTokens != 1100 || res.CacheReadTokens != 800 || res.CacheCreationTokens != 100 {
		t.Fatalf("anthropic usage mis-totaled: %+v", res)
	}
	// cost = (200+100)*1/1000 + 800*0.1/1000 + 100*2/1000 = 0.3+0.08+0.2 = 0.58
	if res.Cost < 0.579 || res.Cost > 0.581 {
		t.Fatalf("anthropic cost=%v want 0.58", res.Cost)
	}
	// savings on 800 read at 1.0 -> 0.1 = 0.72
	if res.CacheSavingsUSD < 0.719 || res.CacheSavingsUSD > 0.721 {
		t.Fatalf("savings=%v want 0.72", res.CacheSavingsUSD)
	}
	if res.CacheHitRatio < 0.727 || res.CacheHitRatio > 0.728 {
		t.Fatalf("hit ratio=%v want 800/1100", res.CacheHitRatio)
	}
}

func TestProviderPromptCacheValidation(t *testing.T) {
	cfg := testCfg()
	cfg.Providers[0].PromptCache = "moonshot"
	if _, err := NewRouter(cfg); err == nil {
		t.Fatal("unknown prompt_cache mode must be rejected")
	}
	cfg.Providers[0].PromptCache = "anthropic"
	if _, err := NewRouter(cfg); err != nil {
		t.Fatalf("anthropic prompt_cache must be accepted: %v", err)
	}
}

func TestCacheFieldsZeroVsAbsent(t *testing.T) {
	mk := func(body string) *Router {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(ts.Close)
		cfg := testCfg()
		cfg.Providers[0].BaseURL = ts.URL + "/v1"
		cfg.Models[0].CostPer1KIn = 1
		cfg.Models[0].CostPer1KOut = 2
		cfg.Models[0].CacheCostPer1KIn = 0.25
		r, err := NewRouter(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	// Explicit cached_tokens=0 is a reported miss, not an absent metric.
	miss, err := mk(`{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":1000,"completion_tokens":100,"prompt_tokens_details":{"cached_tokens":0}}}`).
		Chat(context.Background(), "cheap-fast", []Message{{Role: "user", Content: "hi"}}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if !miss.UsageMetricsReported || miss.CachedPromptTokens != 0 || miss.CacheHitRatio != 0 || miss.Cost != 1.2 {
		t.Fatalf("reported miss must be truthful: %+v", miss)
	}
	// Absent cache fields: not reported, cost unchanged.
	absent, err := mk(`{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":1000,"completion_tokens":100}}`).
		Chat(context.Background(), "cheap-fast", []Message{{Role: "user", Content: "hi"}}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if absent.UsageMetricsReported || absent.Cost != 1.2 {
		t.Fatalf("absent cache metrics must stay unreported: %+v", absent)
	}
}

func TestPromptComponentChangeInvalidatesStableHash(t *testing.T) {
	a := CompilePrompt([]PromptComponent{{ID: "instructions", Content: "v1"}, {ID: "skill:s", Content: "body"}}, "dyn")
	b := CompilePrompt([]PromptComponent{{ID: "instructions", Content: "v2"}, {ID: "skill:s", Content: "body"}}, "dyn")
	if a.StableHash == b.StableHash {
		t.Fatal("changing a stable component must change the stable hash")
	}
	c := CompilePrompt([]PromptComponent{{ID: "instructions", Content: "v1"}, {ID: "skill:s", Content: "body"}}, "other")
	if a.StableHash != c.StableHash || a.StableText != c.StableText {
		t.Fatal("changing only dynamic content must not change stable prefix/hash")
	}
}

func TestSecretsFileSetRefusesCorruptFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secrets.json")
	if err := os.WriteFile(path, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	sf := SecretsFile{Path: path}
	if err := sf.Set("KEY", "value"); err == nil {
		t.Fatal("must not overwrite a corrupt secrets file")
	}
	b, _ := os.ReadFile(path)
	if string(b) != "{corrupt" {
		t.Fatalf("corrupt secrets file was overwritten: %q", b)
	}
	// Fresh file succeeds with private permissions.
	fresh := filepath.Join(dir, "fresh.json")
	if err := (SecretsFile{Path: fresh}).Set("KEY", "value"); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(fresh)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("secrets permissions: %v err=%v", fi.Mode().Perm(), err)
	}
	if got := (SecretsFile{Path: fresh}).Get("KEY"); got != "value" {
		t.Fatalf("get=%q", got)
	}
}
