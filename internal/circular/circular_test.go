package circular

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"praxion/internal/core"
)

func TestContextSaveLoad(t *testing.T) {
	dir := t.TempDir()
	ctx := &Context{
		Version:          "1.0",
		ProjectID:        "test-project",
		ProjectName:      "Test Project",
		Objective:        "Test objective",
		Status:           "ACTIVE",
		CurrentMilestone: "Initial setup",
	}
	if err := SaveContext(dir, ctx); err != nil {
		t.Fatalf("save: %v", err)
	}

	loaded, err := LoadContext(dir)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if loaded == nil {
		t.Fatal("loaded context is nil")
	}
	if loaded.ProjectID != ctx.ProjectID || loaded.Objective != ctx.Objective {
		t.Fatalf("loaded context mismatch: %+v", loaded)
	}
	if loaded.Version != "1.0" {
		t.Fatalf("version not saved: %s", loaded.Version)
	}
}

func TestContextLoadNotExist(t *testing.T) {
	dir := t.TempDir()
	ctx, err := LoadContext(dir)
	if err != nil {
		t.Fatalf("load error: %v", err)
	}
	if ctx != nil {
		t.Fatalf("expected nil context, got %+v", ctx)
	}
}

func TestContextUpdateFromState(t *testing.T) {
	_ = t.TempDir()
	st := core.NewState()
	p := core.Project{
		ID:          "proj_1",
		Name:        "Test Project",
		Objective:   "Test objective",
		Development: "ACTIVE",
	}
	st.Projects[p.ID] = p
	st.Tasks["task_1"] = core.Task{ID: "task_1", ProjectID: "proj_1", State: "READY", Title: "Task 1"}
	st.Tasks["task_2"] = core.Task{ID: "task_2", ProjectID: "proj_1", State: "COMPLETED", Title: "Task 2"}
	st.Tasks["task_3"] = core.Task{ID: "task_3", ProjectID: "proj_1", State: "BLOCKED", Title: "Task 3"}
	st.Evidence["ev_1"] = core.Evidence{ID: "ev_1", ProjectID: "proj_1"}

	ctx := &Context{Version: "1.0"}
	ctx.UpdateFromState(st, "proj_1")

	if ctx.ProjectID != "proj_1" || ctx.ProjectName != "Test Project" || ctx.Objective != "Test objective" {
		t.Fatalf("project info not updated: %+v", ctx)
	}
	if ctx.Plan.TotalTasks != 3 || ctx.Plan.CompletedTasks != 1 || ctx.Plan.ActiveTasks != 1 || ctx.Plan.BlockedTasks != 1 || ctx.Plan.PendingTasks != 0 {
		t.Fatalf("plan counts wrong: %+v", ctx.Plan)
	}
	if len(ctx.Plan.TopPriorities) != 1 { // Only READY task is "active" for priorities
		t.Fatalf("top priorities wrong: %v", ctx.Plan.TopPriorities)
	}
}

func TestContextDecisionsBlockersRisks(t *testing.T) {
	ctx := &Context{Version: "1.0"}

	// Add decision
	d := Decision{ID: "dec_1", Title: "Use SQLite", Rationale: "Embedded driver", Status: "ACCEPTED", Author: "engineer"}
	ctx.AddDecision(d)
	if len(ctx.Decisions) != 1 || ctx.Decisions[0].Title != "Use SQLite" {
		t.Fatalf("decision not added: %v", ctx.Decisions)
	}

	// Update decision
	d2 := Decision{ID: "dec_1", Title: "Use SQLite", Rationale: "Pure Go driver", Status: "ACCEPTED"}
	ctx.AddDecision(d2)
	if len(ctx.Decisions) != 1 || ctx.Decisions[0].Rationale != "Pure Go driver" {
		t.Fatalf("decision not updated: %v", ctx.Decisions)
	}

	// Add blocker
	b := Blocker{ID: "blk_1", Description: "Missing dependency", Affected: []string{"task_1"}, Status: "OPEN"}
	ctx.AddBlocker(b)
	if len(ctx.Blockers) != 1 {
		t.Fatalf("blocker not added: %v", ctx.Blockers)
	}

	// Add risk
	r := Risk{ID: "risk_1", Description: "Provider API change", Likelihood: "MEDIUM", Impact: "HIGH", Mitigation: "Version pinning", Status: "OPEN"}
	ctx.AddRisk(r)
	if len(ctx.Risks) != 1 {
		t.Fatalf("risk not added: %v", ctx.Risks)
	}
}

