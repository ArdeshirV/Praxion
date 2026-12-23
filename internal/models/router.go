// Package models is the independent Model Router: provider-agnostic model
// profiles, capability matching, cost-aware routing with fallback, and an
// OpenAI-compatible chat client. Secrets are read from environment variables
// named in config; keys are never stored in configuration or journaled.
package models

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"praxion/internal/core"
	"praxion/internal/discovery"
)

// Profile describes one model offered by a provider.
type Profile struct {
	Name             string   `json:"name"`
	Provider         string   `json:"provider"`
	Capabilities     []string `json:"capabilities"` // e.g. reasoning, code, fast, cheap, long-context
	ContextWindow    int      `json:"context_window"`
	CostPer1KIn      float64  `json:"cost_per_1k_in"`
	CostPer1KOut     float64  `json:"cost_per_1k_out"`
	CacheCostPer1KIn float64  `json:"cache_cost_per_1k_in,omitempty"` // cached-input price; 0 = same as input
	MaxOutput        int      `json:"max_output,omitempty"`
}

// Provider is an OpenAI-compatible HTTP endpoint. APIKeyEnv names the
// environment variable holding the key; the key itself is never stored.
type Provider struct {
	Name        string `json:"name"`
	BaseURL     string `json:"base_url"`
	APIKeyEnv   string `json:"api_key_env"`
	PromptCache string `json:"prompt_cache,omitempty"` // "", "openai" or "anthropic"
}

// Config is the content of .praxion/models.json.
type Config struct {
	Providers []Provider `json:"providers"`
	Models    []Profile  `json:"models"`
}

// Requirements for routing a request to a model.
type Requirements struct {
	Capabilities []string `json:"capabilities,omitempty"`
	MinContext   int      `json:"min_context,omitempty"`
	MaxCostPer1K float64  `json:"max_cost_per_1k,omitempty"` // 0 = unbounded
}

// Router selects models deterministically.
type Router struct {
	Cfg        Config
	Secrets    SecretsFile
	Breaker    Breaker
	byProvider map[string]Provider
}

func NewRouter(cfg Config) (*Router, error) {
	if len(cfg.Models) == 0 {
		return nil, errors.New("no models configured")
	}
	byProvider := map[string]Provider{}
	for _, p := range cfg.Providers {
		if p.Name == "" || p.BaseURL == "" {
			return nil, fmt.Errorf("provider entry missing name or base_url")
		}
		if _, dup := byProvider[p.Name]; dup {
			return nil, fmt.Errorf("duplicate provider %q", p.Name)
		}
		switch strings.ToLower(strings.TrimSpace(p.PromptCache)) {
		case "", "openai", "anthropic":
		default:
			return nil, fmt.Errorf("provider %q: invalid prompt_cache %q (expected openai or anthropic)", p.Name, p.PromptCache)
		}
		byProvider[p.Name] = p
	}
	seen := map[string]bool{}
	for _, m := range cfg.Models {
		if m.Name == "" || m.Provider == "" {
			return nil, errors.New("model entry missing name or provider")
		}
		if seen[m.Name] {
			return nil, fmt.Errorf("duplicate model %q", m.Name)
		}
		seen[m.Name] = true
		if _, ok := byProvider[m.Provider]; !ok {
			return nil, fmt.Errorf("model %q references unknown provider %q", m.Name, m.Provider)
		}
	}
	return &Router{Cfg: cfg, Secrets: SecretsFile{}, Breaker: NewMemoryBreaker(DefaultBreakerPolicy()), byProvider: byProvider}, nil
}

// Compatible returns deterministic alternative profiles that can replace
// modelName: superset capabilities, context window at least as large, a
// different model, provider allowed by allow (nil allows all), and a provider
// whose circuit breaker permits a call. Ordered by cost/capability as Eligible.
func (r *Router) Compatible(modelName string, allow func(provider string) bool) []Profile {
	orig, _, err := r.Find(modelName)
	if err != nil {
		return nil
	}
	var out []Profile
	for _, m := range r.Eligible(Requirements{}) {
		if m.Name == orig.Name {
			continue
		}
		if !hasAll(m.Capabilities, orig.Capabilities) {
			continue
		}
		if m.ContextWindow < orig.ContextWindow {
			continue
		}
		if allow != nil && !allow(m.Provider) {
			continue
		}
		// Breaker state is enforced by Chat itself. Probing Allow() here would
		// consume the single half-open probe (or open a circuit) merely by
		// enumerating candidates, denying the actual call that follows.
		out = append(out, m)
	}
	return out
}

