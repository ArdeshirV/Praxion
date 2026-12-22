package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"praxion/internal/core"
	"praxion/internal/models"
)

func breakerEngine(t *testing.T, ts1, ts2 *httptest.Server) (Engine, string) {
	t.Helper()
	e, p := newEngine(t)
	router, err := models.NewRouter(models.Config{
		Providers: []models.Provider{
			{Name: "primary", BaseURL: ts1.URL + "/v1"},
			{Name: "backup", BaseURL: ts2.URL + "/v1"},
		},
		Models: []models.Profile{
			{Name: "primary-model", Provider: "primary", Capabilities: []string{"code"}, ContextWindow: 8000, CostPer1KIn: 1, CostPer1KOut: 2},
			{Name: "backup-model", Provider: "backup", Capabilities: []string{"code", "cheap"}, ContextWindow: 16000, CostPer1KIn: 2, CostPer1KOut: 4},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.Router = router
	return e, p
}

func addModelTask(t *testing.T, e Engine, p, id, modelName string) {
	t.Helper()
	err := e.Store.Update("TaskCreated", func(st *core.State) error {
		st.Tasks[id] = core.Task{
			ID: id, ProjectID: p, State: "READY", MaxRetries: e.Cfg.MaxRetries,
			Mode: "model", Model: modelName, Prompt: "write the file", Workspace: t.TempDir(), OutputPath: "out.txt",
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func serveOK(w http.ResponseWriter, content string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"choices": []map[string]any{{"message": map[string]string{"content": content}, "finish_reason": "stop"}},
		"usage":   map[string]int{"prompt_tokens": 10, "completion_tokens": 5},
	})
}

func TestPersistentBreakerOpensAndSurvivesRestart(t *testing.T) {
	var calls int32
	ts1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":"invalid_api_key"}}`))
	}))
	defer ts1.Close()
	ts2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { serveOK(w, "x") }))
	defer ts2.Close()
	e, p := breakerEngine(t, ts1, ts2)
	addModelTask(t, e, p, "t_primary", "primary-model")
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("calls=%d want 1", n)
	}
	st, _, err := e.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	ph := st.Providers["primary"]
	if ph.State != "OPEN" || ph.CooldownUntil == nil || ph.LastFailureKind != "AUTH" {
		t.Fatalf("auth failure must open the provider circuit: %+v", ph)
	}
	// Simulate a Praxion restart: a fresh Engine reading the same persisted
	// state must honour the OPEN circuit and not dispatch the call.
	restarted, _ := newEngineFromStore(t, e)
	addModelTask(t, restarted, p, "t_primary2", "primary-model")
	if _, err := restarted.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("restarted engine bypassed persisted circuit: calls=%d", n)
	}
	s := taskState(t, restarted, "t_primary2")
	if s.State != "READY" || s.FailureKind != "PROVIDER_UNAVAILABLE" || s.NextRetryAt == nil || !s.NextRetryAt.After(time.Now()) {
		t.Fatalf("circuit-denied task must be requeued READY with a cooldown: state=%s kind=%s next=%v", s.State, s.FailureKind, s.NextRetryAt)
	}
	stn, _, _ := restarted.Store.Load()
	plan, err := restarted.ComputePlan(stn, p)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Executable) != 0 {
		t.Fatalf("cooldown task must not be executable: %v", plan.Executable)
	}
	// After the cooldown, exactly one half-open probe is admitted and success
	// closes the circuit.
	past := time.Now().Add(-time.Second)
	if err := restarted.Store.Update("ExpireCooldown", func(st *core.State) error {
		ph := st.Providers["primary"]
		ph.CooldownUntil = &past
		st.Providers["primary"] = ph
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	allowed, _, state := StoreBreaker{Store: restarted.Store}.Allow("primary")
	if !allowed || state != "HALF_OPEN" {
		t.Fatalf("expected single half-open probe, allowed=%v state=%s", allowed, state)
	}
	allowed2, wait, state2 := StoreBreaker{Store: restarted.Store}.Allow("primary")
	if allowed2 || state2 != "HALF_OPEN" || wait <= 0 {
		t.Fatalf("second worker must not claim concurrent half-open probe: allowed=%v state=%s wait=%d", allowed2, state2, wait)
	}
	StoreBreaker{Store: restarted.Store}.RecordSuccess("primary")
	st, _, _ = restarted.Store.Load()
	if st.Providers["primary"].State != "CLOSED" || st.Providers["primary"].ConsecutiveFailures != 0 {
		t.Fatalf("success must close circuit: %+v", st.Providers["primary"])
	}
}

func newEngineFromStore(t *testing.T, from Engine) (Engine, string) {
	t.Helper()
	st, _, err := from.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	var projectID string
	for id := range st.Projects {
		projectID = id
	}
	return Engine{Store: from.Store, Cfg: from.Cfg, Router: from.Router}, projectID
}

func TestTransient503OpensCircuitAfterThreshold(t *testing.T) {
	var calls int32
	ts1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("overloaded"))
	}))
	defer ts1.Close()
	ts2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { serveOK(w, "x") }))
	defer ts2.Close()
	e, _ := breakerEngine(t, ts1, ts2)
	breaker := StoreBreaker{Store: e.Store, Policy: models.BreakerPolicy{Threshold: 2, BaseCooldown: 5 * time.Second, MaxCooldown: 30 * time.Second, ProbeTimeout: 10 * time.Second}}
	breaker.RecordFailure("primary", "SERVER_ERROR", 0)
	if ok, _, _ := breaker.Allow("primary"); !ok {
		t.Fatal("circuit must remain closed below threshold")
	}
	breaker.RecordFailure("primary", "SERVER_ERROR", 0)
	if ok, wait, state := breaker.Allow("primary"); ok || state != "OPEN" || wait <= 0 {
		t.Fatalf("circuit must open at threshold: ok=%v state=%s wait=%d", ok, state, wait)
	}
}