func TestContextEvidenceRefsLimit(t *testing.T) {
	ctx := &Context{Version: "1.0"}
	for i := 0; i < 60; i++ {
		ctx.AddEvidenceRef(EvidenceRef{ID: "ev_" + string(rune('0'+i%10)), Claim: "test", Level: "E2", Classification: "PASS", Outcome: "PASS"})
	}
	if len(ctx.EvidenceRefs) != 50 {
		t.Fatalf("evidence refs not limited to 50: %d", len(ctx.EvidenceRefs))
	}
}

func TestContextFormat(t *testing.T) {
	ctx := &Context{
		Version:          "1.0",
		ProjectID:        "proj_1",
		ProjectName:      "Test",
		Objective:        "Test objective",
		Status:           "ACTIVE",
		CurrentMilestone: "Milestone 1",
		LastUpdated:      time.Now().UTC(),
	}
	ctx.Plan.TotalTasks = 5
	ctx.Plan.CompletedTasks = 2
	ctx.Plan.ActiveTasks = 2
	ctx.Plan.BlockedTasks = 1
	ctx.Plan.PendingTasks = 0
	ctx.Plan.TopPriorities = []string{"task_1 Do something", "task_2 Do another"}
	ctx.Blockers = []Blocker{{ID: "blk_1", Description: "Blocked on external", Status: "OPEN", Since: time.Now().UTC()}}
	ctx.Risks = []Risk{{ID: "risk_1", Description: "API change", Likelihood: "HIGH", Impact: "MEDIUM", Status: "OPEN"}}
	ctx.NextSteps = []string{"Run task_1", "Review task_2"}

	formatted := ctx.Format()
	if formatted == "" {
		t.Fatal("format returned empty string")
	}
	// Check key elements present
	for _, s := range []string{"Test", "Test objective", "ACTIVE", "Milestone 1", "5 total", "2 done", "2 active", "1 blocked", "Blocked on external", "API change", "Run task_1"} {
		if !contains(formatted, s) {
			t.Fatalf("format missing %q:\n%s", s, formatted)
		}
	}
}

