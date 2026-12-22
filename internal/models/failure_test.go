package models

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func failRouter(t *testing.T, status int, body string, retryAfter string, finishReason string) *Router {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(ts.Close)
	cfg := testCfg()
	cfg.Providers[0].BaseURL = ts.URL + "/v1"
	r, err := NewRouter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestFailureClassificationStatusCodes(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		body      string
		wantClass FailureClass
		wantKind  FailureKind
		wantRetry bool
	}{
		{"unauthorized", 401, "bad key", ClassPermanent, KindAuth, false},
		{"forbidden", 403, "nope", ClassPermanent, KindAuth, false},
		{"notfound", 404, "unknown model", ClassPermanent, KindUnknownModel, false},
		{"badrequest", 400, "bad request", ClassPermanent, KindInvalidRequest, false},
		{"ratelimited", 429, "slow down", ClassTransient, KindRateLimited, true},
		{"timeoutstatus", 408, "too slow", ClassTransient, KindTimeout, true},
		{"badgateway", 502, "upstream", ClassTransient, KindProviderUnavail, true},
		{"unavailable", 503, "overloaded", ClassTransient, KindProviderUnavail, true},
		{"gatewaytimeout", 504, "late", ClassTransient, KindProviderUnavail, true},
		{"servererror", 500, "boom", ClassTransient, KindServerError, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := failRouter(t, tc.status, `{"error":"`+tc.body+`"}`, "", "")
			_, err := r.Chat(context.Background(), "cheap-fast", []Message{{Role: "user", Content: "hi"}}, 10)
			f := AsFailure(err)
			if f == nil {
				t.Fatalf("expected classified failure, got %v", err)
			}
			if f.Class != tc.wantClass || f.Kind != tc.wantKind || f.Retryable != tc.wantRetry {
				t.Fatalf("got class=%s kind=%s retryable=%v, want %s/%s/%v", f.Class, f.Kind, f.Retryable, tc.wantClass, tc.wantKind, tc.wantRetry)
			}
		})
	}
}

func TestFailureBodyOverrides(t *testing.T) {
	cases := []struct {
		name      string
		body      string
		wantKind  FailureKind
		wantClass FailureClass
	}{
		{"context-exceeded", `{"error":{"code":"context_length_exceeded"}}`, KindContextExhausted, ClassTransient},
		{"context-window", "maximum context window exceeded", KindContextExhausted, ClassTransient},
		{"rate-body", "rate_limit_exceeded", KindRateLimited, ClassTransient},
		{"quota", "insufficient_quota", KindQuota, ClassTransient},
		{"policy", "policy violation", KindPolicy, ClassPermanent},
		{"auth-body", "invalid_api_key", KindAuth, ClassPermanent},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := failRouter(t, 400, tc.body, "", "")
			_, err := r.Chat(context.Background(), "cheap-fast", []Message{{Role: "user", Content: "hi"}}, 10)
			f := AsFailure(err)
			if f == nil {
				t.Fatalf("expected classified failure, got %v", err)
			}
			if f.Kind != tc.wantKind || f.Class != tc.wantClass {
				t.Fatalf("got kind=%s class=%s, want %s/%s", f.Kind, f.Class, tc.wantKind, tc.wantClass)
			}
			if tc.wantKind == KindContextExhausted || tc.wantKind == KindQuota {
				if f.Retryable {
					t.Fatalf("context/quota exhaustion must not blind-retry")
				}
			}
		})
	}
}

func TestFailureRetryAfterHeader(t *testing.T) {
	r := failRouter(t, 429, "slow", "42", "")
	_, err := r.Chat(context.Background(), "cheap-fast", []Message{{Role: "user", Content: "hi"}}, 10)
	f := AsFailure(err)
	if f == nil || f.RetryAfter != 42 {
		t.Fatalf("Retry-After not captured: %+v", f)
	}
}

func TestChatOutputLimitPreservesPartial(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"partial"},"finish_reason":"length"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	t.Cleanup(ts.Close)
	cfg := testCfg()
	cfg.Providers[0].BaseURL = ts.URL + "/v1"
	r, _ := NewRouter(cfg)
	_, err := r.Chat(context.Background(), "cheap-fast", []Message{{Role: "user", Content: "hi"}}, 10)
	f := AsFailure(err)
	if f == nil {
		t.Fatalf("truncated response must fail classified, got %v", err)
	}
	if f.Kind != KindOutputLimit || f.Retryable {
		t.Fatalf("kind=%s retryable=%v", f.Kind, f.Retryable)
	}
	if f.Partial != "partial" {
		t.Fatalf("partial content not preserved: %q", f.Partial)
	}
}

