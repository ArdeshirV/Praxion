package engine

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"praxion/internal/apirouter"
	"praxion/internal/core"
)

func apiRouterEngine(t *testing.T, cfgBody string, endpoints []*httptest.Server) (Engine, string, *apirouter.Router) {
	t.Helper()
	root := t.TempDir()
	for i, srv := range endpoints {
		cfgBody = strings.ReplaceAll(cfgBody, "SERVER"+string(rune('0'+i)), srv.URL)
	}
	apisPath := filepath.Join(root, ".praxion", "apis.json")
	if err := writeFile(apisPath, cfgBody); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PRAXION_SYSTEM_EXPERIENCE", filepath.Join(t.TempDir(), "sys-exp.db"))
	res, err := apirouter.ResolveConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	sysPath, _ := apirouter.SystemExperiencePath()
	projExp := &apirouter.Experience{Path: filepath.Join(root, ".praxion", "experience", "experience.db")}
	sysExp := &apirouter.Experience{Path: sysPath}
	r, err := apirouter.New(res.Config, res.Scope, projExp, sysExp, projExp)
	if err != nil {
		t.Fatal(err)
	}
	store := core.Store{Path: filepath.Join(t.TempDir(), "praxion.db")}
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	if err := store.Update("ProjectCreated", func(st *core.State) error {
		st.Projects["p"] = core.Project{ID: "p", Name: "p", Development: "ACTIVE", Mode: "AUTONOMOUS_EXECUTION", Workspace: root}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e := Engine{Store: store, Cfg: DefaultConfig(), APIRouter: r}
	return e, "p", r
}

func TestAPIRouterModelTaskFreeEndpointNoAuth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"hello"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
	}))
	defer srv.Close()
	cfg := `{"schema_version":1,"endpoints":[{"id":"ep-free","provider":"prov","base_url":"SERVER0/v1","model":"m","billing":"FREE","capabilities":["code"],"context_window":32000}]}`
	e, p, r := apiRouterEngine(t, cfg, []*httptest.Server{srv})
	ws := t.TempDir()
	var tid string
	err := e.Store.Update("TaskCreated", func(st *core.State) error {
		st.Tasks["t"] = core.Task{ID: "t", ProjectID: p, State: "READY", Mode: "model", Model: "auto", Prompt: "do it",
			Capabilities: []string{"code"}, Category: "code_generation", Workspace: ws, MaxRetries: 1, TimeoutSeconds: 60, Risk: "R1"}
		tid = "t"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	reports, err := e.RunOnce(context.Background(), p, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) != 1 || reports[0].Outcome != "COMPLETED" {
		t.Fatalf("free endpoint must execute without authorization: %+v", reports)
	}
	_ = tid
	obs, _ := r.ProjectExp.List("project", "ep-free", "", p)
	sysObs, _ := r.SystemExp.List("system", "ep-free", "", "")
	if len(obs) != 1 || len(sysObs) != 1 {
		t.Fatalf("both experience scopes must be updated: project=%d system=%d", len(obs), len(sysObs))
	}
	// send same execution again -> no duplicate sample
	if _, err := r.ProjectExp.Record(obs[0]); err != nil {
		t.Fatal(err)
	}
	obs2, _ := r.ProjectExp.List("project", "ep-free", "", p)
	if len(obs2) != 1 {
		t.Fatalf("same execution must not be double counted: %d", len(obs2))
	}
}

func TestAPIRouterModelTaskPaidRequiresAuthAndBudget(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"paid"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
	}))
	defer srv.Close()
	cfg := `{"schema_version":1,"endpoints":[{"id":"ep-paid","provider":"prov","base_url":"SERVER0/v1","model":"m","billing":"PAID","capabilities":["code"],"context_window":32000,"cost_per_1k_in":1,"cost_per_1k_out":2}]}`
	e, p, r := apiRouterEngine(t, cfg, []*httptest.Server{srv})
	task := core.Task{ID: "t", ProjectID: p, State: "READY", Mode: "model", Model: "auto", Prompt: "do it",
		Capabilities: []string{"code"}, Category: "code_generation", Workspace: t.TempDir(), MaxRetries: 0, TimeoutSeconds: 60, Risk: "R1"}
	if err := e.Store.Update("TaskCreated", func(st *core.State) error {
		st.Tasks["t"] = task
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reports, err := e.RunOnce(context.Background(), p, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) == 1 && reports[0].Outcome == "COMPLETED" {
		t.Fatal("unauthorized paid endpoint must not execute")
	}
	// Authorize and rerun.
	if _, err := r.PaidAuth.AuthorizePaid(apirouter.PaidAuthorization{ProjectID: p, TaskID: "t", EndpointID: "ep-paid", MaxCostUSD: 5, MaxTokens: 100000}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.Update("TaskReset", func(st *core.State) error {
		task := st.Tasks["t"]
		task.State = "READY"
		task.Retries = 0
		task.NextRetryAt = nil
		st.Tasks["t"] = task
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reports, err = e.RunOnce(context.Background(), p, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) != 1 || reports[0].Outcome != "COMPLETED" {
		t.Fatalf("authorized paid endpoint must execute: %+v", reports)
	}
	auth, _ := r.PaidAuth.GetAuthorization(p, "t", "ep-paid")
	if auth.UsedTokens == 0 {
		t.Fatalf("authorized usage not recorded: %+v", auth)
	}
	// Reservation reconciled with reported usage and estimate released.
	res, rerr := r.PaidAuth.ListReservations(p, "t")
	if rerr != nil || len(res) == 0 {
		t.Fatalf("reservation not recorded: %+v err=%v", res, rerr)
	}
	last := res[len(res)-1]
	if last.State != apirouter.ResSucceededReported || !last.UsageReported || last.ReconciledAt == nil {
		t.Fatalf("reservation not reconciled with reported usage: %+v", last)
	}
	if auth.EstimatedCostUSD > 1e-9 {
		t.Fatalf("reported usage must release the estimated reservation exactly once: %+v", auth)
	}
}

func writeFile(path, body string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(body), 0o600)
}

func TestAPIRouterFailoverToSecondEndpoint(t *testing.T) {
	var firstCalls, secondCalls int
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		firstCalls++
		w.WriteHeader(http.StatusServiceUnavailable)
		io.WriteString(w, `{"error":"down"}`)
	}))
	defer bad.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondCalls++
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"from-good"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
	}))
	defer good.Close()
	cfg := `{"schema_version":1,"endpoints":[
		{"id":"ep-a","provider":"p1","base_url":"SERVER0/v1","model":"m","billing":"FREE","capabilities":["code"],"context_window":32000},
		{"id":"ep-b","provider":"p2","base_url":"SERVER1/v1","model":"m","billing":"FREE","capabilities":["code"],"context_window":32000}
	]}`
	e, p, r := apiRouterEngine(t, cfg, []*httptest.Server{bad, good})
	if err := e.Store.Update("TaskCreated", func(st *core.State) error {
		st.Tasks["t"] = core.Task{ID: "t", ProjectID: p, State: "READY", Mode: "model", Model: "auto", Prompt: "do it",
			Capabilities: []string{"code"}, Category: "code_generation", Workspace: t.TempDir(), MaxRetries: 1, TimeoutSeconds: 60, Risk: "R1"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reports, err := e.RunOnce(context.Background(), p, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) != 1 || reports[0].Outcome != "COMPLETED" {
		t.Fatalf("second endpoint should succeed after first fails: %+v calls=%d/%d", reports, firstCalls, secondCalls)
	}
	if secondCalls != 1 {
		t.Fatalf("second endpoint calls=%d", secondCalls)
	}
	// Both observations recorded separately, failure attributed to ep-a only.
	obsA, _ := r.ProjectExp.List("project", "ep-a", "", p)
	obsB, _ := r.ProjectExp.List("project", "ep-b", "", p)
	if len(obsA) != 1 || obsA[0].HTTPOK || len(obsB) != 1 || !obsB[0].HTTPOK {
		t.Fatalf("observations not attributed independently: A=%+v B=%+v", obsA, obsB)
	}
	// Task outcome recorded on successful endpoint only (and no duplicate sample).
	obsB2, _ := r.ProjectExp.List("project", "ep-b", "", p)
	if len(obsB2) != 1 || obsB2[0].TaskSuccess == nil || !*obsB2[0].TaskSuccess {
		t.Fatalf("task outcome not attached to successful observation: %+v", obsB2)
	}
}

func TestAPIRouterResultsAttachVerifiedOutcome(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
	}))
	defer srv.Close()
	cfg := `{"schema_version":1,"endpoints":[{"id":"ep-free","provider":"prov","base_url":"SERVER0/v1","model":"m","billing":"FREE","capabilities":["code"],"context_window":32000}]}`
	e, p, r := apiRouterEngine(t, cfg, []*httptest.Server{srv})
	ws := t.TempDir()
	if err := writeFile(filepath.Join(ws, "check.txt"), "ok"); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.Update("TaskCreated", func(st *core.State) error {
		st.Tasks["t"] = core.Task{ID: "t", ProjectID: p, State: "READY", Mode: "model", Model: "auto", Prompt: "do it",
			Capabilities: []string{"code"}, Category: "code_generation", Workspace: ws, MaxRetries: 1, TimeoutSeconds: 60, Risk: "R1",
			Verify: []string{"sh", "-c", "test -f check.txt"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reports, err := e.RunOnce(context.Background(), p, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) != 1 || reports[0].Outcome != "COMPLETED" {
		t.Fatalf("reports=%+v", reports)
	}
	obs, _ := r.ProjectExp.List("project", "ep-free", "", p)
	if len(obs) != 1 || obs[0].Verified == nil || !*obs[0].Verified || obs[0].Quality < 0.99 {
		t.Fatalf("verified outcome not recorded: %+v", obs)
	}
	sysObs, _ := r.SystemExp.List("system", "ep-free", "", "")
	if len(sysObs) != 1 || sysObs[0].Verified == nil || !*sysObs[0].Verified {
		t.Fatalf("system experience not updated with outcome: %+v", sysObs)
	}
}

func TestAPIRouterRecordsDecisionAndMissingUsageNotMeasured(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Response without a usage block: usage/cost must remain unreported.
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"no usage"}}]}`)
	}))
	defer srv.Close()
	cfg := `{"schema_version":1,"endpoints":[{"id":"ep-free","provider":"prov","base_url":"SERVER0/v1","model":"m","billing":"FREE","capabilities":["code"],"context_window":32000}]}`
	e, p, r := apiRouterEngine(t, cfg, []*httptest.Server{srv})
	if err := e.Store.Update("TaskCreated", func(st *core.State) error {
		st.Tasks["t"] = core.Task{ID: "t", ProjectID: p, State: "READY", Mode: "model", Model: "auto", Prompt: "do it",
			Capabilities: []string{"code"}, Category: "code_generation", Workspace: t.TempDir(), MaxRetries: 1, TimeoutSeconds: 60, Risk: "R1"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reports, err := e.RunOnce(context.Background(), p, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) != 1 || reports[0].Outcome != "COMPLETED" {
		t.Fatalf("reports=%+v", reports)
	}
	obs, _ := r.ProjectExp.List("project", "ep-free", "", p)
	if len(obs) != 1 {
		t.Fatalf("obs=%+v", obs)
	}
	if obs[0].CostReported || obs[0].CostUSD != 0 || obs[0].PromptTokens != 0 {
		t.Fatalf("missing usage block must not be recorded as measured cost/usage: %+v", obs[0])
	}
	decs, err := r.ProjectExp.ListDecisions(p, "t")
	if err != nil {
		t.Fatal(err)
	}
	if len(decs) != 1 || decs[0].Decision.Selected != "ep-free" || len(decs[0].Decision.Candidates) == 0 {
		t.Fatalf("routing decision not auditable: %+v", decs)
	}
}

func TestPaidUnknownUsageCountsEstimateAgainstCeiling(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Usage block absent: provider did not report usage.
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	}))
	defer srv.Close()
	cfg := `{"schema_version":1,"endpoints":[{"id":"ep-paid","provider":"prov","base_url":"SERVER0/v1","model":"m","billing":"PAID","capabilities":["code"],"context_window":32000,"cost_per_1k_in":1,"cost_per_1k_out":1}]}`
	e, p, r := apiRouterEngine(t, cfg, []*httptest.Server{srv})
	// Authorization exactly covers one estimated call (2000 tokens at $1/1K in
	// and out = $2). After one unknown-usage call the estimate consumes the
	// ceiling so a retry cannot run.
	if _, err := r.PaidAuth.AuthorizePaid(apirouter.PaidAuthorization{ProjectID: p, TaskID: "t", EndpointID: "ep-paid", MaxCostUSD: 2.0, MaxTokens: 5000}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.Update("TaskCreated", func(st *core.State) error {
		st.Tasks["t"] = core.Task{ID: "t", ProjectID: p, State: "READY", Mode: "model", Model: "auto", Prompt: "do it",
			Capabilities: []string{"code"}, Category: "code_generation", Workspace: t.TempDir(), MaxRetries: 3, TimeoutSeconds: 60, Risk: "R1",
			ExpectedTokens: 2000}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reports, err := e.RunOnce(context.Background(), p, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) != 1 || reports[0].Outcome != "COMPLETED" {
		t.Fatalf("first paid call should complete: %+v", reports)
	}
	auth, _ := r.PaidAuth.GetAuthorization(p, "t", "ep-paid")
	if auth.UsedCostUSD != 0 || auth.EstimatedCostUSD <= 0 || auth.UnknownUsageCalls != 1 {
		t.Fatalf("unknown usage must be accounted as an estimate, not measured cost: %+v", auth)
	}
	if auth.RemainingCost() > 0.000001 || auth.RemainingTokens() > 3001 {
		t.Fatalf("estimated usage must consume the authorized ceiling: remaining cost=%v tokens=%d", auth.RemainingCost(), auth.RemainingTokens())
	}
	// A second task-call on the same authorization must be rejected (no bypass).
	dec, sel, _ := r.Select(p, apirouter.TaskRequirement{TaskID: "t", Capabilities: []string{"code"}, EstimateTokens: 500})
	if dec.Routed {
		t.Fatalf("exhausted-by-estimate authorization must reject further calls: %s %+v", sel, dec)
	}
}

func TestPaidFailoverRequiresOwnAuthorization(t *testing.T) {
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		io.WriteString(w, `{"error":"down"}`)
	}))
	defer bad.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
	}))
	defer good.Close()
	cfg := `{"schema_version":1,"endpoints":[
		{"id":"ep-a","provider":"p1","base_url":"SERVER0/v1","model":"m","billing":"PAID","capabilities":["code"],"context_window":32000,"cost_per_1k_in":1,"cost_per_1k_out":1},
		{"id":"ep-b","provider":"p2","base_url":"SERVER1/v1","model":"m","billing":"PAID","capabilities":["code"],"context_window":32000,"cost_per_1k_in":1,"cost_per_1k_out":1}
	]}`
	e, p, r := apiRouterEngine(t, cfg, []*httptest.Server{bad, good})
	// Authorize only ep-a: when it fails, ep-b must NOT be used as an
	// unauthorized paid fallback.
	if _, err := r.PaidAuth.AuthorizePaid(apirouter.PaidAuthorization{ProjectID: p, TaskID: "t", EndpointID: "ep-a", MaxCostUSD: 1, MaxTokens: 5000}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.Update("TaskCreated", func(st *core.State) error {
		st.Tasks["t"] = core.Task{ID: "t", ProjectID: p, State: "READY", Mode: "model", Model: "auto", Prompt: "x",
			Capabilities: []string{"code"}, Category: "code_generation", Workspace: t.TempDir(), MaxRetries: 1, TimeoutSeconds: 60, Risk: "R1",
			ExpectedTokens: 1000}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reports, err := e.RunOnce(context.Background(), p, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, rep := range reports {
		if rep.Outcome == "COMPLETED" {
			t.Fatalf("unauthorized paid failover must not complete the task: %+v", reports)
		}
	}
	// ep-a has a failed reservation; ep-b must have none.
	resA, _ := r.PaidAuth.ListReservations(p, "t")
	if len(resA) != 1 || resA[0].EndpointID != "ep-a" {
		t.Fatalf("only the authorized endpoint may be dispatched: %+v", resA)
	}
}

func TestPaidCredentialMissingReleasesReservation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("request must not be dispatched without a credential")
	}))
	defer srv.Close()
	cfg := `{"schema_version":1,"endpoints":[{"id":"ep-paid","provider":"prov","base_url":"SERVER0/v1","model":"m","api_key_env":"PRAXION_TEST_MISSING_KEY","billing":"PAID","capabilities":["code"],"context_window":32000,"cost_per_1k_in":1,"cost_per_1k_out":1}]}`
	e, p, r := apiRouterEngine(t, cfg, []*httptest.Server{srv})
	if _, err := r.PaidAuth.AuthorizePaid(apirouter.PaidAuthorization{ProjectID: p, TaskID: "t", EndpointID: "ep-paid", MaxCostUSD: 1, MaxTokens: 5000}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.Update("TaskCreated", func(st *core.State) error {
		st.Tasks["t"] = core.Task{ID: "t", ProjectID: p, State: "READY", Mode: "model", Model: "auto", Prompt: "x",
			Capabilities: []string{"code"}, Category: "code_generation", Workspace: t.TempDir(), MaxRetries: 0, TimeoutSeconds: 60, Risk: "R1",
			ExpectedTokens: 1000}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PRAXION_TEST_MISSING_KEY", "")
	_, err := e.RunOnce(context.Background(), p, false)
	if err != nil {
		t.Fatal(err)
	}
	// Credential-missing is an authoritative pre-dispatch failure: estimate released.
	auth, _ := r.PaidAuth.GetAuthorization(p, "t", "ep-paid")
	if auth.EstimatedCostUSD > 1e-9 || auth.UsedCostUSD != 0 || auth.UsedTokens != 0 {
		t.Fatalf("pre-dispatch failure must release the reservation: %+v", auth)
	}
	res, _ := r.PaidAuth.ListReservations(p, "t")
	if len(res) != 1 || res[0].State != apirouter.ResReconciled {
		t.Fatalf("reservation state=%+v", res)
	}
}

func TestAPIRouterUnknownUsageChargesConservativeBudgetEstimate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	}))
	defer srv.Close()
	cfg := `{"schema_version":1,"endpoints":[{"id":"ep-free","provider":"prov","base_url":"SERVER0/v1","model":"m","billing":"FREE","capabilities":["code"],"context_window":32000,"cost_per_1k_in":1,"cost_per_1k_out":1}]}`
	e, p, _ := apiRouterEngine(t, cfg, []*httptest.Server{srv})
	if err := e.Store.Update("BudgetSet", func(st *core.State) error {
		pr := st.Projects[p]
		pr.BudgetUSD = 10
		st.Projects[p] = pr
		st.Tasks["t"] = core.Task{ID: "t", ProjectID: p, State: "READY", Mode: "model", Model: "auto", Prompt: "x",
			Capabilities: []string{"code"}, Category: "code_generation", Workspace: t.TempDir(), MaxRetries: 1, TimeoutSeconds: 60, Risk: "R1",
			ExpectedTokens: 1000}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reports, err := e.RunOnce(context.Background(), p, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) != 1 || reports[0].Outcome != "COMPLETED" {
		t.Fatalf("reports=%+v", reports)
	}
	_, spent, reserved, err := e.Store.ProjectBudget(p)
	if err != nil {
		t.Fatal(err)
	}
	if spent <= 0 || reserved != 0 {
		t.Fatalf("unknown-usage call must be charged conservatively and reservation released: spent=%v reserved=%v", spent, reserved)
	}
}

func TestCrashRecoveryReconcilesPaidReservationConservatively(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
	}))
	defer srv.Close()
	cfg := `{"schema_version":1,"endpoints":[{"id":"ep-paid","provider":"prov","base_url":"SERVER0/v1","model":"m","billing":"PAID","capabilities":["code"],"context_window":32000,"cost_per_1k_in":1,"cost_per_1k_out":1}]}`
	e, p, r := apiRouterEngine(t, cfg, []*httptest.Server{srv})
	if _, err := r.PaidAuth.AuthorizePaid(apirouter.PaidAuthorization{ProjectID: p, TaskID: "t", EndpointID: "ep-paid", MaxCostUSD: 2, MaxTokens: 5000}); err != nil {
		t.Fatal(err)
	}
	// A paid attempt was reserved and dispatched, then the executor died.
	res, err := r.PaidAuth.ReserveAttempt(p, "t", "exec-dead", "ep-paid", 0, 500, 500, 1.0)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.PaidAuth.MarkReservationDispatched(res.ID); err != nil {
		t.Fatal(err)
	}
	host, _ := os.Hostname()
	if err := e.Store.Update("DeadExecutor", func(st *core.State) error {
		st.Tasks["t"] = core.Task{ID: "t", ProjectID: p, State: "RUNNING", Mode: "model", Model: "auto", Prompt: "x",
			Capabilities: []string{"code"}, Workspace: t.TempDir(), MaxRetries: 2, TimeoutSeconds: 60, Risk: "R1",
			Host: host, Pid: 999999}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.SaveExecution(&core.Execution{ID: "exec-dead", ProjectID: p, TaskID: "t", Status: "RUNNING",
		Command: []string{"model", "auto"}}); err != nil {
		t.Fatal(err)
	}
	requeued, _, err := e.Recover(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(requeued) == 0 {
		t.Fatalf("dead RUNNING task not recovered: %+v", requeued)
	}
	list, err := r.PaidAuth.ListReservations(p, "t")
	if err != nil || len(list) != 1 || list[0].State != apirouter.ResOutcomeUnknown {
		t.Fatalf("interrupted paid reservation must become OUTCOME_UNKNOWN: %+v err=%v", list, err)
	}
	auth, err := r.PaidAuth.GetAuthorization(p, "t", "ep-paid")
	if err != nil {
		t.Fatal(err)
	}
	if auth.EstimatedCostUSD < 0.999 || auth.UsedCostUSD != 0 {
		t.Fatalf("conservative estimate must stay consumed after crash: %+v", auth)
	}
	if auth.RemainingCost() > 1.001 {
		t.Fatalf("remaining ceiling must account for the interrupted estimate: %v", auth.RemainingCost())
	}
}

func TestFailedDispatchedAPICallChargesConservativeBudgetEstimate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		io.WriteString(w, `{"error":"bad gateway"}`)
	}))
	defer srv.Close()
	cfg := `{"schema_version":1,"endpoints":[{"id":"ep-free","provider":"prov","base_url":"SERVER0/v1","model":"m","billing":"FREE","capabilities":["code"],"context_window":32000,"cost_per_1k_in":1,"cost_per_1k_out":1}]}`
	e, p, _ := apiRouterEngine(t, cfg, []*httptest.Server{srv})
	if err := e.Store.Update("BudgetSet", func(st *core.State) error {
		pr := st.Projects[p]
		pr.BudgetUSD = 10
		st.Projects[p] = pr
		st.Tasks["t"] = core.Task{ID: "t", ProjectID: p, State: "READY", Mode: "model", Model: "auto", Prompt: "x",
			Capabilities: []string{"code"}, Category: "code_generation", Workspace: t.TempDir(), MaxRetries: 0, TimeoutSeconds: 60, Risk: "R1",
			ExpectedTokens: 1000}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_, err := e.RunOnce(context.Background(), p, false)
	if err != nil {
		t.Fatal(err)
	}
	_, spent, reserved, err := e.Store.ProjectBudget(p)
	if err != nil {
		t.Fatal(err)
	}
	if spent <= 0 || reserved != 0 {
		t.Fatalf("ambiguous dispatched failure must be charged conservatively and release reservation: spent=%v reserved=%v", spent, reserved)
	}
}

func TestAPIRouterVerifyFailureRecordsFailedTaskOutcome(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
	}))
	defer srv.Close()
	cfg := `{"schema_version":1,"endpoints":[{"id":"ep-free","provider":"prov","base_url":"SERVER0/v1","model":"m","billing":"FREE","capabilities":["code"],"context_window":32000}]}`
	e, p, r := apiRouterEngine(t, cfg, []*httptest.Server{srv})
	if err := e.Store.Update("TaskCreated", func(st *core.State) error {
		st.Tasks["t"] = core.Task{ID: "t", ProjectID: p, State: "READY", Mode: "model", Model: "auto", Prompt: "x",
			Capabilities: []string{"code"}, Category: "code_generation", Workspace: t.TempDir(), MaxRetries: 0, TimeoutSeconds: 60, Risk: "R1",
			Verify: []string{"sh", "-c", "exit 7"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	obs, _ := r.ProjectExp.List("project", "ep-free", "", p)
	if len(obs) == 0 {
		t.Fatal("no observations recorded")
	}
	for _, o := range obs {
		if o.TaskSuccess == nil || *o.TaskSuccess {
			t.Fatalf("verification failure must be recorded as a failed task outcome: %+v", o)
		}
		if !o.HTTPOK {
			t.Fatalf("HTTP success must stay recorded separately from task failure: %+v", o)
		}
	}
}

func TestBudgetRejectionReleasesPaidReservation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("request must not be dispatched when project budget is exhausted")
	}))
	defer srv.Close()
	cfg := `{"schema_version":1,"endpoints":[{"id":"ep-paid","provider":"prov","base_url":"SERVER0/v1","model":"m","billing":"PAID","capabilities":["code"],"context_window":32000,"cost_per_1k_in":1,"cost_per_1k_out":1}]}`
	e, p, r := apiRouterEngine(t, cfg, []*httptest.Server{srv})
	if _, err := r.PaidAuth.AuthorizePaid(apirouter.PaidAuthorization{ProjectID: p, TaskID: "t", EndpointID: "ep-paid", MaxCostUSD: 5, MaxTokens: 100000}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.Update("BudgetSet", func(st *core.State) error {
		pr := st.Projects[p]
		pr.BudgetUSD = 0.01 // smaller than the estimated paid call
		st.Projects[p] = pr
		st.Tasks["t"] = core.Task{ID: "t", ProjectID: p, State: "READY", Mode: "model", Model: "auto", Prompt: "x",
			Capabilities: []string{"code"}, Category: "code_generation", Workspace: t.TempDir(), MaxRetries: 0, TimeoutSeconds: 60, Risk: "R1",
			ExpectedTokens: 2000}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	auth, _ := r.PaidAuth.GetAuthorization(p, "t", "ep-paid")
	if auth.EstimatedCostUSD > 1e-9 || auth.UsedCostUSD != 0 {
		t.Fatalf("budget rejection must release the paid reservation estimate: %+v", auth)
	}
	res, _ := r.PaidAuth.ListReservations(p, "t")
	if len(res) != 1 || res[0].State != apirouter.ResReconciled {
		t.Fatalf("reservation state=%+v", res)
	}
	_, _, reserved, _ := e.Store.ProjectBudget(p)
	if reserved != 0 {
		t.Fatalf("project budget reservation leaked: %v", reserved)
	}
}