func TestReconstructionBasic(t *testing.T) {
	dir := t.TempDir()
	// Create minimal workspace
	praxionDir := filepath.Join(dir, ".praxion")
	if err := os.MkdirAll(praxionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Create a minimal valid DB by initializing a store
	store := core.Store{Path: filepath.Join(praxionDir, "praxion.db")}
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	// Add a project
	if err := store.Update("TestProject", func(st *core.State) error {
		st.Projects["proj_1"] = core.Project{ID: "proj_1", Name: "Test", Objective: "Test obj", Development: "ACTIVE"}
		st.Tasks["task_1"] = core.Task{ID: "task_1", ProjectID: "proj_1", State: "READY", Title: "Task 1"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Create a checkpoint
	if err := store.Checkpoint(); err != nil {
		t.Fatal(err)
	}

	rec, err := ReconstructContext(dir, "proj_1")
	if err != nil {
		t.Fatalf("reconstruct: %v", err)
	}
	if rec == nil {
		t.Fatal("reconstruction is nil")
	}
	if rec.Revision == 0 {
		t.Fatal("revision should be > 0")
	}
	if rec.Context == nil {
		t.Fatal("context is nil")
	}
	if rec.Context.ProjectID != "proj_1" {
		t.Fatalf("context project ID mismatch: %s", rec.Context.ProjectID)
	}
	if !rec.WorkspaceState.DBExists {
		t.Fatal("workspace state should show DB exists")
	}
	if len(rec.Checkpoints) == 0 {
		t.Fatal("should have at least one checkpoint")
	}
	// Format should not be empty
	formatted := FormatReconstruction(rec)
	if formatted == "" {
		t.Fatal("format reconstruction empty")
	}
}

func TestReconstructionMissingProject(t *testing.T) {
	dir := t.TempDir()
	praxionDir := filepath.Join(dir, ".praxion")
	if err := os.MkdirAll(praxionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	store := core.Store{Path: filepath.Join(praxionDir, "praxion.db")}
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}

	rec, err := ReconstructContext(dir, "nonexistent")
	if err != nil {
		t.Fatalf("reconstruct: %v", err)
	}
	// Should still return a reconstruction but with inconsistencies
	if rec == nil {
		t.Fatal("reconstruction is nil")
	}
	if rec.Context == nil {
		t.Fatal("context should be created even for missing project")
	}
	// The inconsistency should be detected
	found := false
	for _, inc := range rec.Inconsistencies {
		if contains(inc, "not found") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected 'not found' inconsistency, got: %v", rec.Inconsistencies)
	}
}

func TestSaveReconstruction(t *testing.T) {
	dir := t.TempDir()
	praxionDir := filepath.Join(dir, ".praxion")
	if err := os.MkdirAll(praxionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	store := core.Store{Path: filepath.Join(praxionDir, "praxion.db")}
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	if err := store.Update("TestProject", func(st *core.State) error {
		st.Projects["proj_1"] = core.Project{ID: "proj_1", Name: "Test", Objective: "Test obj", Development: "ACTIVE"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	rec, err := ReconstructContext(dir, "proj_1")
	if err != nil {
		t.Fatalf("reconstruct: %v", err)
	}

	if err := SaveReconstruction(dir, rec); err != nil {
		t.Fatalf("save reconstruction: %v", err)
	}

	// Check file exists
	files, err := os.ReadDir(filepath.Join(dir, DirName, "reconstructions"))
	if err != nil {
		t.Fatalf("read reconstructions dir: %v", err)
	}
	if len(files) != 1 {
		t.Fatalf("expected 1 reconstruction file, got %d", len(files))
	}
}

func contains(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

func TestContextIncludesProblems(t *testing.T) {
	st := core.NewState()
	st.Projects["p"] = core.Project{ID: "p", Name: "proj", Development: "ACTIVE"}
	st.Problems["prb_1"] = core.Problem{ID: "prb_1", ProjectID: "p", Title: "x", Status: core.ProblemDiscovered, Severity: "CRITICAL"}
	st.Problems["prb_2"] = core.Problem{ID: "prb_2", ProjectID: "p", Title: "y", Status: core.ProblemVerified, Severity: "LOW"}
	ctx := &Context{Version: "1.0"}
	ctx.UpdateFromState(st, "p")
	if ctx.Problems.Total != 2 || ctx.Problems.Open != 1 || ctx.Problems.CriticalOpen != 1 {
		t.Fatalf("problems summary=%+v", ctx.Problems)
	}
	if !contains(ctx.Format(), "Problems: 2 total, 1 open, 1 critical-open") {
		t.Fatalf("format missing problem summary: %s", ctx.Format())
	}
}

func TestDetermineNextActionSurfacesProblems(t *testing.T) {
	st := core.NewState()
	st.Projects["p"] = core.Project{ID: "p", Name: "proj", Development: "ACTIVE"}
	st.Problems["prb_1"] = core.Problem{ID: "prb_1", ProjectID: "p", Title: "critical", Severity: "CRITICAL", Status: core.ProblemDiscovered}
	rec := &Reconstruction{Context: &Context{Version: "1.0"}, State: st}
	next := determineNextAction(rec, "p")
	if !strings.Contains(next, "critical open problem") {
		t.Fatalf("next action=%q", next)
	}
	st.Problems["prb_1"] = core.Problem{ID: "prb_1", ProjectID: "p", Title: "critical", Severity: "CRITICAL", Status: core.ProblemVerified}
	rec.State = st
	next = determineNextAction(rec, "p")
	if strings.Contains(next, "critical") {
		t.Fatalf("verified problem must not be surfaced as open: %q", next)
	}
}

func TestReconstructDoesNotWriteContext(t *testing.T) {
	dir := t.TempDir()
	praxionDir := filepath.Join(dir, ".praxion")
	if err := os.MkdirAll(praxionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	store := core.Store{Path: filepath.Join(praxionDir, "praxion.db")}
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	if err := store.Update("P", func(st *core.State) error {
		st.Projects["p"] = core.Project{ID: "p", Name: "p", Development: "ACTIVE"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ReconstructContext(dir, "p"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, DirName, ContextFile)); !os.IsNotExist(err) {
		t.Fatalf("reconstruct must not write context file: err=%v", err)
	}
}
