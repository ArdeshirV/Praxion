package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"praxion/internal/core"
	"praxion/internal/engine"
)

func newServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	root := t.TempDir()
	store := core.Store{Path: filepath.Join(root, ".praxion", "praxion.db")}
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	s := New(store, engine.DefaultConfig(), root)
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return s, ts
}

func do(t *testing.T, ts *httptest.Server, method, path string, body any) (*http.Response, map[string]any) {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, ts.URL+path, rd)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return resp, out
}

func mustProject(t *testing.T, ts *httptest.Server) string {
	t.Helper()
	resp, out := do(t, ts, "POST", "/projects", map[string]string{"name": "api-test", "objective": "verify the API"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create project: %d %v", resp.StatusCode, out)
	}
	return out["id"].(string)
}

func TestProjectLifecycleOverAPI(t *testing.T) {
	_, ts := newServer(t)
	// duplicate name rejected
	do(t, ts, "POST", "/projects", map[string]string{"name": "x"})
	if resp, _ := do(t, ts, "POST", "/projects", map[string]string{"name": "x"}); resp.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate project must 409, got %d", resp.StatusCode)
	}
	pid := mustProject(t, ts)
	resp, out := do(t, ts, "GET", "/projects/"+pid, nil)
	if resp.StatusCode != 200 || out["name"] != "api-test" {
		t.Fatalf("get project: %d %v", resp.StatusCode, out)
	}
	if resp, _ := do(t, ts, "GET", "/projects/nope", nil); resp.StatusCode != http.StatusNotFound {
		t.Fatal("unknown project must 404")
	}
	// health reflects storage integrity
	if resp, out := do(t, ts, "GET", "/health", nil); resp.StatusCode != 200 || out["status"] != "ok" {
		t.Fatalf("health: %d %v", resp.StatusCode, out)
	}
}