// Eligible returns fitting models ordered deterministically by cost (input +
// output per 1K), then capability count descending, then name.
func (r *Router) Eligible(req Requirements) []Profile {
	var out []Profile
	for _, m := range r.Cfg.Models {
		if m.ContextWindow < req.MinContext {
			continue
		}
		if req.MaxCostPer1K > 0 && (m.CostPer1KIn > req.MaxCostPer1K || m.CostPer1KOut > req.MaxCostPer1K) {
			continue
		}
		if !hasAll(m.Capabilities, req.Capabilities) {
			continue
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool {
		ci, cj := out[i].CostPer1KIn+out[i].CostPer1KOut, out[j].CostPer1KIn+out[j].CostPer1KOut
		if ci != cj {
			return ci < cj
		}
		if len(out[i].Capabilities) != len(out[j].Capabilities) {
			return len(out[i].Capabilities) > len(out[j].Capabilities)
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// Route returns the best eligible model and the remaining fallbacks.
func (r *Router) Route(req Requirements) (Profile, []Profile, error) {
	elig := r.Eligible(req)
	if len(elig) == 0 {
		return Profile{}, nil, fmt.Errorf("no model satisfies requirements: capabilities=%v min_context=%d max_cost_per_1k=%v",
			req.Capabilities, req.MinContext, req.MaxCostPer1K)
	}
	return elig[0], elig[1:], nil
}

// Find returns a model profile by name.
func (r *Router) Find(name string) (Profile, Provider, error) {
	for _, m := range r.Cfg.Models {
		if m.Name == name {
			return m, r.byProvider[m.Provider], nil
		}
	}
	return Profile{}, Provider{}, fmt.Errorf("model %q not configured", name)
}

// Message is one chat message.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// ChatResult is the outcome of one model call with usage and cost.
type ChatResult struct {
	Model                string  `json:"model"`
	Content              string  `json:"content"`
	PromptTokens         int     `json:"prompt_tokens"`
	CompletionTokens     int     `json:"completion_tokens"`
	Cost                 float64 `json:"cost"`
	LatencyMillis        int64   `json:"latency_ms"`
	CachedPromptTokens   int     `json:"cached_prompt_tokens,omitempty"`
	CacheCreationTokens  int     `json:"cache_creation_tokens,omitempty"`
	CacheReadTokens      int     `json:"cache_read_tokens,omitempty"`
	CacheHitRatio        float64 `json:"cache_hit_ratio,omitempty"`
	CacheSavingsUSD      float64 `json:"cache_savings_usd,omitempty"`
	ResponseModel        string  `json:"response_model,omitempty"`
	UsageReported        bool    `json:"usage_reported,omitempty"`
	StablePromptHash     string  `json:"stable_prompt_hash,omitempty"`
	UsageMetricsReported bool    `json:"usage_metrics_reported,omitempty"`
}

// usage is the provider-reported token usage across OpenAI-compatible and
// Anthropic-style cache fields. Missing fields stay zero: absent provider
// metrics are never invented.
type usage struct {
	PromptTokens        *int `json:"prompt_tokens"`
	CompletionTokens    *int `json:"completion_tokens"`
	PromptTokensDetails struct {
		// Pointer distinguishes an explicit zero (reported) from an absent field.
		CachedTokens *int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CacheCreationInputTokens *int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     *int `json:"cache_read_input_tokens"`
}

func (u usage) promptTokens() int     { return intVal(u.PromptTokens) }
func (u usage) completionTokens() int { return intVal(u.CompletionTokens) }
func (u usage) usageReported() bool {
	return u.PromptTokens != nil || u.CompletionTokens != nil
}

func intVal(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

func (u usage) anthropicCacheFields() bool {
	return u.CacheReadInputTokens != nil || u.CacheCreationInputTokens != nil
}

func (u usage) cachedTokens() (cached, creation, read int) {
	return intVal(u.PromptTokensDetails.CachedTokens), intVal(u.CacheCreationInputTokens), intVal(u.CacheReadInputTokens)
}

func (u usage) metricsReported() bool {
	return u.PromptTokensDetails.CachedTokens != nil || u.CacheReadInputTokens != nil || u.CacheCreationInputTokens != nil
}

// Chat calls an OpenAI-compatible /chat/completions endpoint. The API key is
// resolved from the provider's configured environment variable and sent as a
// bearer token; it is never logged or persisted.
func (r *Router) Chat(ctx context.Context, modelName string, messages []Message, maxTokens int) (ChatResult, error) {
	profile, provider, err := r.Find(modelName)
	if err != nil {
		return ChatResult{}, err
	}
	if r.Breaker != nil {
		if allowed, wait, state := r.Breaker.Allow(provider.Name); !allowed {
			return ChatResult{}, breakerFailure(provider.Name, modelName, state, wait)
		}
	}
	res, err := r.chatOnce(ctx, profile, provider, modelName, messages, maxTokens)
	if r.Breaker != nil {
		if err == nil {
			r.Breaker.RecordSuccess(provider.Name)
		} else if f := AsFailure(err); f != nil {
			r.Breaker.RecordFailure(provider.Name, string(f.Kind), f.RetryAfter)
		}
	}
	return res, err
}

func (r *Router) chatOnce(ctx context.Context, profile Profile, provider Provider, modelName string, messages []Message, maxTokens int) (ChatResult, error) {
	key := r.key(provider)
	if provider.APIKeyEnv != "" && key == "" {
		return ChatResult{}, credentialMissing(provider.Name, fmt.Sprintf("provider %s: no credential found in $%s or secrets file", provider.Name, provider.APIKeyEnv))
	}
	reqBody := map[string]any{
		"model":    profile.Name,
		"messages": requestMessages(provider, messages),
	}
	if maxTokens > 0 {
		reqBody["max_tokens"] = maxTokens
	}
	b, err := json.Marshal(reqBody)
	if err != nil {
		return ChatResult{}, err
	}
	if err := checkContextWindow(profile, provider, modelName, messages); err != nil {
		return ChatResult{}, err
	}
	url := joinURL(provider.BaseURL, "/chat/completions")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return ChatResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	client := &http.Client{Timeout: 120 * time.Second}
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return ChatResult{}, providerRequestFailure(provider.Name, modelName,
			fmt.Sprintf("model %s: request failed: %v", modelName, err), err)
	}
	defer resp.Body.Close()
	retryAfter := RetryAfterSeconds(resp.Header.Get("Retry-After"))
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		f := providerRequestFailure(provider.Name, modelName,
			fmt.Sprintf("model %s: read response body: %v", modelName, err), err)
		// The connection broke while receiving the response: whether the
		// provider finished processing is unestablished. Reconcile before
		// retrying; never blind-retry the same request.
		f.Retryable = false
		f.Kind = KindConnection
		return ChatResult{}, f
	}
	if resp.StatusCode != http.StatusOK {
		excerpt := string(body)
		if len(excerpt) > 300 {
			excerpt = excerpt[:300]
		}
		return ChatResult{}, providerHTTPFailure(provider.Name, modelName,
			fmt.Sprintf("model %s: provider returned HTTP %d: %s", modelName, resp.StatusCode, excerpt),
			resp.StatusCode, retryAfter, excerpt)
	}
	var parsed struct {
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage usage `json:"usage"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return ChatResult{}, unknownFailure(provider.Name, modelName,
			fmt.Sprintf("model %s: invalid provider response: %v", modelName, err), err)
	}
	if len(parsed.Choices) == 0 {
		return ChatResult{}, noChoicesFailure(provider.Name, modelName,
			fmt.Sprintf("model %s: provider returned no choices", modelName))
	}
	content := parsed.Choices[0].Message.Content
	if parsed.Choices[0].FinishReason == "length" {
		// Output-token limit reached before completion: the partial response
		// is preserved on the Failure for continuation; it must not be
		// treated as a completed response.
		f := outputLimitFailure(provider.Name, modelName, content)
		f.RetryAfter = retryAfter
		return ChatResult{}, f
	}
	res := ChatResult{
		Model:                modelName,
		ResponseModel:        parsed.Model,
		Content:              content,
		PromptTokens:         parsed.Usage.promptTokens(),
		CompletionTokens:     parsed.Usage.completionTokens(),
		LatencyMillis:        time.Since(start).Milliseconds(),
		UsageMetricsReported: parsed.Usage.metricsReported(),
		UsageReported:        parsed.Usage.usageReported(),
	}
	applyUsageCost(&res, parsed.Usage, profile)
	res.StablePromptHash = stableHashOf(messages)
	return res, nil
}

// applyUsageCost computes cost from provider-reported usage, applying a lower
// cache-input price only when the provider reports cached tokens and the
// profile defines a cache price. Cost is never reduced on guessed hits.
func applyUsageCost(res *ChatResult, u usage, profile Profile) {
	cached, creation, read := u.cachedTokens()
	anthropicStyle := u.anthropicCacheFields()
	res.CacheCreationTokens, res.CacheReadTokens = creation, read
	// Anthropic reports prompt_tokens excluding cache reads/creation; include
	// them in the total input so token counts and cost cover the whole prompt.
	if anthropicStyle {
		res.PromptTokens += read + creation
	}
	// Cache hits (not cache creation) receive the discounted cache-input price.
	hitTokens := cached
	if anthropicStyle {
		hitTokens = read
	}
	if hitTokens < 0 {
		hitTokens = 0
	}
	res.CachedPromptTokens = hitTokens
	baseIn := float64(res.PromptTokens) / 1000 * profile.CostPer1KIn
	res.Cost = baseIn + float64(res.CompletionTokens)/1000*profile.CostPer1KOut
	if res.PromptTokens > 0 && hitTokens > 0 {
		ratio := float64(hitTokens) / float64(res.PromptTokens)
		if ratio > 1 {
			ratio = 1
		}
		res.CacheHitRatio = ratio
	}
	if hitTokens > 0 && profile.CacheCostPer1KIn > 0 && profile.CacheCostPer1KIn < profile.CostPer1KIn {
		uncached := res.PromptTokens - hitTokens
		if uncached < 0 {
			uncached = 0
		}
		discountedIn := float64(uncached)/1000*profile.CostPer1KIn + float64(hitTokens)/1000*profile.CacheCostPer1KIn
		savings := baseIn - discountedIn
		if savings < 0 {
			savings = 0
		}
		res.CacheSavingsUSD = savings
		res.Cost = discountedIn + float64(res.CompletionTokens)/1000*profile.CostPer1KOut
	}
}

// requestMessages prepares wire messages. Provider-specific cache controls are
// added only for providers configured to accept them (currently Anthropic's
// explicit cache_control on the stable system prompt). OpenAI-compatible
// automatic prefix caching needs no request field; cached_tokens is read from
// usage when the provider reports it.
func requestMessages(provider Provider, messages []Message) []any {
	out := make([]any, 0, len(messages))
	mode := ProviderCacheMode(provider)
	for _, m := range messages {
		if mode == "anthropic" && m.Role == "system" && m.Content != "" {
			out = append(out, map[string]any{
				"role": "system",
				"content": []map[string]any{{
					"type": "text", "text": m.Content,
					"cache_control": map[string]string{"type": "ephemeral"},
				}},
			})
			continue
		}
		out = append(out, m)
	}
	return out
}

// stableHashOf fingerprints system/stable messages for diagnostics.
func stableHashOf(messages []Message) string {
	var sb strings.Builder
	for _, m := range messages {
		if m.Role == "system" {
			sb.WriteString(m.Content)
			sb.WriteByte(0)
		}
	}
	if sb.Len() == 0 {
		return ""
	}
	return HashPromptContent(sb.String())
}

// checkContextWindow refuses to dispatch a payload that already exceeds the
// model's context window instead of waiting for the provider to reject it.
// Rough estimate: 4 bytes per token.
func checkContextWindow(profile Profile, provider Provider, modelName string, messages []Message) error {
	if profile.ContextWindow <= 0 {
		return nil
	}
	var approx int
	for _, m := range messages {
		approx += len(m.Content) / 4
	}
	if approx > profile.ContextWindow {
		return contextExhausted(provider.Name, modelName,
			fmt.Sprintf("model %s: request context ~%d tokens exceeds context window %d", modelName, approx, profile.ContextWindow))
	}
	return nil
}

// ChatStream calls an OpenAI-compatible /chat/completions endpoint with
// stream=true and invokes onChunk for each content delta.
func (r *Router) ChatStream(ctx context.Context, modelName string, messages []Message, maxTokens int, onChunk func(string)) error {
	profile, provider, err := r.Find(modelName)
	if err != nil {
		return err
	}
	if r.Breaker != nil {
		if allowed, wait, state := r.Breaker.Allow(provider.Name); !allowed {
			return breakerFailure(provider.Name, modelName, state, wait)
		}
	}
	err = r.chatStreamOnce(ctx, profile, provider, modelName, messages, maxTokens, onChunk)
	if r.Breaker != nil {
		if err == nil {
			r.Breaker.RecordSuccess(provider.Name)
		} else if f := AsFailure(err); f != nil {
			r.Breaker.RecordFailure(provider.Name, string(f.Kind), f.RetryAfter)
		}
	}
	return err
}

func (r *Router) chatStreamOnce(ctx context.Context, profile Profile, provider Provider, modelName string, messages []Message, maxTokens int, onChunk func(string)) error {
	key := r.key(provider)
	if provider.APIKeyEnv != "" && key == "" {
		return credentialMissing(provider.Name, fmt.Sprintf("provider %s: no credential found in $%s or secrets file", provider.Name, provider.APIKeyEnv))
	}
	if err := checkContextWindow(profile, provider, modelName, messages); err != nil {
		return err
	}
	reqBody := map[string]any{
		"model":    profile.Name,
		"messages": requestMessages(provider, messages),
		"stream":   true,
	}
	if maxTokens > 0 {
		reqBody["max_tokens"] = maxTokens
	}
	b, err := json.Marshal(reqBody)
	if err != nil {
		return err
	}
	url := joinURL(provider.BaseURL, "/chat/completions")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	client := &http.Client{Timeout: 120 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return providerRequestFailure(provider.Name, modelName,
			fmt.Sprintf("model %s: request failed: %v", modelName, err), err)
	}
	defer resp.Body.Close()
	retryAfter := RetryAfterSeconds(resp.Header.Get("Retry-After"))
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
		excerpt := string(body)
		if len(excerpt) > 300 {
			excerpt = excerpt[:300]
		}
		return providerHTTPFailure(provider.Name, modelName,
			fmt.Sprintf("model %s: provider returned HTTP %d: %s", modelName, resp.StatusCode, excerpt),
			resp.StatusCode, retryAfter, excerpt)
	}

	scanner := &sseScanner{r: resp.Body, maxBuf: 1024 * 1024}
	finishReason := ""
	doneMarker := false
	lastSeq := -1
	seqGap := false
	var received []string
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			doneMarker = true
			break
		}
		var parsed struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
				FinishReason string `json:"finish_reason"`
				Index        int    `json:"index"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(data), &parsed); err != nil {
			continue
		}
		if len(parsed.Choices) > 0 {
			ch := parsed.Choices[0]
			idx := ch.Index
			if idx > 0 {
				if lastSeq >= 0 && idx != lastSeq+1 {
					seqGap = true
				}
				lastSeq = idx
			}
			if ch.Delta.Content != "" {
				onChunk(ch.Delta.Content)
				received = append(received, ch.Delta.Content)
			}
			if ch.FinishReason != "" {
				finishReason = ch.FinishReason
			}
		}
	}
	if err := scanner.Err(); err != nil {
		f := providerRequestFailure(provider.Name, modelName,
			fmt.Sprintf("model %s: stream error: %v", modelName, err), err)
		f.RetryAfter = retryAfter
		// The stream broke mid-response: chunks already emitted are valid, but
		// whether the provider finished processing is unestablished. Do not
		// blind-retry the same request; reconcile before retrying.
		f.Retryable = false
		f.Kind = KindConnection
		return f
	}
	if finishReason == "length" {
		// The stream delivered chunks but stopped at the token limit: chunks
		// already emitted are valid; the response is incomplete. Recovery is
		// continuation, not a blind retry of the same request.
		f := truncationFailure(provider.Name, modelName, strings.Join(received, ""))
		f.RetryAfter = retryAfter
		return f
	}
	if !doneMarker {
		// Missing final stream marker: the response ended without [DONE]. The
		// chunks received are preserved, but completion is unestablished; the
		// provider may still have been processing. Reconcile before retrying.
		f := missingMarkerFailure(provider.Name, modelName, strings.Join(received, ""))
		f.RetryAfter = retryAfter
		return f
	}
	if seqGap {
		// A sequence gap means chunks may be missing: do not treat the
		// assembled response as complete or ordered.
		f := seqGapFailure(provider.Name, modelName, strings.Join(received, ""))
		f.RetryAfter = retryAfter
		return f
	}
	return nil
}

// sseScanner is a bounded scanner for Server-Sent Events lines.
type sseScanner struct {
	r       io.Reader
	buf     []byte
	maxBuf  int
	err     error
	line    string
	scanner *bufio.Scanner
}

func (s *sseScanner) Scan() bool {
	if s.scanner == nil {
		s.scanner = bufio.NewScanner(s.r)
		s.scanner.Buffer(make([]byte, 64*1024), s.maxBuf)
	}
	if !s.scanner.Scan() {
		s.err = s.scanner.Err()
		return false
	}
	s.line = s.scanner.Text()
	return true
}

func (s *sseScanner) Text() string {
	return s.line
}

func (s *sseScanner) Err() error {
	return s.err
}

func joinURL(base, path string) string {
	for len(base) > 0 && base[len(base)-1] == '/' {
		base = base[:len(base)-1]
	}
	return base + path
}

func hasAll(have, need []string) bool {
	if len(need) == 0 {
		return true
	}
	set := map[string]bool{}
	for _, h := range have {
		set[h] = true
	}
	for _, n := range need {
		if !set[n] {
			return false
		}
	}
	return true
}

// SecretsFile is an optional path to a JSON file of provider keys keyed by
// the provider's api_key_env name. Environment variables take precedence.
type SecretsFile struct {
	Path string
}

func (s SecretsFile) Get(name string) string {
	if name == "" {
		return ""
	}
	if v := os.Getenv(name); v != "" {
		return v
	}
	if s.Path == "" {
		return ""
	}
	b, err := os.ReadFile(s.Path)
	if err != nil {
		return ""
	}
	var m map[string]string
	if json.Unmarshal(b, &m) != nil {
		return ""
	}
	return m[name]
}

func (s SecretsFile) Set(name, value string) error {
	if s.Path == "" {
		return fmt.Errorf("secrets file path is required")
	}
	if name == "" {
		return fmt.Errorf("secret name is required")
	}
	m := map[string]string{}
	if b, err := os.ReadFile(s.Path); err == nil {
		if uerr := json.Unmarshal(b, &m); uerr != nil {
			// Refuse to overwrite a corrupt secrets file: silently starting
			// with an empty map would erase every other stored credential.
			return fmt.Errorf("secrets file %s is not valid JSON: %w", s.Path, uerr)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	m[name] = value
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o700); err != nil {
		return err
	}
	tmp := s.Path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.Path)
}

// key resolves a provider key: configured env var, then secrets file. An
// empty api_key_env means the provider expects no key.
func (r *Router) key(provider Provider) string {
	if provider.APIKeyEnv == "" {
		return ""
	}
	return r.Secrets.Get(provider.APIKeyEnv)
}

// doJSON performs an authenticated JSON request to the provider and decodes
// the response into out. Error messages never include credentials.
func (r *Router) doJSON(ctx context.Context, provider Provider, path string, reqBody any, out any) error {
	key := r.key(provider)
	if provider.APIKeyEnv != "" && key == "" {
		return credentialMissing(provider.Name, fmt.Sprintf("provider %s: no credential found in $%s or secrets file", provider.Name, provider.APIKeyEnv))
	}
	var body io.Reader = http.NoBody
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, joinURL(provider.BaseURL, path), body)
	if reqBody == nil {
		req, err = http.NewRequestWithContext(ctx, http.MethodGet, joinURL(provider.BaseURL, path), nil)
	}
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	client := &http.Client{Timeout: 120 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return providerRequestFailure(provider.Name, provider.Name,
			fmt.Sprintf("provider %s: request failed: %v", provider.Name, err), err)
	}
	defer resp.Body.Close()
	retryAfter := RetryAfterSeconds(resp.Header.Get("Retry-After"))
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
	if err != nil {
		f := providerRequestFailure(provider.Name, provider.Name,
			fmt.Sprintf("provider %s: read response body: %v", provider.Name, err), err)
		f.Retryable = false
		f.Kind = KindConnection
		return f
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		excerpt := string(b)
		if len(excerpt) > 200 {
			excerpt = excerpt[:200]
		}
		return providerHTTPFailure(provider.Name, provider.Name,
			fmt.Sprintf("provider %s: HTTP %d: %s", provider.Name, resp.StatusCode, excerpt),
			resp.StatusCode, retryAfter, excerpt)
	}
	if err := json.Unmarshal(b, out); err != nil {
		return unknownFailure(provider.Name, provider.Name,
			fmt.Sprintf("provider %s: invalid response: %v", provider.Name, err), err)
	}
	return nil
}

// DiscoverModels calls the provider's OpenAI-compatible GET /models endpoint
// and returns the available model ids.
func (r *Router) DiscoverModels(ctx context.Context, providerName string) ([]string, error) {
	provider, ok := r.byProvider[providerName]
	if !ok {
		return nil, fmt.Errorf("unknown provider %q", providerName)
	}
	var parsed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := r.doJSON(ctx, provider, "/models", nil, &parsed); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(parsed.Data))
	for _, m := range parsed.Data {
		if m.ID != "" {
			ids = append(ids, m.ID)
		}
	}
	return ids, nil
}

// Probe checks provider reachability and credentials.
func (r *Router) Probe(ctx context.Context, providerName string) (int, error) {
	ids, err := r.DiscoverModels(ctx, providerName)
	if err != nil {
		return 0, err
	}
	return len(ids), nil
}

// StructuredOutputRequest represents a request for structured JSON output.
type StructuredOutputRequest struct {
	SystemPrompt string  `json:"system_prompt"`
	UserPrompt   string  `json:"user_prompt"`
	Schema       string  `json:"schema"`      // JSON Schema for response
	Model        string  `json:"model"`       // Model to use
	MaxTokens    int     `json:"max_tokens"`  // Max output tokens
	Temperature  float64 `json:"temperature"` // Temperature (0.0-1.0)
}

// StructuredOutput calls the model with a JSON schema constraint and returns parsed result.
func (r *Router) StructuredOutput(ctx context.Context, req StructuredOutputRequest, out any) (ChatResult, error) {
	_, provider, err := r.Find(req.Model)
	if err != nil {
		return ChatResult{}, err
	}
	if r.Breaker != nil {
		if allowed, wait, state := r.Breaker.Allow(provider.Name); !allowed {
			return ChatResult{}, breakerFailure(provider.Name, req.Model, state, wait)
		}
	}
	res, err := r.structuredOnce(ctx, req, out)
	if r.Breaker != nil {
		if err == nil {
			r.Breaker.RecordSuccess(provider.Name)
		} else if f := AsFailure(err); f != nil {
			r.Breaker.RecordFailure(provider.Name, string(f.Kind), f.RetryAfter)
		}
	}
	return res, err
}

func (r *Router) structuredOnce(ctx context.Context, req StructuredOutputRequest, out any) (ChatResult, error) {
	profile, provider, err := r.Find(req.Model)
	if err != nil {
		return ChatResult{}, err
	}
	key := r.key(provider)
	if provider.APIKeyEnv != "" && key == "" {
		return ChatResult{}, credentialMissing(provider.Name, fmt.Sprintf("provider %s: no credential found in $%s or secrets file", provider.Name, provider.APIKeyEnv))
	}
	if err := checkContextWindow(profile, provider, req.Model, []Message{
		{Role: "system", Content: req.SystemPrompt},
		{Role: "user", Content: req.UserPrompt},
	}); err != nil {
		return ChatResult{}, err
	}

	// Build request with response_format for structured output
	reqBody := map[string]any{
		"model": profile.Name,
		"messages": requestMessages(provider, []Message{
			{Role: "system", Content: req.SystemPrompt},
			{Role: "user", Content: req.UserPrompt},
		}),
		"response_format": map[string]string{
			"type": "json_object",
		},
		"temperature": req.Temperature,
	}
	if req.MaxTokens > 0 {
		reqBody["max_tokens"] = req.MaxTokens
	}

	b, err := json.Marshal(reqBody)
	if err != nil {
		return ChatResult{}, err
	}

	url := joinURL(provider.BaseURL, "/chat/completions")
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return ChatResult{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if key != "" {
		httpReq.Header.Set("Authorization", "Bearer "+key)
	}

	client := &http.Client{Timeout: 120 * time.Second}
	start := time.Now()
	resp, err := client.Do(httpReq)
	if err != nil {
		return ChatResult{}, providerRequestFailure(provider.Name, req.Model,
			fmt.Sprintf("model %s: request failed: %v", req.Model, err), err)
	}
	defer resp.Body.Close()

	retryAfter := RetryAfterSeconds(resp.Header.Get("Retry-After"))
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		f := providerRequestFailure(provider.Name, req.Model,
			fmt.Sprintf("model %s: read response body: %v", req.Model, err), err)
		f.Retryable = false
		f.Kind = KindConnection
		return ChatResult{}, f
	}

	if resp.StatusCode != http.StatusOK {
		excerpt := string(body)
		if len(excerpt) > 300 {
			excerpt = excerpt[:300]
		}
		return ChatResult{}, providerHTTPFailure(provider.Name, req.Model,
			fmt.Sprintf("model %s: provider returned HTTP %d: %s", req.Model, resp.StatusCode, excerpt),
			resp.StatusCode, retryAfter, excerpt)
	}

	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage usage `json:"usage"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return ChatResult{}, unknownFailure(provider.Name, req.Model,
			fmt.Sprintf("model %s: invalid provider response: %v", req.Model, err), err)
	}
	if len(parsed.Choices) == 0 {
		return ChatResult{}, noChoicesFailure(provider.Name, req.Model,
			fmt.Sprintf("model %s: provider returned no choices", req.Model))
	}

	content := parsed.Choices[0].Message.Content
	if parsed.Choices[0].FinishReason == "length" {
		f := outputLimitFailure(provider.Name, req.Model, content)
		f.RetryAfter = retryAfter
		return ChatResult{}, f
	}
	if err := json.Unmarshal([]byte(content), out); err != nil {
		f := malformedFailure(provider.Name, req.Model,
			fmt.Sprintf("model %s: failed to parse structured output: %v\ncontent: %s", req.Model, err, content), err)
		f.RetryAfter = retryAfter
		return ChatResult{}, f
	}

	res := ChatResult{
		Model:                req.Model,
		Content:              content,
		PromptTokens:         parsed.Usage.promptTokens(),
		CompletionTokens:     parsed.Usage.completionTokens(),
		LatencyMillis:        time.Since(start).Milliseconds(),
		UsageMetricsReported: parsed.Usage.metricsReported(),
		UsageReported:        parsed.Usage.usageReported(),
	}
	applyUsageCost(&res, parsed.Usage, profile)
	res.StablePromptHash = stableHashOf([]Message{{Role: "system", Content: req.SystemPrompt}})
	return res, nil
}

// DiscoverWork uses the model to discover project work items.
func (r *Router) DiscoverWork(ctx context.Context, modelName, projectContext, observations string) ([]discovery.DiscoveryItem, ChatResult, error) {
	schema := `{
		"type": "object",
		"properties": {
			"items": {
				"type": "array",
				"items": {
					"type": "object",
					"properties": {
						"id": {"type": "string"},
						"title": {"type": "string"},
						"description": {"type": "string"},
						"category": {"type": "string", "enum": ["requirement", "defect", "improvement", "integration", "risk", "technical_debt", "documentation", "testing", "security", "performance"]},
						"observations": {"type": "array", "items": {"type": "string"}},
						"evidence_refs": {"type": "array", "items": {"type": "string"}},
						"confidence": {"type": "number", "minimum": 0, "maximum": 1},
						"impact": {"type": "string", "enum": ["LOW", "MEDIUM", "HIGH", "CRITICAL"]},
						"risk": {"type": "string", "enum": ["LOW", "MEDIUM", "HIGH"]},
						"dependencies": {"type": "array", "items": {"type": "string"}},
						"suggested_resolution": {"type": "string"},
						"acceptance_criteria": {"type": "array", "items": {"type": "string"}},
						"estimated_effort": {"type": "string"}
					},
					"required": ["id", "title", "description", "category", "observations", "confidence", "impact", "risk"]
				}
			}
		},
		"required": ["items"]
	}`

	systemPrompt := `You are a senior software engineer analyzing a project to discover meaningful work.
Return ONLY valid JSON matching the schema. Each item must have a unique ID.
Categories: requirement, defect, improvement, integration, risk, technical_debt, documentation, testing, security, performance.
Impact: LOW, MEDIUM, HIGH, CRITICAL. Risk: LOW, MEDIUM, HIGH.
Confidence: 0.0-1.0 based on evidence strength.
Be specific and actionable. Do not invent work without evidence.`

	userPrompt := fmt.Sprintf(`Project Context:
%s

Observations:
%s

Discover meaningful work items. Each item must be grounded in the observations.`, projectContext, observations)

	var result struct {
		Items []discovery.DiscoveryItem `json:"items"`
	}
	chatRes, err := r.StructuredOutput(ctx, StructuredOutputRequest{
		SystemPrompt: systemPrompt,
		UserPrompt:   userPrompt,
		Schema:       schema,
		Model:        modelName,
		MaxTokens:    4000,
		Temperature:  0.1,
	}, &result)
	if err != nil {
		return nil, ChatResult{}, err
	}
	now := time.Now().UTC()
	for i := range result.Items {
		result.Items[i].ProposedAt = now
		result.Items[i].ProposedBy = modelName
		result.Items[i].Status = discovery.DiscStatusProposed
		if result.Items[i].ID == "" {
			result.Items[i].ID = core.ID("disc")
		}
	}
	return result.Items, chatRes, nil
}

// PrioritizeItems asks the model to prioritize discovery items.
func (r *Router) PrioritizeItems(ctx context.Context, modelName string, items []discovery.DiscoveryItem, projectGoal string, constraints []string) ([]discovery.PrioritizationResult, ChatResult, error) {
	schema := `{
		"type": "object",
		"properties": {
			"results": {
				"type": "array",
				"items": {
					"type": "object",
					"properties": {
						"item_id": {"type": "string"},
						"priority": {"type": "integer", "minimum": 1},
						"score": {"type": "number", "minimum": 0, "maximum": 1},
						"rationale": {"type": "string"},
						"dependencies": {"type": "array", "items": {"type": "string"}}
					},
					"required": ["item_id", "priority", "score", "rationale"]
				}
			}
		},
		"required": ["results"]
	}`

	itemsJSON, _ := json.MarshalIndent(items, "", "  ")
	constraintsStr := ""
	if len(constraints) > 0 {
		constraintsStr = "\nConstraints:\n- " + strings.Join(constraints, "\n- ")
	}

	systemPrompt := `You are a project manager prioritizing work items.
Return ONLY valid JSON matching the schema. Priority 1 = highest.
Score 0.0-1.0 composite. Consider: alignment with goal, impact, risk, dependencies, effort, constraints.
Rationale must be specific. Dependencies are other item IDs that must come first.`

	userPrompt := fmt.Sprintf(`Project Goal: %s%s

Work Items:
%s

Prioritize these items.`, projectGoal, constraintsStr, string(itemsJSON))

	var result struct {
		Results []discovery.PrioritizationResult `json:"results"`
	}
	chatRes, err := r.StructuredOutput(ctx, StructuredOutputRequest{
		SystemPrompt: systemPrompt,
		UserPrompt:   userPrompt,
		Schema:       schema,
		Model:        modelName,
		MaxTokens:    3000,
		Temperature:  0.1,
	}, &result)
	if err != nil {
		return nil, ChatResult{}, err
	}
	return result.Results, chatRes, nil
}

// DecomposeWork asks the model to decompose a complex item into subprojects.
func (r *Router) DecomposeWork(ctx context.Context, modelName string, item discovery.DiscoveryItem, projectContext string) (discovery.DecompositionRecommendation, ChatResult, error) {
	schema := `{
		"type": "object",
		"properties": {
			"item_id": {"type": "string"},
			"subproject_count": {"type": "integer", "minimum": 1},
			"subprojects": {
				"type": "array",
				"items": {
					"type": "object",
					"properties": {
						"name": {"type": "string"},
						"objective": {"type": "string"},
						"scope": {"type": "string"},
						"deliverables": {"type": "array", "items": {"type": "string"}},
						"capabilities": {"type": "array", "items": {"type": "string"}},
						"risk": {"type": "string", "enum": ["R0", "R1", "R2", "R3"]}
					},
					"required": ["name", "objective", "scope", "deliverables", "capabilities", "risk"]
				}
			},
			"dependencies": {
				"type": "array",
				"items": {
					"type": "object",
					"properties": {
						"from": {"type": "string"},
						"to": {"type": "string"},
						"type": {"type": "string", "enum": ["Dependent", "ResourceCoupled", "WorkspaceCoupled", "IntegrationCoupled"]},
						"reason": {"type": "string"}
					},
					"required": ["from", "to", "type", "reason"]
				}
			},
			"parallel_groups": {
				"type": "array",
				"items": {"type": "array", "items": {"type": "string"}}
			},
			"rationale": {"type": "string"}
		},
		"required": ["item_id", "subproject_count", "subprojects", "dependencies", "parallel_groups", "rationale"]
	}`

	systemPrompt := `You are a software architect decomposing complex work into subprojects.
Return ONLY valid JSON matching the schema.
Subprojects must be independently executable with clear interfaces.
Risk: R0 (read-only), R1 (reversible local), R2 (significant side effects), R3 (irreversible/external).
Dependencies types: Dependent (prerequisite), ResourceCoupled (shared resources), WorkspaceCoupled (overlapping files), IntegrationCoupled (cross-subproject task deps).
Parallel groups are subproject names that can execute concurrently.`

	userPrompt := fmt.Sprintf(`Project Context:
%s

Work Item to Decompose:
Title: %s
Description: %s
Category: %s
Impact: %s
Risk: %s

Decompose into 2-5 subprojects with clear boundaries and dependencies.`, projectContext, item.Title, item.Description, item.Category, item.Impact, item.Risk)

	var result discovery.DecompositionRecommendation
	chatRes, err := r.StructuredOutput(ctx, StructuredOutputRequest{
		SystemPrompt: systemPrompt,
		UserPrompt:   userPrompt,
		Schema:       schema,
		Model:        modelName,
		MaxTokens:    3000,
		Temperature:  0.1,
	}, &result)
	if err != nil {
		return discovery.DecompositionRecommendation{}, ChatResult{}, err
	}
	result.ItemID = item.ID
	return result, chatRes, nil
}

// FixProposal is a model-proposed set of full-file replacements to fix a
// defect. It is untrusted output: the engine validates paths and contents
// before applying anything.
type FixProposal struct {
	Rationale string `json:"rationale"`
	Edits     []struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	} `json:"edits"`
}

// ProposeFix asks the model for full-file replacements that fix a described
// problem, given the current content of the relevant files.
func (r *Router) ProposeFix(ctx context.Context, modelName, problem, files string) (FixProposal, ChatResult, error) {
	schema := `{"type":"object","properties":{"rationale":{"type":"string"},"edits":{"type":"array","items":{"type":"object","properties":{"path":{"type":"string"},"content":{"type":"string"}},"required":["path","content"]}}},"required":["rationale","edits"]}`
	systemPrompt := `You are a senior engineer fixing a defect.
Return ONLY valid JSON: {"rationale":"...","edits":[{"path":"relative/path.go","content":"FULL new file content"}]}
Rules:
- Only edit existing files listed in the provided files; patch them minimally.
- Use workspace-relative paths.
- Do not change unrelated behavior.
- Do not add dependencies unless listed.
- Return the complete new content of each edited file.`
	userPrompt := fmt.Sprintf("Problem:\n%s\n\nFiles (current content):\n%s", problem, files)
	var result FixProposal
	chatRes, err := r.StructuredOutput(ctx, StructuredOutputRequest{
		SystemPrompt: systemPrompt,
		UserPrompt:   userPrompt,
		Schema:       schema,
		Model:        modelName,
		MaxTokens:    4000,
		Temperature:  0.0,
	}, &result)
	if err != nil {
		return FixProposal{}, ChatResult{}, err
	}
	return result, chatRes, nil
}