func TestChatStreamTruncatedFinishReason(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"length\"}]}\n\ndata: [DONE]\n\n"))
	}))
	t.Cleanup(ts.Close)
	cfg := testCfg()
	cfg.Providers[0].BaseURL = ts.URL + "/v1"
	r, _ := NewRouter(cfg)
	var chunks []string
	err := r.ChatStream(context.Background(), "cheap-fast", []Message{{Role: "user", Content: "hi"}}, 10, func(c string) { chunks = append(chunks, c) })
	f := AsFailure(err)
	if f == nil {
		t.Fatalf("truncated stream must fail classified, got %v", err)
	}
	if f.Kind != KindTruncated || f.Retryable {
		t.Fatalf("kind=%s retryable=%v", f.Kind, f.Retryable)
	}
	if len(chunks) != 1 || chunks[0] != "hi" {
		t.Fatalf("valid chunks must be preserved: %v", chunks)
	}
}

func TestChatStreamConnectionLossNotBlindRetry(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("no hijacker")
			return
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			return
		}
		_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n\r\ndata: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n"))
		if tcpc, ok := conn.(*net.TCPConn); ok {
			_ = tcpc.SetLinger(0)
		}
		_ = conn.Close() // reset the connection mid-stream
	}))
	t.Cleanup(ts.Close)
	cfg := testCfg()
	cfg.Providers[0].BaseURL = ts.URL + "/v1"
	r, _ := NewRouter(cfg)
	err := r.ChatStream(context.Background(), "cheap-fast", []Message{{Role: "user", Content: "hi"}}, 10, func(c string) {})
	f := AsFailure(err)
	if f == nil {
		t.Fatalf("dropped stream must surface an error, got nil")
	}
	if f.Retryable {
		t.Fatalf("interrupted stream must not blind-retry")
	}
	if f.Kind != KindConnection {
		t.Fatalf("kind=%s want CONNECTION", f.Kind)
	}
}

func TestKindRetryPolicy(t *testing.T) {
	if KindRetryable("") != true {
		t.Fatal("harness failures keep immediate bounded retry")
	}
	if KindRetryable(string(KindAuth)) || KindRetryable(string(KindPolicy)) {
		t.Fatal("permanent kinds must not retry")
	}
	if KindRetryable(string(KindContextExhausted)) || KindRetryable(string(KindOutputLimit)) || KindRetryable(string(KindTruncated)) || KindRetryable(string(KindMalformed)) || KindRetryable(string(KindQuota)) {
		t.Fatal("non-retryable transient kinds must not blind-retry")
	}
	if !KindRetryable(string(KindRateLimited)) || !KindRetryable(string(KindProviderUnavail)) || !KindRetryable(string(KindConnection)) {
		t.Fatal("transient kinds keep bounded retry")
	}
	if FailureClassOfKind(string(KindAuth)) != ClassPermanent {
		t.Fatal("auth permanent")
	}
}

func TestRetryAfterSecondsParse(t *testing.T) {
	if RetryAfterSeconds("30") != 30 {
		t.Fatal("delta-seconds parse")
	}
	if RetryAfterSeconds("") != 0 {
		t.Fatal("empty")
	}
	if got := RetryAfterSeconds(time.Now().UTC().Add(2 * time.Second).Format(http.TimeFormat)); got < 1 || got > 3 {
		t.Fatalf("date parse got %d", got)
	}
}

func TestStreamMissingFinalMarkerPreservesPartial(t *testing.T) {
	var chunks []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"partial"}}]}` + "\n\n"))
		// close without [DONE]
	}))
	defer ts.Close()
	cfg := testCfg()
	cfg.Providers[0].BaseURL = ts.URL + "/v1"
	r, _ := NewRouter(cfg)
	err := r.ChatStream(context.Background(), "cheap-fast", []Message{{Role: "user", Content: "hi"}}, 10, func(c string) { chunks = append(chunks, c) })
	f := AsFailure(err)
	if f == nil {
		t.Fatalf("missing final marker must fail classified, got nil")
	}
	if f.Kind != KindTruncated || f.Retryable || f.Class != ClassUnknown {
		t.Fatalf("kind=%s class=%s retryable=%v", f.Kind, f.Class, f.Retryable)
	}
	if f.Partial != "partial" {
		t.Fatalf("partial not preserved: %q", f.Partial)
	}
	if len(chunks) != 1 {
		t.Fatalf("valid chunks must be delivered: %v", chunks)
	}
}

func TestStreamSequenceGapDetected(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"choices":[{"index":1,"delta":{"content":"one"}}]}` + "\n\n"))
		_, _ = w.Write([]byte(`data: {"choices":[{"index":3,"delta":{"content":"three"}}]}` + "\n\n"))
		_, _ = w.Write([]byte(`data: {"choices":[{"index":3,"delta":{"content":"dup"}}],"finish_reason":"stop"}` + "\n\n"))
		_, _ = w.Write([]byte(`data: [DONE]` + "\n\n"))
	}))
	defer ts.Close()
	cfg := testCfg()
	cfg.Providers[0].BaseURL = ts.URL + "/v1"
	r, _ := NewRouter(cfg)
	err := r.ChatStream(context.Background(), "cheap-fast", []Message{{Role: "user", Content: "hi"}}, 10, func(string) {})
	f := AsFailure(err)
	if f == nil {
		t.Fatalf("sequence gap must fail classified, got nil")
	}
	if f.Kind != KindTruncated {
		t.Fatalf("kind=%s", f.Kind)
	}
}