func TestProviderFallbackSwitchesToCompatibleModel(t *testing.T) {
	var primaryCalls, backupCalls int32
	ts1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&primaryCalls, 1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("unavailable"))
	}))
	defer ts1.Close()
	ts2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&backupCalls, 1)
		serveOK(w, "from-backup")
	}))
	defer ts2.Close()
	e, p := breakerEngine(t, ts1, ts2)
	e.Cfg.FallbackEnabled = true
	addModelTask(t, e, p, "t_fb", "primary-model")
	reports, err := e.RunOnce(context.Background(), p, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) != 1 || reports[0].Outcome != "COMPLETED" {
		t.Fatalf("reports=%+v", reports)
	}
	if atomic.LoadInt32(&primaryCalls) != 1 || atomic.LoadInt32(&backupCalls) != 1 {
		t.Fatalf("calls primary=%d backup=%d", primaryCalls, backupCalls)
	}
	st, _, _ := e.Store.Load()
	ev := st.Evidence[reports[0].Evidence]
	if !strings.Contains(ev.Limitations, "fallback:") || !strings.Contains(ev.Limitations, "replacement=backup-model") || !strings.Contains(ev.Limitations, "provider=backup") {
		t.Fatalf("fallback transition not recorded: %q", ev.Limitations)
	}
	if !strings.Contains(ev.Source, "backup-model") {
		t.Fatalf("source must name the model actually used: %q", ev.Source)
	}
	// The failed primary attempt opened the persisted circuit for its provider.
	if ph := st.Providers["primary"]; ph.State == "" || ph.LastFailureKind != "PROVIDER_UNAVAILABLE" {
		t.Fatalf("primary provider health not recorded: %+v", ph)
	}
}

func TestProviderFallbackRespectsAuthorizationAllowList(t *testing.T) {
	var primaryCalls, backupCalls int32
	ts1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&primaryCalls, 1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("unavailable"))
	}))
	defer ts1.Close()
	ts2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&backupCalls, 1)
		serveOK(w, "from-backup")
	}))
	defer ts2.Close()
	e, p := breakerEngine(t, ts1, ts2)
	e.Cfg.FallbackEnabled = true
	e.Cfg.FallbackProviders = []string{"some-other-provider"}
	addModelTask(t, e, p, "t_fb", "primary-model")
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt32(&backupCalls) != 0 {
		t.Fatal("provider outside the authorized fallback allow-list was called")
	}
	s := taskState(t, e, "t_fb")
	if s.State == "COMPLETED" {
		t.Fatal("task must not complete without an authorized provider")
	}
}

func TestAuthFailureFallsBackToAuthorizedProvider(t *testing.T) {
	var backupCalls int32
	ts1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid_api_key"}`))
	}))
	defer ts1.Close()
	ts2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&backupCalls, 1)
		serveOK(w, "from-backup")
	}))
	defer ts2.Close()
	e, p := breakerEngine(t, ts1, ts2)
	e.Cfg.FallbackEnabled = true
	addModelTask(t, e, p, "t_authfb", "primary-model")
	reports, err := e.RunOnce(context.Background(), p, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) != 1 || reports[0].Outcome != "COMPLETED" || atomic.LoadInt32(&backupCalls) != 1 {
		t.Fatalf("expected authorized fallback to complete task: reports=%+v backup=%d", reports, backupCalls)
	}
}

func TestDiscoveryFailureOpensPersistentBreaker(t *testing.T) {
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer ts.Close()
	e, p, _ := modelEngine(t, ts)
	for i := 0; i < 4; i++ {
		_, _, _ = e.DiscoverAndPersist(context.Background(), p, "fake-model")
	}
	if n := atomic.LoadInt32(&calls); n != 3 {
		t.Fatalf("shared circuit must open after threshold (3) failures and deny the 4th; calls=%d", n)
	}
	st, _, _ := e.Store.Load()
	if ph := st.Providers["fake"]; ph.State == "" {
		t.Fatalf("provider health not persisted: %+v", st.Providers)
	}
}
