package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"praxion/internal/core"
)

func TestPermanentProviderFailureNotRetried(t *testing.T) {
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":"invalid_api_key"}}`))
	}))
	defer ts.Close()
	e, p, _ := modelEngine(t, ts)
	e.Cfg.MaxRetries = 3
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	s := taskState(t, e, "t_model")
	if s.State != "WAITING" || s.Retries != 1 {
		t.Fatalf("permanent failure must not auto-fail or retry: state=%s retries=%d", s.State, s.Retries)
	}
	if s.FailureKind != "AUTH" {
		t.Fatalf("failure kind=%q want AUTH", s.FailureKind)
	}
	if !strings.Contains(s.Reason, "permanent execution failure") || !strings.Contains(s.Reason, "credential") {
		t.Fatalf("reason must explain recovery requirement: %q", s.Reason)
	}
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("provider called %d times, want 1 (no blind retry)", n)
	}
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("later cycle called provider again: %d", n)
	}
}

func TestRateLimitedRespectsRetryAfterCooldown(t *testing.T) {
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		if n == 1 {
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"rate_limit_exceeded"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": "recovered"}, "finish_reason": "stop"}},
			"usage":   map[string]int{"prompt_tokens": 10, "completion_tokens": 5},
		})
	}))
	defer ts.Close()
	e, p, _ := modelEngine(t, ts)
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	s := taskState(t, e, "t_model")
	if s.State != "READY" {
		t.Fatalf("rate-limited task should be requeued READY, got %s", s.State)
	}
	if s.FailureKind != "RATE_LIMITED" || s.Retries != 1 {
		t.Fatalf("kind=%q retries=%d", s.FailureKind, s.Retries)
	}
	if s.NextRetryAt == nil || time.Until(*s.NextRetryAt) < 20*time.Second {
		t.Fatalf("Retry-After not reflected in NextRetryAt: %v", s.NextRetryAt)
	}
	st, _, err := e.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	plan, err := e.ComputePlan(st, p)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Executable) != 0 {
		t.Fatalf("cooldown task must not be executable: %v", plan.Executable)
	}
	foundWaiting := false
	for _, id := range plan.Waiting {
		if id == "t_model" {
			foundWaiting = true
		}
	}
	if !foundWaiting {
		t.Fatalf("cooldown task not reported as waiting: %v", plan.Waiting)
	}
	// Immediate next cycle must not hammer the provider before cooldown.
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("provider called during cooldown: %d", n)
	}
	// Once the cooldown elapses the same logical task retries and completes.
	past := time.Now().Add(-time.Second)
	if err := e.Store.Update("TaskUpdated", func(st *core.State) error {
		task := st.Tasks["t_model"]
		task.NextRetryAt = &past
		st.Tasks["t_model"] = task
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reports, err := e.RunOnce(context.Background(), p, false)
	if err != nil {
		t.Fatal(err)
	}
	if n := atomic.LoadInt32(&calls); n != 2 {
		t.Fatalf("expected one retry after cooldown, calls=%d reports=%+v", n, reports)
	}
	s = taskState(t, e, "t_model")
	if s.State != "COMPLETED" {
		t.Fatalf("state=%s want COMPLETED after retry", s.State)
	}
	if s.FailureKind != "" {
		t.Fatalf("failure kind not cleared on recovery: %q", s.FailureKind)
	}
}

func TestBudgetFailureNotRetried(t *testing.T) {
	ts := fakeProvider(t, "expensive")
	e, p, _ := modelEngine(t, ts)
	e.Cfg.MaxCostUSD = 0.1
	if err := e.Store.RecordProjectSpend(p, 1.0); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	s := taskState(t, e, "t_model")
	if s.State != "WAITING" || s.Retries != 1 {
		t.Fatalf("budget exhaustion must not auto-fail or retry: state=%s retries=%d reason=%q", s.State, s.Retries, s.Reason)
	}
	if !strings.Contains(s.Reason, "BLOCKED_BY_BUDGET") {
		t.Fatalf("reason must keep budget context: %q", s.Reason)
	}
}

func TestAuthFailurePreservesTaskAndRecoversAfterCredentialFix(t *testing.T) {
	var calls int32
	var fixed int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		if atomic.LoadInt32(&fixed) == 0 {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"invalid_api_key"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": "done"}, "finish_reason": "stop"}},
			"usage":   map[string]int{"prompt_tokens": 10, "completion_tokens": 5},
		})
	}))
	defer ts.Close()
	e, p, _ := modelEngine(t, ts)
	e.Cfg.MaxRetries = 3
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	// Agent execution failed; the logical Task is preserved WAITING, not FAILED.
	s := taskState(t, e, "t_model")
	if s.State != "WAITING" {
		t.Fatalf("401 must not fail the logical Task: state=%s", s.State)
	}
	execs, err := e.Store.ListExecutions(p, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(execs) != 1 || execs[0].Status != "FAILED" || execs[0].FailureKind != "AUTH" {
		t.Fatalf("attempt record must carry AUTH classification: %+v", execs)
	}
	// Resolve the blocker externally and resume the same logical Task. The
	// failed auth opened the provider circuit; the operator resets it once the
	// credential is fixed.
	atomic.StoreInt32(&fixed, 1)
	if err := e.ResetProviderHealth("fake"); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.Update("CredentialResolved", func(st *core.State) error {
		task := st.Tasks["t_model"]
		if task.State != "WAITING" {
			return nil
		}
		if err := core.Transition(&task, "READY"); err != nil {
			return err
		}
		task.Reason = "credential fixed"
		st.Tasks["t_model"] = task
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	if s := taskState(t, e, "t_model"); s.State != "COMPLETED" {
		t.Fatalf("same Task must complete after credential fix: state=%s reason=%q", s.State, s.Reason)
	}
	if n := atomic.LoadInt32(&calls); n != 2 {
		t.Fatalf("expected exactly two attempts (1 failed + 1 recovered), calls=%d", n)
	}
	execs, err = e.Store.ListExecutions(p, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(execs) != 2 {
		t.Fatalf("both attempts must be preserved: %+v", execs)
	}
}

func TestInvalidRequestDoesNotBlindRetryTaskRemainsRecoverable(t *testing.T) {
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid request"}`))
	}))
	defer ts.Close()
	e, p, _ := modelEngine(t, ts)
	e.Cfg.MaxRetries = 3
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	s := taskState(t, e, "t_model")
	if s.State != "WAITING" || s.FailureKind != "INVALID_REQUEST" || s.Retries != 1 {
		t.Fatalf("state=%s kind=%s retries=%d", s.State, s.FailureKind, s.Retries)
	}
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("invalid request must not be blind-retried: calls=%d", n)
	}
	if s := taskState(t, e, "t_model"); s.State != "WAITING" {
		t.Fatalf("task must stay recoverable WAITING, got %s", s.State)
	}
}