func TestConnectionLossBeforeProcessingNotBlindRetry(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			return
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			return
		}
		if tcpc, ok := conn.(*net.TCPConn); ok {
			_ = tcpc.SetLinger(0)
		}
		_ = conn.Close() // reset before any response
	}))
	defer ts.Close()
	cfg := testCfg()
	cfg.Providers[0].BaseURL = ts.URL + "/v1"
	r, _ := NewRouter(cfg)
	_, err := r.Chat(context.Background(), "cheap-fast", []Message{{Role: "user", Content: "hi"}}, 10)
	f := AsFailure(err)
	if f == nil {
		t.Fatalf("connection loss must fail classified, got %v", err)
	}
	if f.Kind != KindConnection {
		t.Fatalf("kind=%s want CONNECTION", f.Kind)
	}
}

func TestMalformedStructuredOutputNeverAccepted(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": "not json at all"}, "finish_reason": "stop"}},
			"usage":   map[string]int{"prompt_tokens": 1, "completion_tokens": 1},
		})
	}))
	defer ts.Close()
	cfg := testCfg()
	cfg.Providers[0].BaseURL = ts.URL + "/v1"
	r, _ := NewRouter(cfg)
	var out map[string]any
	_, err := r.StructuredOutput(context.Background(), StructuredOutputRequest{Model: "cheap-fast"}, &out)
	f := AsFailure(err)
	if f == nil {
		t.Fatalf("malformed structured output must fail classified, got %v", err)
	}
	if f.Kind != KindMalformed || f.Retryable {
		t.Fatalf("kind=%s retryable=%v", f.Kind, f.Retryable)
	}
	if out != nil {
		t.Fatal("invalid structured output must never populate the target")
	}
}

func TestInsufficientBalanceClassifiedQuota(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = w.Write([]byte(`{"error":{"message":"Insufficient Balance","type":"insufficient_balance_error","code":"insufficient_balance_error"}}`))
	}))
	defer ts.Close()
	cfg := testCfg()
	cfg.Providers[0].BaseURL = ts.URL + "/v1"
	r, _ := NewRouter(cfg)
	_, err := r.Chat(context.Background(), "cheap-fast", []Message{{Role: "user", Content: "hi"}}, 10)
	f := AsFailure(err)
	if f == nil {
		t.Fatalf("expected classified failure, got %v", err)
	}
	if f.Kind != KindQuota || f.Retryable {
		t.Fatalf("kind=%s retryable=%v want QUOTA/non-retryable", f.Kind, f.Retryable)
	}
	if !strings.Contains(err.Error(), "402") {
		t.Fatalf("message must keep status: %v", err)
	}
}

func TestChatStreamRecordsBreaker(t *testing.T) {
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid_api_key"}`))
	}))
	defer ts.Close()
	cfg := testCfg()
	cfg.Providers[0].BaseURL = ts.URL + "/v1"
	r, _ := NewRouter(cfg)
	for i := 0; i < 2; i++ {
		_ = r.ChatStream(context.Background(), "cheap-fast", []Message{{Role: "user", Content: "hi"}}, 10, func(string) {})
	}
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("open circuit must prevent second stream call: calls=%d", n)
	}
}

func TestContextWindowCheckedForStreamAndStructured(t *testing.T) {
	cfg := testCfg()
	r, err := NewRouter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("x", 40000) // ~10k tokens > 8k window
	if err := r.ChatStream(context.Background(), "cheap-fast", []Message{{Role: "user", Content: big}}, 10, func(string) {}); err == nil {
		t.Fatal("stream must refuse an oversized context")
	}
	var out struct{}
	if _, err := r.StructuredOutput(context.Background(), StructuredOutputRequest{
		Model: "cheap-fast", SystemPrompt: big, UserPrompt: "hi",
	}, &out); err == nil {
		t.Fatal("structured output must refuse an oversized context")
	}
}