func TestTaskPlanExecuteOverAPI(t *testing.T) {
	_, ts := newServer(t)
	pid := mustProject(t, ts)

	// Create an executable task and a dependent one.
	resp, out := do(t, ts, "POST", "/tasks", map[string]any{
		"project_id": pid, "title": "produce", "command": []string{"sh", "-c", "echo artifact > artifact"},
		"verify": []string{"sh", "-c", "test -f artifact"}, "state": "READY", "priority": 0,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create task: %d %v", resp.StatusCode, out)
	}
	produceID := out["id"].(string)
	if !strings.Contains(out["workspace"].(string), "workspaces") {
		t.Fatalf("workspace not resolved: %v", out["workspace"])
	}
	resp, out = do(t, ts, "POST", "/tasks", map[string]any{
		"project_id": pid, "title": "blocked", "command": []string{"sh", "-c", "exit 0"},
		"dependencies": []string{produceID}, "state": "READY",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create dependent: %d %v", resp.StatusCode, out)
	}

	// Plan must show produce executable, blocked waiting.
	resp, plan := do(t, ts, "GET", "/projects/"+pid+"/plan", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("plan: %d %v", resp.StatusCode, plan)
	}
	if len(plan["executable"].([]any)) != 1 {
		t.Fatalf("plan executable: %v", plan)
	}

	// Dry-run execution must not change state.
	resp, run := do(t, ts, "POST", "/executions", map[string]any{"project_id": pid, "dry_run": true})
	if resp.StatusCode != 200 {
		t.Fatalf("dry run: %d %v", resp.StatusCode, run)
	}
	resp, task := do(t, ts, "GET", "/tasks/"+produceID, nil)
	if task["state"] != "READY" {
		t.Fatalf("dry-run must not execute, state=%v", task["State"])
	}

	// Real execution completes the whole chain with verification.
	resp, run = do(t, ts, "POST", "/executions", map[string]any{"project_id": pid})
	if resp.StatusCode != 200 {
		t.Fatalf("run: %d %v", resp.StatusCode, run)
	}
	reports := run["reports"].([]any)
	if len(reports) != 2 {
		t.Fatalf("expected 2 completed tasks, got %v", reports)
	}
	resp, task = do(t, ts, "GET", "/tasks/"+produceID, nil)
	if task["state"] != "COMPLETED" {
		t.Fatalf("produce state=%v", task["State"])
	}

	// Status aggregates evidence and incomplete work honestly.
	resp, status := do(t, ts, "GET", "/projects/"+pid+"/status", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("status: %d %v", resp.StatusCode, status)
	}
	evidence := status["evidence_outcomes"].(map[string]any)
	if evidence["PASS"] == nil || evidence["PASS"].(float64) < 3 {
		t.Fatalf("evidence outcomes: %v", evidence)
	}
}

func TestApprovalGatingOverAPI(t *testing.T) {
	_, ts := newServer(t)
	pid := mustProject(t, ts)
	resp, out := do(t, ts, "POST", "/tasks", map[string]any{
		"project_id": pid, "title": "consequential", "command": []string{"sh", "-c", "exit 0"},
		"risk": "R2", "state": "READY",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %v", resp.StatusCode, out)
	}
	id := out["id"].(string)
	_, plan := do(t, ts, "GET", "/projects/"+pid+"/plan", nil)
	if len(plan["executable"].([]any)) != 0 {
		t.Fatal("unapproved R2 task must not be executable")
	}
	if len(plan["waiting"].([]any)) != 1 {
		t.Fatalf("R2 task must be waiting for approval: %v", plan)
	}
	resp, out = do(t, ts, "POST", "/tasks/"+id+"/approve", map[string]string{"decision": "approve"})
	if resp.StatusCode != 200 || out["approved"] != true {
		t.Fatalf("approve: %d %v", resp.StatusCode, out)
	}
	_, plan = do(t, ts, "GET", "/projects/"+pid+"/plan", nil)
	if len(plan["executable"].([]any)) != 1 {
		t.Fatal("approved R2 task must be executable")
	}
	// Rejecting revokes.
	do(t, ts, "POST", "/tasks/"+id+"/approve", map[string]string{"decision": "reject"})
	_, plan = do(t, ts, "GET", "/projects/"+pid+"/plan", nil)
	if len(plan["executable"].([]any)) != 0 {
		t.Fatal("rejected task must not be executable")
	}
}

func TestTokenAuth(t *testing.T) {
	root := t.TempDir()
	store := core.Store{Path: filepath.Join(root, "praxion.db")}
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PRAXION_API_TOKEN", "secret-token")
	s := New(store, engine.DefaultConfig(), root)
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	resp, _ := do(t, ts, "GET", "/health", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated request must 401, got %d", resp.StatusCode)
	}
	req, _ := http.NewRequest("GET", ts.URL+"/health", nil)
	req.Header.Set("Authorization", "Bearer secret-token")
	resp2, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp2.StatusCode != 200 {
		t.Fatalf("authenticated request must succeed, got %d", resp2.StatusCode)
	}
}

func TestCapabilitiesAreHonest(t *testing.T) {
	_, ts := newServer(t)
	resp, caps := do(t, ts, "GET", "/capabilities", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("capabilities: %d", resp.StatusCode)
	}
	for _, notImpl := range caps["not_implemented"].([]any) {
		if strings.Contains(strings.Join(mustStringSlice(caps["operations"].([]any)), ","), notImpl.(string)) {
			t.Fatalf("capability %v claimed in both implemented and not-implemented", notImpl)
		}
	}
}

func mustStringSlice(in []any) []string {
	out := make([]string, 0, len(in))
	for _, v := range in {
		out = append(out, v.(string))
	}
	return out
}

var _ = os.Getenv

func TestIntegrationAndAcceptanceEndpoints(t *testing.T) {
	_, ts := newServer(t)
	pid := mustProject(t, ts)
	// subproject with a task that completes
	resp, out := do(t, ts, "POST", "/tasks", map[string]any{
		"project_id": pid, "title": "build core", "command": []string{"sh", "-c", "exit 0"}, "state": "READY",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create task: %d %v", resp.StatusCode, out)
	}
	// validation must not be ready before work is done and integrated
	resp, val := do(t, ts, "GET", "/projects/"+pid+"/validate", nil)
	if resp.StatusCode != 200 || val["ready_for_acceptance"] != false {
		t.Fatalf("validate: %d %v", resp.StatusCode, val)
	}
	// accept must be refused
	if resp, _ := do(t, ts, "POST", "/projects/"+pid+"/accept", map[string]any{}); resp.StatusCode != http.StatusConflict {
		t.Fatalf("accept before ready must 409, got %d", resp.StatusCode)
	}
	// execute the task
	if resp, _ := do(t, ts, "POST", "/executions", map[string]any{"project_id": pid}); resp.StatusCode != 200 {
		t.Fatalf("execution failed: %d", resp.StatusCode)
	}
	// project with no subprojects has nothing to integrate; validate is ready
	resp, val = do(t, ts, "GET", "/projects/"+pid+"/validate", nil)
	if resp.StatusCode != 200 || val["ready_for_acceptance"] != true {
		t.Fatalf("validate after completion: %d %v", resp.StatusCode, val)
	}
	// accept now succeeds with evidence
	resp, acc := do(t, ts, "POST", "/projects/"+pid+"/accept", map[string]any{})
	if resp.StatusCode != 200 || acc["acceptance"] != "ACCEPTED" || acc["evidence"] == "" {
		t.Fatalf("accept: %d %v", resp.StatusCode, acc)
	}
}

func TestGovernanceParityEndpoints(t *testing.T) {
	_, ts := newServer(t)
	pid := mustProject(t, ts)

	// operating mode change via API
	if resp, _ := do(t, ts, "PUT", "/projects/"+pid+"/mode", map[string]string{"mode": "bogus"}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid mode must 400, got %d", resp.StatusCode)
	}
	resp, out := do(t, ts, "PUT", "/projects/"+pid+"/mode", map[string]string{"mode": "observe"})
	if resp.StatusCode != 200 || out["mode"] != "OBSERVE" {
		t.Fatalf("mode: %d %v", resp.StatusCode, out)
	}

	// manual evidence registration
	resp, ev := do(t, ts, "POST", "/evidence", map[string]any{
		"project_id": pid, "claim": "manual observation", "source": "inspection", "level": "E1",
		"classification": "VERIFIED", "outcome": "PASS",
	})
	if resp.StatusCode != http.StatusCreated || ev["id"] == "" {
		t.Fatalf("evidence create: %d %v", resp.StatusCode, ev)
	}
	if ev["level"] != "E1" || ev["outcome"] != "PASS" || ev["digest"] == "" {
		t.Fatalf("evidence fields: %v", ev)
	}

	// continue: in OBSERVE mode no execution happens and the counter increments
	if resp, _ := do(t, ts, "POST", "/projects/"+pid+"/continue", nil); resp.StatusCode != 200 {
		t.Fatalf("continue: %d", resp.StatusCode)
	}
	// the journal endpoint returns array of events (decode as array)
	jr, err := ts.Client().Get(ts.URL + "/projects/" + pid + "/journal?limit=50")
	if err != nil {
		t.Fatal(err)
	}
	var events []map[string]any
	if err := json.NewDecoder(jr.Body).Decode(&events); err != nil {
		t.Fatalf("journal decode: %v", err)
	}
	if len(events) == 0 {
		t.Fatal("journal must contain events")
	}
	sawMode := false
	for _, e := range events {
		if e["kind"] == "OperatingModeChanged" {
			sawMode = true
		}
	}
	if !sawMode {
		t.Fatal("journal missing OperatingModeChanged event")
	}
}

func TestApprovalsDecisionAlias(t *testing.T) {
	_, ts := newServer(t)
	pid := mustProject(t, ts)
	_, out := do(t, ts, "POST", "/tasks", map[string]any{
		"project_id": pid, "title": "risky", "command": []string{"sh", "-c", "exit 0"}, "risk": "R3", "state": "READY",
	})
	id := out["id"].(string)
	resp, res := do(t, ts, "POST", "/approvals/"+id+"/decision", map[string]string{"decision": "approve"})
	if resp.StatusCode != 200 || res["approved"] != true {
		t.Fatalf("approval alias: %d %v", resp.StatusCode, res)
	}
}

func TestCancelRunningExecutionIsTruthful(t *testing.T) {
	_, ts := newServer(t)
	pid := mustProject(t, ts)
	resp, out := do(t, ts, "POST", "/tasks", map[string]any{
		"project_id": pid, "title": "long", "command": []string{"sh", "-c", "sleep 30"},
		"state": "READY",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create task: %d %v", resp.StatusCode, out)
	}
	taskID := out["id"].(string)

	done := make(chan struct{})
	go func() {
		defer close(done)
		do(t, ts, "POST", "/executions", map[string]any{"project_id": pid})
	}()

	// Wait for the execution to be persisted as RUNNING.
	var execID string
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		_, list := do(t, ts, "GET", "/projects/"+pid+"/executions", nil)
		execs, _ := list["executions"].([]any)
		if len(execs) > 0 {
			e := execs[0].(map[string]any)
			if e["status"] == "RUNNING" {
				execID, _ = e["id"].(string)
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if execID == "" {
		t.Fatal("no RUNNING execution appeared")
	}
	resp, cancel := do(t, ts, "POST", "/executions/"+execID+"/cancel", nil)
	if resp.StatusCode != http.StatusOK || cancel["status"] != "cancelled" {
		t.Fatalf("cancel: %d %v", resp.StatusCode, cancel)
	}
	<-done
	_, task := do(t, ts, "GET", "/tasks/"+taskID, nil)
	if task["state"] != "CANCELLED" {
		t.Fatalf("task after cancel: %v", task["state"])
	}
	_, exec := do(t, ts, "GET", "/executions/"+execID, nil)
	if exec["status"] != "CANCELLED" {
		t.Fatalf("execution after cancel: %v", exec["status"])
	}
	// A non-running execution cannot be cancelled a second time.
	resp, _ = do(t, ts, "POST", "/executions/"+execID+"/cancel", nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("second cancel must 400, got %d", resp.StatusCode)
	}
}

func TestProblemsOverAPI(t *testing.T) {
	_, ts := newServer(t)
	pid := mustProject(t, ts)
	resp, out := do(t, ts, "POST", "/projects/"+pid+"/problems", map[string]any{
		"title": "Missing retry", "description": "no retry on timeout", "category": "defect", "severity": "HIGH", "priority": 1,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create problem: %d %v", resp.StatusCode, out)
	}
	id := out["id"].(string)
	// duplicate refused
	resp, _ = do(t, ts, "POST", "/projects/"+pid+"/problems", map[string]any{"title": "missing RETRY"})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate must 409, got %d", resp.StatusCode)
	}
	// valid lifecycle + evidence requirement
	for _, st := range []string{"READY", "IN_PROGRESS", "RESOLVED"} {
		resp, _ = do(t, ts, "POST", "/problems/"+id+"/status", map[string]string{"status": st})
		if resp.StatusCode != 200 {
			t.Fatalf("-> %s: %d", st, resp.StatusCode)
		}
	}
	resp, _ = do(t, ts, "POST", "/problems/"+id+"/status", map[string]string{"status": "VERIFIED"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("VERIFIED without evidence must 400, got %d", resp.StatusCode)
	}
	resp, out = do(t, ts, "POST", "/problems/"+id+"/status", map[string]any{"status": "VERIFIED", "evidence": []string{"ev_1"}})
	if resp.StatusCode != 200 || out["status"] != "VERIFIED" {
		t.Fatalf("verify: %d %v", resp.StatusCode, out)
	}
	_, sum := do(t, ts, "GET", "/projects/"+pid+"/problems/summary", nil)
	if sum["total"].(float64) != 1 || sum["open"].(float64) != 0 {
		t.Fatalf("summary: %v", sum)
	}
	resp, _ = do(t, ts, "GET", "/projects/"+pid+"/problems?status=VERIFIED", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("list filtered: %d", resp.StatusCode)
	}
}

func TestProjectStatusIncludesProblems(t *testing.T) {
	_, ts := newServer(t)
	pid := mustProject(t, ts)
	if resp, out := do(t, ts, "POST", "/projects/"+pid+"/problems", map[string]any{"title": "gap", "severity": "CRITICAL"}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("create problem: %d %v", resp.StatusCode, out)
	}
	_, st := do(t, ts, "GET", "/projects/"+pid+"/status", nil)
	ps, _ := st["problems"].(map[string]any)
	if ps == nil || ps["total"].(float64) != 1 || ps["critical_open"].(float64) != 1 {
		t.Fatalf("status problems=%v", st["problems"])
	}
}

func TestCycleEndpointRunsModelDrivenCycle(t *testing.T) {
	_, ts := newServer(t)
	pid := mustProject(t, ts)
	// Project in default mode with no model configured: cycle endpoint runs
	// RunOnce (no executable work) and returns 200 with an empty report list.
	resp, out := do(t, ts, "POST", "/projects/"+pid+"/cycle", map[string]any{})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cycle: %d %v", resp.StatusCode, out)
	}
	if out["project_id"] != pid {
		t.Fatalf("project_id=%v", out["project_id"])
	}
}

func TestCapabilitiesIncludesCycle(t *testing.T) {
	_, ts := newServer(t)
	_, caps := do(t, ts, "GET", "/capabilities", nil)
	ops := mustStringSlice(caps["operations"].([]any))
	found := false
	for _, o := range ops {
		if o == "cycle" {
			found = true
		}
	}
	if !found {
		t.Fatalf("capabilities missing cycle: %v", ops)
	}
}

func TestInspectWorkspaceEndpoint(t *testing.T) {
	_, ts := newServer(t)
	resp, out := do(t, ts, "POST", "/projects", map[string]any{"name": "insp", "objective": "o"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %v", resp.StatusCode, out)
	}
	pid := out["id"].(string)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module x\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "x.go"), []byte("package x\n// FIXME: bug\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resp, out = do(t, ts, "PUT", "/projects/"+pid, map[string]any{"workspace": dir})
	if resp.StatusCode != 200 {
		t.Fatalf("update workspace: %d %v", resp.StatusCode, out)
	}
	resp, out = do(t, ts, "POST", "/projects/"+pid+"/inspect", map[string]any{})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("inspect: %d %v", resp.StatusCode, out)
	}
	if out["report"] == nil {
		t.Fatalf("missing report: %v", out)
	}
}
