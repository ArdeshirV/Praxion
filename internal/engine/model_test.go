package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"praxion/internal/core"
	"praxion/internal/discovery"
	"praxion/internal/models"
)

func fakeProvider(t *testing.T, content string) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": content}}},
			"usage":   map[string]int{"prompt_tokens": 100, "completion_tokens": 50},
		})
	}))
	t.Cleanup(ts.Close)
	return ts
}

func modelEngine(t *testing.T, ts *httptest.Server) (Engine, string, string) {
	t.Helper()
	e, p := newEngine(t)
	router, err := models.NewRouter(models.Config{
		Providers: []models.Provider{{Name: "fake", BaseURL: ts.URL + "/v1"}},
		Models: []models.Profile{{
			Name: "fake-model", Provider: "fake", Capabilities: []string{"code"},
			ContextWindow: 32000, CostPer1KIn: 1, CostPer1KOut: 2,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.Router = router
	ws := filepath.Join(t.TempDir(), "ws")
	err = e.Store.Update("TaskCreated", func(st *core.State) error {
		st.Tasks["t_model"] = core.Task{
			ID: "t_model", ProjectID: p, State: "READY", MaxRetries: e.Cfg.MaxRetries,
			Mode: "model", Model: "fake-model", Prompt: "write the file", Workspace: ws,
			OutputPath: "out.txt",
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return e, p, ws
}

func TestModelTaskProducesFileAndInferredEvidence(t *testing.T) {
	ts := fakeProvider(t, "model says hello")
	e, p, ws := modelEngine(t, ts)
	reports, err := e.RunOnce(context.Background(), p, false)
	if err != nil || len(reports) != 1 || reports[0].Outcome != "COMPLETED" {
		t.Fatalf("reports=%+v err=%v", reports, err)
	}
	// Without a verify command the completion is INFERRED (E5 evidence only).
	if reports[0].Detail != "INFERRED" {
		t.Fatalf("detail=%q want INFERRED", reports[0].Detail)
	}
	st, _, _ := e.Store.Load()
	ev := st.Evidence[reports[0].Evidence]
	if ev.Level != "E5" || ev.Outcome != "PASS" {
		t.Fatalf("evidence=%+v", ev)
	}
	// cost = 0.1*1 + 0.05*2 = 0.2
	if ev.CostUSD != 0.2 || ev.Tokens != 150 {
		t.Fatalf("cost=%v tokens=%d", ev.CostUSD, ev.Tokens)
	}
	if !strings.Contains(ev.Limitations, "E5") {
		t.Fatalf("limitations must state the E5 basis: %q", ev.Limitations)
	}
	// output file written in the task workspace
	if reports[0].Outcome == "COMPLETED" {
		b, err := readFile(filepath.Join(ws, "out.txt"))
		if err != nil || string(b) != "model says hello" {
			t.Fatalf("output file: %q err=%v", b, err)
		}
	}
}

func TestModelTaskVerifiedByCommand(t *testing.T) {
	ts := fakeProvider(t, "deliverable-content")
	e, p, _ := modelEngine(t, ts)
	// verify command checks the produced artifact independently
	err := e.Store.Update("TaskUpdated", func(st *core.State) error {
		task := st.Tasks["t_model"]
		task.Verify = []string{"sh", "-c", "grep -q deliverable-content out.txt"}
		st.Tasks["t_model"] = task
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	reports, err := e.RunOnce(context.Background(), p, false)
	if err != nil || len(reports) != 1 || reports[0].Outcome != "COMPLETED" {
		t.Fatalf("reports=%+v err=%v", reports, err)
	}
	if reports[0].Detail != "VERIFIED" {
		t.Fatalf("detail=%q want VERIFIED (independent verify passed)", reports[0].Detail)
	}
}

func TestModelTaskFailsOnProviderErrorAndRetries(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "overloaded", http.StatusServiceUnavailable)
	}))
	defer ts.Close()
	e, p, _ := modelEngine(t, ts)
	e.Cfg.MaxRetries = 0
	// Clear the task-level retry budget so the engine default applies.
	if err := e.Store.Update("TaskRetries", func(st *core.State) error {
		task := st.Tasks["t_model"]
		task.MaxRetries = 0
		st.Tasks["t_model"] = task
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	if s := taskState(t, e, "t_model"); s.State != "BLOCKED" {
		t.Fatalf("state=%s want BLOCKED (retry budget exhausted, task preserved)", s.State)
	}
}

func TestModelBudgetBlocksExecution(t *testing.T) {
	ts := fakeProvider(t, "expensive answer")
	e, p, _ := modelEngine(t, ts)
	e.Cfg.MaxCostUSD = 0.05 // below the 0.2 cost of one call
	// First task runs and records cost 0.2, exceeding the project budget.
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	if s := taskState(t, e, "t_model"); s.State != "COMPLETED" {
		t.Fatalf("first task state=%s want COMPLETED", s.State)
	}
	// A second model task must be blocked by the budget, never silently run.
	err := e.Store.Update("TaskCreated", func(st *core.State) error {
		st.Tasks["t_model2"] = core.Task{
			ID: "t_model2", ProjectID: p, State: "READY", MaxRetries: 0,
			Mode: "model", Model: "fake-model", Prompt: "more", Workspace: t.TempDir(),
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	s := taskState(t, e, "t_model2")
	if s.State != "WAITING" || !strings.Contains(s.Reason, "BLOCKED_BY_BUDGET") {
		t.Fatalf("expected WAITING with BLOCKED_BY_BUDGET reason, state=%s reason=%q", s.State, s.Reason)
	}
}

func readFile(p string) ([]byte, error) {
	return osReadFile(p)
}

func TestModelTaskSkillProvisioning(t *testing.T) {
	var sawPrompt string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		for _, m := range req.Messages {
			if sawPrompt != "" {
				sawPrompt += "\n"
			}
			sawPrompt += m.Content
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`))
	}))
	defer ts.Close()
	e, p, _ := modelEngine(t, ts)
	skillRoot := filepath.Join(t.TempDir(), "skills")
	writeSkillFile(t, skillRoot)
	e.SkillRoots = []string{skillRoot}
	err := e.Store.Update("TaskUpdated", func(st *core.State) error {
		task := st.Tasks["t_model"]
		task.SkillNames = []string{"demo-skill"}
		st.Tasks["t_model"] = task
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	reports, err := e.RunOnce(context.Background(), p, false)
	if err != nil || len(reports) != 1 || reports[0].Outcome != "COMPLETED" {
		t.Fatalf("reports=%+v err=%v", reports, err)
	}
	if !strings.Contains(sawPrompt, "demo-skill") || !strings.Contains(sawPrompt, "skill instructions here") {
		t.Fatalf("skill body not injected verbatim: %q", sawPrompt)
	}
	if !strings.Contains(sawPrompt, "write the file") {
		t.Fatalf("task prompt missing: %q", sawPrompt)
	}
	st, _, _ := e.Store.Load()
	ev := st.Evidence[reports[0].Evidence]
	if !strings.Contains(ev.Limitations, "demo-skill") {
		t.Fatalf("skill usage not recorded in evidence: %q", ev.Limitations)
	}
	// unknown skill fails the task rather than silently running without it
	err = e.Store.Update("TaskUpdated2", func(st *core.State) error {
		task := st.Tasks["t_model"]
		task.State = "READY"
		task.SkillNames = []string{"missing-skill"}
		st.Tasks["t_model"] = task
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	e.Cfg.MaxRetries = 0
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	if s := taskState(t, e, "t_model"); s.State != "BLOCKED" || !strings.Contains(s.Reason, "skill provisioning failed") {
		t.Fatalf("missing skill must block task (preserved, not failed): state=%s reason=%q", s.State, s.Reason)
	}
}

func writeSkillFile(t *testing.T, root string) {
	t.Helper()
	dir := filepath.Join(root, "demo-skill")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := "---\nname: demo-skill\ndescription: demo\n---\nskill instructions here\n"
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDiscoveryMirrorsAcceptedItemsToProblems(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		content := `{"items":[{"id":"disc_1","title":"Missing validation","description":"no input check","category":"defect","observations":["obs"],"confidence":0.8,"impact":"HIGH","risk":"MEDIUM","acceptance_criteria":["rejects bad input"]}]}`
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": content}}},
			"usage":   map[string]int{"prompt_tokens": 10, "completion_tokens": 5},
		})
	}))
	defer ts.Close()
	e, p, _ := modelEngine(t, ts)
	items, _, err := e.DiscoverAndPersist(context.Background(), p, "fake-model")
	if err != nil || len(items) != 1 {
		t.Fatalf("discover: %v items=%d", err, len(items))
	}
	problems, err := e.Store.ListProblems(p, "", "")
	if err != nil || len(problems) != 1 {
		t.Fatalf("problems=%v err=%v", problems, err)
	}
	pr := problems[0]
	if pr.Origin != "discovery" || pr.Title != "Missing validation" || pr.Severity != "HIGH" || pr.Risk != "R2" {
		t.Fatalf("problem=%+v", pr)
	}
	if pr.Acceptance != "rejects bad input" {
		t.Fatalf("acceptance=%q", pr.Acceptance)
	}
	// backlog item carries the linked problem id
	bl, err := e.Store.GetBacklogItems(p, nil)
	if err != nil || len(bl) != 1 {
		t.Fatalf("backlog=%v err=%v", bl, err)
	}
	if bl[0].ProblemID != pr.ID {
		t.Fatalf("backlog problem link=%q want %q", bl[0].ProblemID, pr.ID)
	}
}

func TestRunModelDrivenCycleDiscoveryToExecution(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		prompt := ""
		for _, m := range body.Messages {
			prompt += m.Content
		}
		content := `{"items":[{"id":"disc_1","title":"Run model-driven work","description":"do it","category":"improvement","observations":["obs"],"confidence":0.8,"impact":"MEDIUM","risk":"LOW","acceptance_criteria":["done"]}]}`
		if strings.Contains(prompt, "Prioritize") {
			content = `{"results":[{"item_id":"disc_1","priority":1,"score":0.9,"rationale":"important","dependencies":[]}]}`
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": content}}},
			"usage":   map[string]int{"prompt_tokens": 20, "completion_tokens": 10},
		})
	}))
	defer ts.Close()
	e, p, _ := modelEngine(t, ts)
	// project must be model-driven with a default model
	if err := e.Store.Update("ProjectModel", func(st *core.State) error {
		pj := st.Projects[p]
		pj.Mode = "AUTONOMOUS_EXECUTION"
		pj.Model = "fake-model"
		st.Projects[p] = pj
		// remove the pre-created task so the cycle starts from discovery
		delete(st.Tasks, "t_model")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reports, err := e.RunModelDrivenCycle(context.Background(), p, false)
	if err != nil {
		t.Fatalf("cycle: %v", err)
	}
	_ = reports
	items, _ := e.Store.GetDiscoveryItems(p)
	if len(items) != 1 {
		t.Fatalf("discovery items=%d", len(items))
	}
	backlog, _ := e.Store.GetBacklogItems(p, nil)
	if len(backlog) != 1 || backlog[0].Title != "Run model-driven work" {
		t.Fatalf("backlog=%v", backlog)
	}
	if backlog[0].Priority != 1 {
		t.Fatalf("prioritization not applied: priority=%d", backlog[0].Priority)
	}
	problems, _ := e.Store.ListProblems(p, "", "")
	if len(problems) != 1 || problems[0].Origin != "discovery" {
		t.Fatalf("problems=%v", problems)
	}
}

func TestDiscoverySpendCountedOnce(t *testing.T) {
	ts := fakeProvider(t, `{"items":[]}`)
	e, p, _ := modelEngine(t, ts)
	_, res, err := e.DiscoverAndPersist(context.Background(), p, "fake-model")
	if err != nil {
		t.Fatal(err)
	}
	_, spent, _, err := e.Store.ProjectBudget(p)
	if err != nil {
		t.Fatal(err)
	}
	if spent != res.Cost {
		t.Fatalf("spent=%v want cost=%v", spent, res.Cost)
	}
	total, err := e.getTotalModelCost(p)
	if err != nil {
		t.Fatal(err)
	}
	if total != res.Cost {
		t.Fatalf("total cost=%v must not double count (want %v)", total, res.Cost)
	}
}

func TestDiscoveryBlockedByProjectBudget(t *testing.T) {
	ts := fakeProvider(t, `{"items":[]}`)
	e, p, _ := modelEngine(t, ts)
	if err := e.Store.Update("BudgetExhausted", func(st *core.State) error {
		pr := st.Projects[p]
		pr.BudgetUSD = 1.0
		pr.SpentUSD = 1.0
		st.Projects[p] = pr
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.DiscoverAndPersist(context.Background(), p, "fake-model"); err == nil || !strings.Contains(err.Error(), "BLOCKED_BY_BUDGET") {
		t.Fatalf("expected budget block, got %v", err)
	}
	// Ensure the backlog is non-empty so prioritization would call the model.
	if err := e.Store.SaveBacklogItems([]discovery.BacklogItem{{
		ID: "bl_b", ProjectID: p, Title: "item", Priority: 2, State: discovery.BacklogStateBacklog, Risk: "R1",
	}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.PrioritizeBacklog(context.Background(), p, "fake-model"); err == nil || !strings.Contains(err.Error(), "BLOCKED_BY_BUDGET") {
		t.Fatalf("expected budget block for prioritization, got %v", err)
	}
}

func TestInspectWorkspacePersistsFindingsAsProblems(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module demo\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package demo\n\n// TODO: fix nil\nvar X = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e, p, _ := modelEngine(t, fakeProvider(t, `{"items":[]}`))
	if err := e.Store.Update("WorkspaceSet", func(st *core.State) error {
		pr := st.Projects[p]
		pr.Workspace = dir
		st.Projects[p] = pr
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	rep, created, err := e.InspectWorkspace(p)
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if len(rep.BuildFiles) != 1 || len(rep.Markers) != 1 {
		t.Fatalf("report=%+v", rep)
	}
	if len(created) == 0 {
		t.Fatalf("expected findings persisted as problems: %+v", rep.Findings)
	}
	for _, pr := range created {
		if pr.Origin != "inspection" {
			t.Fatalf("problem origin=%q", pr.Origin)
		}
	}
	// second inspection must not duplicate open problems
	_, created2, err := e.InspectWorkspace(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(created2) != 0 {
		t.Fatalf("second inspection duplicated problems: %+v", created2)
	}
}

func TestValidateRecommendationRejectsBadAndCycles(t *testing.T) {
	ok := discovery.DecompositionRecommendation{
		Subprojects:  []discovery.SubprojectProposal{{Name: "A"}, {Name: "B"}},
		Dependencies: []discovery.DependencyProposal{{From: "A", To: "B", Type: "Dependent"}},
	}
	if err := validateRecommendation(ok); err != nil {
		t.Fatalf("valid recommendation rejected: %v", err)
	}
	dup := discovery.DecompositionRecommendation{Subprojects: []discovery.SubprojectProposal{{Name: "A"}, {Name: "a"}}}
	if err := validateRecommendation(dup); err == nil {
		t.Fatal("duplicate names must be rejected")
	}
	unknown := discovery.DecompositionRecommendation{
		Subprojects:  []discovery.SubprojectProposal{{Name: "A"}},
		Dependencies: []discovery.DependencyProposal{{From: "A", To: "Ghost", Type: "Dependent"}},
	}
	if err := validateRecommendation(unknown); err == nil {
		t.Fatal("unknown dependency target must be rejected")
	}
	self := discovery.DecompositionRecommendation{
		Subprojects:  []discovery.SubprojectProposal{{Name: "A"}},
		Dependencies: []discovery.DependencyProposal{{From: "A", To: "A", Type: "Dependent"}},
	}
	if err := validateRecommendation(self); err == nil {
		t.Fatal("self dependency must be rejected")
	}
	cycle := discovery.DecompositionRecommendation{
		Subprojects: []discovery.SubprojectProposal{{Name: "A"}, {Name: "B"}},
		Dependencies: []discovery.DependencyProposal{
			{From: "A", To: "B", Type: "Dependent"}, {From: "B", To: "A", Type: "Dependent"},
		},
	}
	if err := validateRecommendation(cycle); err == nil {
		t.Fatal("dependency cycle must be rejected")
	}
}

func TestDecomposeBacklogItemPersistsGraph(t *testing.T) {
	// Fake provider returns a valid 2-subproject recommendation with a dependency.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		content := `{"item_id":"bl_1","subproject_count":2,"subprojects":[{"name":"Core","objective":"core work","scope":"s1","deliverables":["core done"],"capabilities":["code"],"risk":"R1"},{"name":"Docs","objective":"docs work","scope":"s2","deliverables":["docs done"],"capabilities":["docs"],"risk":"R0"}],"dependencies":[{"from":"Docs","to":"Core","type":"Dependent","reason":"docs need core"}],"parallel_groups":[["Core"],["Docs"]],"rationale":"split"}`
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": content}}},
			"usage":   map[string]int{"prompt_tokens": 10, "completion_tokens": 5},
		})
	}))
	defer ts.Close()
	e, p, _ := modelEngine(t, ts)
	if err := e.Store.SaveBacklogItems([]discovery.BacklogItem{{
		ID: "bl_1", ProjectID: p, Title: "Big change", Priority: 1, State: discovery.BacklogStateReady, Risk: "R1",
	}}); err != nil {
		t.Fatal(err)
	}
	rec, _, err := e.DecomposeBacklogItem(context.Background(), p, "fake-model", "bl_1")
	if err != nil {
		t.Fatalf("decompose: %v", err)
	}
	if len(rec.Subprojects) != 2 {
		t.Fatalf("rec=%+v", rec)
	}
	// verify subprojects and dependency graph persisted
	st2, _, err := e.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	byName := map[string]core.Subproject{}
	for _, sp := range st2.Subprojects {
		if sp.ProjectID == p {
			count++
			byName[sp.Name] = sp
		}
	}
	if count != 2 {
		t.Fatalf("subprojects persisted=%d want 2", count)
	}
	docs := byName["Docs"]
	if len(docs.Dependencies) != 1 || docs.Dependencies[0] != byName["Core"].ID {
		t.Fatalf("Docs dependencies=%v want [%s]", docs.Dependencies, byName["Core"].ID)
	}
}

func TestRunOnceInspectsWorkspaceWithoutModel(t *testing.T) {
	e, p := newEngine(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module d\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package d\n// TODO: fix\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.Update("WorkspaceSet", func(st *core.State) error {
		pr := st.Projects[p]
		pr.Workspace = dir
		st.Projects[p] = pr
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// project has no READY task; RunOnce would otherwise do nothing
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatalf("run: %v", err)
	}
	problems, err := e.Store.ListProblems(p, "", "")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, pr := range problems {
		if pr.Origin == "inspection" && strings.Contains(pr.Title, "TODO") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected inspection problem persisted: %+v", problems)
	}
	// second run does not duplicate
	before := len(problems)
	_, _ = e.RunOnce(context.Background(), p, false)
	problems2, _ := e.Store.ListProblems(p, "", "")
	if len(problems2) != before {
		t.Fatalf("second run duplicated problems: %d -> %d", before, len(problems2))
	}
}

func TestAutofixTaskAppliesValidatedEditAndVerifies(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module d\n\ngo 1.24\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "a.go"), []byte("package d\n\nfunc Add(a, b int) int { return a - b }\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "a_test.go"), []byte("package d\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) { if Add(2, 3) != 5 { t.Fatal(\"bad\") } }\n"), 0o644)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fixed := "package d\n\nfunc Add(a, b int) int { return a + b }\n"
		content, _ := json.Marshal(map[string]any{
			"rationale": "use addition instead of subtraction",
			"edits":     []map[string]string{{"path": "a.go", "content": fixed}},
		})
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": string(content)}}},
			"usage":   map[string]int{"prompt_tokens": 10, "completion_tokens": 5},
		})
	}))
	defer ts.Close()
	e, p, _ := modelEngine(t, ts)
	if err := e.Store.Update("Setup", func(st *core.State) error {
		pr := st.Projects[p]
		pr.Workspace = dir
		pr.Model = "fake-model"
		st.Projects[p] = pr
		delete(st.Tasks, "t_model")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	problem, _ := e.Store.CreateProblem(core.Problem{ProjectID: p, Title: "Add wrong", Description: "Add returns a-b", Severity: "HIGH"})
	task, err := e.Store.PromoteProblem(problem.ID, core.Task{
		Mode: "autofix", Model: "fake-model", Workspace: dir, TimeoutSeconds: 120,
		Prompt: "Fix Add: it must return a+b",
		Verify: []string{"go", "test", "./..."},
	}, dir, true)
	if err != nil {
		t.Fatal(err)
	}
	reports, err := e.RunOnce(context.Background(), p, false)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	found := false
	for _, r := range reports {
		if r.TaskID == task.ID && r.Outcome == "COMPLETED" && r.Detail == "VERIFIED" {
			found = true
		}
	}
	if !found {
		t.Fatalf("reports=%+v", reports)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "a.go"))
	if !strings.Contains(string(got), "a + b") {
		t.Fatalf("fix not applied: %s", got)
	}
	// problem auto-verified from the verified task
	pr2, _ := e.Store.GetProblem(problem.ID)
	if pr2.Status != core.ProblemVerified {
		t.Fatalf("problem status=%s", pr2.Status)
	}
}

func TestAutofixTaskRevertsWhenVerificationFails(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module d\n\ngo 1.24\n"), 0o644)
	orig := "package d\n\nfunc Add(a, b int) int { return a - b }\n"
	_ = os.WriteFile(filepath.Join(dir, "a.go"), []byte(orig), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "a_test.go"), []byte("package d\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) { if Add(2, 3) != 5 { t.Fatal(\"bad\") } }\n"), 0o644)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// a wrong "fix" that still fails the test
		wrong := "package d\n\nfunc Add(a, b int) int { return a * b }\n"
		content, _ := json.Marshal(map[string]any{
			"rationale": "wrong",
			"edits":     []map[string]string{{"path": "a.go", "content": wrong}},
		})
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": string(content)}}},
			"usage":   map[string]int{"prompt_tokens": 10, "completion_tokens": 5},
		})
	}))
	defer ts.Close()
	e, p, _ := modelEngine(t, ts)
	if err := e.Store.Update("Setup", func(st *core.State) error {
		pr := st.Projects[p]
		pr.Workspace = dir
		pr.Model = "fake-model"
		st.Projects[p] = pr
		delete(st.Tasks, "t_model")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	problem, _ := e.Store.CreateProblem(core.Problem{ProjectID: p, Title: "Add wrong", Severity: "HIGH"})
	task, _ := e.Store.PromoteProblem(problem.ID, core.Task{
		Mode: "autofix", Model: "fake-model", Workspace: dir, TimeoutSeconds: 120,
		Prompt: "Fix Add", Verify: []string{"go", "test", "./..."},
	}, dir, true)
	reports, _ := e.RunOnce(context.Background(), p, false)
	failed := false
	for _, r := range reports {
		if r.TaskID == task.ID && (r.Outcome == "FAILED" || r.Outcome == "BLOCKED") {
			failed = true
		}
	}
	if !failed {
		t.Fatalf("expected preserved failed/blocked outcome, reports=%+v", reports)
	}
	// edits reverted to original content
	got, _ := os.ReadFile(filepath.Join(dir, "a.go"))
	if string(got) != orig {
		t.Fatalf("source not reverted: %s", got)
	}
}

// TestAutonomousUndisclosedDefectEndToEnd is the core acceptance scenario:
// a real Go project with an undisclosed defect (no TODO marker, no manually
// seeded Problem or Task). The cycle must detect the failing test, persist a
// Problem, generate a Task, apply the model's validated fix, verify it, and
// the Problem must become VERIFIED.
func TestAutonomousUndisclosedDefectEndToEnd(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module d\n\ngo 1.24\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "calc.go"), []byte("package d\n\nfunc Mul(a, b int) int { return a + b }\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "calc_test.go"), []byte("package d\n\nimport \"testing\"\n\nfunc TestMul(t *testing.T) { if Mul(3, 4) != 12 { t.Fatal(\"Mul wrong\") } }\n"), 0o644)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := json.Marshal(map[string]any{
			"rationale": "Mul must multiply",
			"edits":     []map[string]string{{"path": "calc.go", "content": "package d\n\nfunc Mul(a, b int) int { return a * b }\n"}},
		})
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": string(body)}}},
			"usage":   map[string]int{"prompt_tokens": 10, "completion_tokens": 5},
		})
	}))
	defer ts.Close()
	e, p, _ := modelEngine(t, ts)
	if err := e.Store.Update("Setup", func(st *core.State) error {
		pr := st.Projects[p]
		pr.Workspace = dir
		pr.Model = "fake-model"
		pr.Mode = "AUTONOMOUS_EXECUTION"
		st.Projects[p] = pr
		delete(st.Tasks, "t_model")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// No Problem and no Task was seeded. Run the model-driven cycle.
	reports, err := e.RunModelDrivenCycle(context.Background(), p, false)
	if err != nil {
		t.Fatalf("cycle: %v", err)
	}
	// the fix must be applied and the workspace test must pass
	got, _ := os.ReadFile(filepath.Join(dir, "calc.go"))
	if !strings.Contains(string(got), "a * b") {
		t.Fatalf("fix not applied: %s (reports=%+v)", got, reports)
	}
	problems, _ := e.Store.ListProblems(p, "", "")
	if len(problems) == 0 {
		t.Fatal("expected a discovered problem")
	}
	verified := false
	for _, pr := range problems {
		if pr.Origin == "inspection" && pr.Status == core.ProblemVerified {
			verified = true
		}
	}
	if !verified {
		t.Fatalf("expected an inspection problem VERIFIED, got %+v", problems)
	}
	// a subsequent cycle must not repeat the completed work
	tasksBefore, _, _ := e.Store.Load()
	nBefore := 0
	for _, tk := range tasksBefore.Tasks {
		if tk.ProjectID == p && tk.State == "COMPLETED" {
			nBefore++
		}
	}
	_, _ = e.RunModelDrivenCycle(context.Background(), p, false)
	tasksAfter, _, _ := e.Store.Load()
	nAfter := 0
	for _, tk := range tasksAfter.Tasks {
		if tk.ProjectID == p && tk.State == "COMPLETED" {
			nAfter++
		}
	}
	if nBefore != 1 || nAfter != 1 {
		t.Fatalf("completed tasks changed across cycles: before=%d after=%d", nBefore, nAfter)
	}
}

func TestAutoPromoteSkipsLowMarkerFindings(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module d\n\ngo 1.24\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "a.go"), []byte("package d\n\n// TODO: tidy later\nfunc A() {}\n"), 0o644)
	e, p, _ := modelEngine(t, fakeProvider(t, `{"items":[]}`))
	if err := e.Store.Update("Setup", func(st *core.State) error {
		pr := st.Projects[p]
		pr.Workspace = dir
		pr.Model = "fake-model"
		pr.Mode = "AUTONOMOUS_EXECUTION"
		st.Projects[p] = pr
		delete(st.Tasks, "t_model")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_, _, _ = e.InspectWorkspace(p)
	ids, err := e.AutoPromoteProblems(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 0 {
		t.Fatalf("LOW TODO marker must not be auto-promoted: %v", ids)
	}
	// A HIGH defect problem is promoted.
	pr, err := e.Store.CreateProblem(core.Problem{ProjectID: p, Title: "Broken", Category: "defect", Origin: "inspection", Severity: "HIGH", Risk: "R1"})
	if err != nil {
		t.Fatal(err)
	}
	_ = pr
	ids, err = e.AutoPromoteProblems(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 {
		t.Fatalf("HIGH defect should be auto-promoted: %v", ids)
	}
}

func TestAutofixPrecheckAcceptsAlreadyFixedWorkspace(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module d\n\ngo 1.24\n"), 0o644)
	// already fixed by an interrupted previous attempt
	_ = os.WriteFile(filepath.Join(dir, "calc.go"), []byte("package d\n\nfunc Mul(a, b int) int { return a * b }\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "calc_test.go"), []byte("package d\n\nimport \"testing\"\n\nfunc TestMul(t *testing.T) { if Mul(3, 4) != 12 { t.Fatal(\"bad\") } }\n"), 0o644)
	calls := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer ts.Close()
	e, p, _ := modelEngine(t, ts)
	if err := e.Store.Update("Setup", func(st *core.State) error {
		pr := st.Projects[p]
		pr.Workspace = dir
		pr.Model = "fake-model"
		st.Projects[p] = pr
		delete(st.Tasks, "t_model")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	problem, _ := e.Store.CreateProblem(core.Problem{ProjectID: p, Title: "Mul wrong", Severity: "HIGH"})
	task, _ := e.Store.PromoteProblem(problem.ID, core.Task{
		Mode: "autofix", Model: "fake-model", Workspace: dir, TimeoutSeconds: 120,
		Retries: 1, // a prior interrupted attempt
		Prompt:  "Fix Mul", Verify: []string{"go", "test", "./..."},
	}, dir, true)
	reports, err := e.RunOnce(context.Background(), p, false)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	ok := false
	for _, r := range reports {
		if r.TaskID == task.ID && r.Outcome == "COMPLETED" && r.Detail == "VERIFIED" {
			ok = true
		}
	}
	if !ok {
		t.Fatalf("reports=%+v", reports)
	}
	if calls != 0 {
		t.Fatalf("model must not be called when verification already passes: calls=%d", calls)
	}
}

func TestModelDrivenDryRunIsReadOnly(t *testing.T) {
	calls := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer ts.Close()
	e, p, _ := modelEngine(t, ts)
	if err := e.Store.Update("Setup", func(st *core.State) error {
		pr := st.Projects[p]
		pr.Model = "fake-model"
		st.Projects[p] = pr
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before, revBefore, _ := e.Store.Load()
	_ = before
	reports, err := e.RunModelDrivenCycle(context.Background(), p, true)
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	_, revAfter, _ := e.Store.Load()
	if calls != 0 {
		t.Fatalf("dry-run called the model %d times", calls)
	}
	if revAfter != revBefore {
		t.Fatalf("dry-run mutated state: revision %d -> %d", revBefore, revAfter)
	}
	planned := 0
	for _, r := range reports {
		if r.Outcome == "PLANNED" {
			planned++
		}
	}
	if planned != 1 {
		t.Fatalf("expected the ready task planned, reports=%+v", reports)
	}
}

// A fresh autofix task must not be certified VERIFIED from a pre-existing
// passing verify command: no fix was attempted for its stated objective.
func TestAutofixFreshTaskDoesNotTrustPreExistingVerification(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module d\n\ngo 1.24\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "calc.go"), []byte("package d\n\nfunc Mul(a, b int) int { return a * b }\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "calc_test.go"), []byte("package d\n\nimport \"testing\"\n\nfunc TestMul(t *testing.T) { if Mul(3, 4) != 12 { t.Fatal(\"bad\") } }\n"), 0o644)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer ts.Close()
	e, p, _ := modelEngine(t, ts)
	if err := e.Store.Update("Setup", func(st *core.State) error {
		pr := st.Projects[p]
		pr.Workspace = dir
		pr.Model = "fake-model"
		st.Projects[p] = pr
		delete(st.Tasks, "t_model")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	problem, _ := e.Store.CreateProblem(core.Problem{ProjectID: p, Title: "Mul wrong", Severity: "HIGH"})
	task, _ := e.Store.PromoteProblem(problem.ID, core.Task{
		Mode: "autofix", Model: "fake-model", Workspace: dir, TimeoutSeconds: 120,
		Prompt: "Fix Mul", Verify: []string{"go", "test", "./..."},
	}, dir, true)
	reports, _ := e.RunOnce(context.Background(), p, false)
	for _, r := range reports {
		if r.TaskID == task.ID && r.Outcome == "COMPLETED" {
			t.Fatalf("fresh task without an attempt must not complete VERIFIED: %+v", reports)
		}
	}
}

func TestRunModelDrivenCycleRespectsOperatingModes(t *testing.T) {
	calls := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer ts.Close()
	e, p, _ := modelEngine(t, ts)
	if err := e.Store.Update("Setup", func(st *core.State) error {
		pr := st.Projects[p]
		pr.Model = "fake-model"
		pr.Mode = "OBSERVE"
		del := []string{}
		_ = del
		delete(st.Tasks, "t_model")
		st.Projects[p] = pr
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RunModelDrivenCycle(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("OBSERVE mode must not call the model: calls=%d", calls)
	}
}

func TestDiscoveryDropsInvalidModelItems(t *testing.T) {
	ts := fakeProvider(t, `{"items":[{"id":"d1","title":"Valid item","description":"ok","category":"defect","observations":[],"confidence":0.5,"impact":"LOW","risk":"LOW"},{"id":"d2","title":"","description":"bad","category":"nope","observations":[],"confidence":9,"impact":"X","risk":"Y"}]}`)
	e, p, _ := modelEngine(t, ts)
	items, _, err := e.DiscoverAndPersist(context.Background(), p, "fake-model")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Title != "Valid item" {
		t.Fatalf("invalid item persisted: %+v", items)
	}
	bl, _ := e.Store.GetBacklogItems(p, nil)
	if len(bl) != 1 || bl[0].Risk != "R1" {
		t.Fatalf("backlog risk must be an R class: %+v", bl)
	}
}

func TestModelOutputPathRejectsSymlinkEscape(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(ws, "link")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if err := ensureInsideWorkspace(ws, filepath.Join(ws, "link")); err == nil {
		t.Fatal("symlink escape must be rejected")
	}
	if err := ensureInsideWorkspace(ws, filepath.Join(ws, "sub")); err != nil {
		// sub does not exist yet; create it
		if mkErr := os.MkdirAll(filepath.Join(ws, "sub"), 0o755); mkErr != nil {
			t.Fatal(mkErr)
		}
		if err := ensureInsideWorkspace(ws, filepath.Join(ws, "sub")); err != nil {
			t.Fatalf("inside path rejected: %v", err)
		}
	}
}

func TestModelTaskStablePromptHashAcrossDynamicContent(t *testing.T) {
	var body []struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		body = append(body, req)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`))
	}))
	defer ts.Close()
	e, p, _ := modelEngine(t, ts)
	skillRoot := filepath.Join(t.TempDir(), "skills")
	writeSkillFile(t, skillRoot)
	e.SkillRoots = []string{skillRoot}
	err := e.Store.Update("TaskUpdated", func(st *core.State) error {
		task := st.Tasks["t_model"]
		task.SkillNames = []string{"demo-skill"}
		task.Prompt = "dynamic task one"
		st.Tasks["t_model"] = task
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	// second task with different dynamic prompt but same stable skills
	err = e.Store.Update("TaskUpdated2", func(st *core.State) error {
		task := st.Tasks["t_model"]
		task.State = "READY"
		task.Prompt = "dynamic task two"
		st.Tasks["t_model"] = task
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	if len(body) != 2 || len(body[0].Messages) != 2 {
		t.Fatalf("expected system+user messages twice: %+v", body)
	}
	if body[0].Messages[0].Content != body[1].Messages[0].Content {
		t.Fatalf("stable system prefix changed across tasks")
	}
	if body[0].Messages[1].Content == body[1].Messages[1].Content {
		t.Fatalf("dynamic user content must differ")
	}
	st, _, _ := e.Store.Load()
	foundHash := false
	for _, ev := range st.Evidence {
		if strings.Contains(ev.Limitations, "prompt_stable_hash=") {
			foundHash = true
		}
	}
	if !foundHash {
		t.Fatal("evidence must record stable prompt hash and cache report state")
	}
}