func TestContextExhaustionKeepsTaskRecoverable(t *testing.T) {
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":"context_length_exceeded"}}`))
	}))
	defer ts.Close()
	e, p, _ := modelEngine(t, ts)
	e.Cfg.MaxRetries = 2
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	s := taskState(t, e, "t_model")
	if s.State != "WAITING" || s.FailureKind != "CONTEXT_EXHAUSTED" || s.Retries != 1 {
		t.Fatalf("state=%s kind=%s retries=%d", s.State, s.FailureKind, s.Retries)
	}
	if !strings.Contains(s.Reason, "recovery required") {
		t.Fatalf("reason must state recovery requirement: %q", s.Reason)
	}
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("context-exhausted request must not be resent unchanged: calls=%d", n)
	}
}

func TestContextExhaustionRecoversViaContinuationPackage(t *testing.T) {
	var calls int32
	var secondPrompt string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		if n == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":"context_length_exceeded"}}`))
			return
		}
		var req struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		for _, m := range req.Messages {
			if secondPrompt != "" {
				secondPrompt += "\n"
			}
			secondPrompt += m.Content
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": "recovered"}, "finish_reason": "stop"}},
			"usage":   map[string]int{"prompt_tokens": 10, "completion_tokens": 5},
		})
	}))
	defer ts.Close()
	e, p, ws := modelEngine(t, ts)
	big := strings.Repeat("oversized context ", 3000)
	if err := e.Store.Update("BigPrompt", func(st *core.State) error {
		task := st.Tasks["t_model"]
		task.Prompt = big
		st.Tasks["t_model"] = task
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	s := taskState(t, e, "t_model")
	if s.State != "WAITING" || s.FailureKind != "CONTEXT_EXHAUSTED" {
		t.Fatalf("state=%s kind=%s", s.State, s.FailureKind)
	}
	if s.Continuation == nil {
		t.Fatal("continuation package must be persisted on the task")
	}
	if s.Continuation.FailureKind != "CONTEXT_EXHAUSTED" || len(s.Continuation.Remaining) == 0 || s.Continuation.NextAction == "" {
		t.Fatalf("continuation package incomplete: %+v", s.Continuation)
	}
	// Resolve by moving the same Task back to READY; the prompt must be
	// rebuilt from the continuation package, not the oversized original.
	if err := e.Store.Update("Resume", func(st *core.State) error {
		task := st.Tasks["t_model"]
		if err := core.Transition(&task, "READY"); err != nil {
			return err
		}
		task.Reason = "resumed from continuation package"
		st.Tasks["t_model"] = task
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	if s := taskState(t, e, "t_model"); s.State != "COMPLETED" {
		t.Fatalf("same task must complete after continuation recovery: state=%s reason=%q", s.State, s.Reason)
	}
	if len(secondPrompt) >= len(big) || !strings.Contains(secondPrompt, "Continuation") {
		t.Fatalf("resumed prompt was not rebuilt smaller from continuation: len=%d", len(secondPrompt))
	}
	if _, err := os.Stat(filepath.Join(ws, "out.txt")); err != nil {
		t.Fatalf("deliverable missing after recovery: %v", err)
	}
}

func TestOutputTruncationRecoversFromPreservedPartial(t *testing.T) {
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]string{"content": "first half of deliverable"}, "finish_reason": "length"}},
				"usage":   map[string]int{"prompt_tokens": 10, "completion_tokens": 50},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": "first half of deliverable + rest"}, "finish_reason": "stop"}},
			"usage":   map[string]int{"prompt_tokens": 10, "completion_tokens": 20},
		})
	}))
	defer ts.Close()
	e, p, ws := modelEngine(t, ts)
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	s := taskState(t, e, "t_model")
	if s.State != "WAITING" || s.FailureKind != "OUTPUT_LIMIT" {
		t.Fatalf("state=%s kind=%s", s.State, s.FailureKind)
	}
	if s.Continuation == nil || s.Continuation.PartialOutput != "first half of deliverable" {
		t.Fatalf("partial output not preserved in continuation: %+v", s.Continuation)
	}
	// truncated output must never be accepted as a completed deliverable
	if _, err := os.Stat(filepath.Join(ws, "out.txt")); err == nil {
		t.Fatal("truncated output must not have been written as a deliverable")
	}
	if err := e.Store.Update("Resume", func(st *core.State) error {
		task := st.Tasks["t_model"]
		if err := core.Transition(&task, "READY"); err != nil {
			return err
		}
		st.Tasks["t_model"] = task
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	if s := taskState(t, e, "t_model"); s.State != "COMPLETED" {
		t.Fatalf("state=%s after continuation", s.State)
	}
	b, err := os.ReadFile(filepath.Join(ws, "out.txt"))
	if err != nil || !strings.Contains(string(b), "rest") {
		t.Fatalf("complete deliverable not written: %q err=%v", b, err)
	}
	if n := atomic.LoadInt32(&calls); n != 2 {
		t.Fatalf("expected 2 attempts, calls=%d", n)
	}
}

func TestHarnessCrashPreservesTaskForReconciliation(t *testing.T) {
	e, p := newEngine(t)
	err := e.Store.Update("TaskCrashingCmd", func(st *core.State) error {
		st.Tasks["t_hc"] = core.Task{
			ID: "t_hc", ProjectID: p, State: "READY", MaxRetries: 2,
			Command: []string{"nonexistent-binary-xyz"}, Workspace: t.TempDir(),
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	s := taskState(t, e, "t_hc")
	if s.State != "WAITING" {
		t.Fatalf("harness crash must preserve task for reconciliation: state=%s reason=%q", s.State, s.Reason)
	}
	if s.FailureKind != "HARNESS_CRASH" {
		t.Fatalf("kind=%q want HARNESS_CRASH", s.FailureKind)
	}
	if !strings.Contains(s.Reason, "recovery required") {
		t.Fatalf("reason must require reconciliation: %q", s.Reason)
	}
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	if s := taskState(t, e, "t_hc"); s.Retries != 1 {
		t.Fatalf("crash must not blind-retry immediately: retries=%d", s.Retries)
	}
}
