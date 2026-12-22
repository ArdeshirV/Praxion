package integration

import (
	"path/filepath"
	"strings"
	"testing"

	"praxion/internal/core"
	"praxion/internal/engine"
)

func setup(t *testing.T) (core.Store, string) {
	t.Helper()
	store := core.Store{Path: filepath.Join(t.TempDir(), "praxion.db")}
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	err := store.Update("ProjectCreated", func(st *core.State) error {
		st.Projects["p"] = core.Project{ID: "p", Name: "proj", Development: "ACTIVE", Acceptance: "NOT_IMPLEMENTED"}
		st.Subprojects["s"] = core.Subproject{ID: "s", ProjectID: "p", Name: "core", Integration: "NOT_INTEGRATED"}
		st.Tasks["t1"] = core.Task{ID: "t1", ProjectID: "p", SubprojectID: "s", State: "COMPLETED", Command: []string{"true"}}
		ev := core.Evidence{ID: "ev1", ProjectID: "p", TaskID: "t1", Outcome: "PASS", Claim: "task passed", Level: "E2"}
		ev.Digest = engine.EvidenceDigest(ev)
		st.Evidence["ev1"] = ev
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return store, "p"
}

func TestValidateAndIntegrateAndAccept(t *testing.T) {
	store, p := setup(t)
	st, _, _ := store.Load()
	v := ValidateProject(st, p)
	if v.Ready {
		t.Fatal("not ready before integration")
	}
	if len(v.Findings) == 0 {
		t.Fatal("expected findings for non-integrated subproject")
	}
	evID, err := IntegrateSubproject(store, p, "s")
	if err != nil || evID == "" {
		t.Fatalf("integrate: %v ev=%s", err, evID)
	}
	st, _, _ = store.Load()
	if st.Subprojects["s"].Integration != "INTEGRATED" {
		t.Fatalf("integration state=%s", st.Subprojects["s"].Integration)
	}
	if st.Evidence[evID].SubprojectID != "s" || st.Evidence[evID].Outcome != "PASS" {
		t.Fatalf("integration evidence=%+v", st.Evidence[evID])
	}
	v = ValidateProject(st, p)
	if !v.Ready {
		t.Fatalf("should be ready after integration: %+v", v)
	}
	accEv, err := AcceptProject(store, p)
	if err != nil || accEv == "" {
		t.Fatalf("accept: %v", err)
	}
	st, _, _ = store.Load()
	if st.Projects[p].Acceptance != "ACCEPTED" {
		t.Fatalf("acceptance=%s", st.Projects[p].Acceptance)
	}
	if _, err := AcceptProject(store, p); err == nil {
		t.Fatal("double acceptance must error")
	}
}

func TestIntegrateRejectsIncompleteWork(t *testing.T) {
	store, p := setup(t)
	// add an unfinished task to the subproject
	err := store.Update("TaskCreated", func(st *core.State) error {
		st.Tasks["t2"] = core.Task{ID: "t2", ProjectID: "p", SubprojectID: "s", State: "READY", Command: []string{"true"}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := IntegrateSubproject(store, p, "s"); err == nil || !strings.Contains(err.Error(), "unfinished") {
		t.Fatalf("expected unfinished rejection, got %v", err)
	}
	if _, err := AcceptProject(store, p); err == nil {
		t.Fatal("accept with incomplete work must fail")
	}
}

func TestIntegrateRequiresEvidence(t *testing.T) {
	store, p := setup(t)
	if err := store.Update("EvidenceRemoved", func(st *core.State) error {
		delete(st.Evidence, "ev1")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := IntegrateSubproject(store, p, "s"); err == nil || !strings.Contains(err.Error(), "no PASS evidence") {
		t.Fatalf("expected evidence requirement, got %v", err)
	}
}

func TestComputeHealth(t *testing.T) {
	s, p := setup(t)
	if err := s.Update("SetBudget", func(st *core.State) error {
		pr := st.Projects[p]
		pr.BudgetUSD = 1.0
		pr.SpentUSD = 0.25
		st.Projects[p] = pr
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateProblem(core.Problem{ProjectID: p, Title: "Open defect", Severity: "CRITICAL"}); err != nil {
		t.Fatal(err)
	}
	h, err := ComputeHealth(s, p)
	if err != nil {
		t.Fatalf("health: %v", err)
	}
	if h.Budget.BudgetUSD != 1.0 || h.Budget.SpentUSD != 0.25 || h.Budget.RemainingUSD != 0.75 || h.Budget.Exhausted {
		t.Fatalf("budget=%+v", h.Budget)
	}
	if h.Problems.Total != 1 || h.Problems.Open != 1 || h.Problems.CriticalOpen != 1 {
		t.Fatalf("problems=%+v", h.Problems)
	}
	if h.ReadyForAccept {
		t.Fatalf("fresh project must not be ready for acceptance: %+v", h)
	}
}

func TestOpenCriticalProblemBlocksAcceptance(t *testing.T) {
	s, p := setup(t)
	if _, err := s.CreateProblem(core.Problem{ProjectID: p, Title: "Critical bug", Severity: "CRITICAL"}); err != nil {
		t.Fatal(err)
	}
	st, _, _ := s.Load()
	v := ValidateProject(st, p)
	if v.Ready {
		t.Fatal("open CRITICAL problem must block readiness")
	}
	if _, err := AcceptProject(s, p); err == nil {
		t.Fatal("accept must fail while a critical problem is open")
	}
	// resolving it (with evidence) unblocks
	prs, _ := s.ListProblems(p, "", "")
	if _, err := s.TransitionProblemStatus(prs[0].ID, core.ProblemReady, "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TransitionProblemStatus(prs[0].ID, core.ProblemInProgress, "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TransitionProblemStatus(prs[0].ID, core.ProblemResolved, "fixed", nil); err != nil {
		t.Fatal(err)
	}
	st, _, _ = s.Load()
	for _, f := range ValidateProject(st, p).Findings {
		if strings.Contains(f, "open critical problem") {
			t.Fatalf("resolved critical problem must not block: %s", f)
		}
	}
}

func TestEmptyProjectCannotBeAccepted(t *testing.T) {
	s := core.Store{Path: filepath.Join(t.TempDir(), "praxion.db")}
	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	if err := s.Update("ProjectCreated", func(st *core.State) error {
		st.Projects["e"] = core.Project{ID: "e", Name: "empty", Development: "ACTIVE", Acceptance: "NOT_IMPLEMENTED"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	st, _, _ := s.Load()
	v := ValidateProject(st, "e")
	if v.Ready {
		t.Fatal("empty project must not be ready for acceptance")
	}
	if _, err := AcceptProject(s, "e"); err == nil {
		t.Fatal("empty project must not be accepted")
	}
}

func TestCancelledTasksDoNotBlockIntegration(t *testing.T) {
	s, p := setup(t)
	if err := s.Update("AddCancelled", func(st *core.State) error {
		st.Tasks["t_cancel"] = core.Task{ID: "t_cancel", ProjectID: p, SubprojectID: "s", State: "CANCELLED"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := IntegrateSubproject(s, p, "s"); err != nil {
		t.Fatalf("cancelled task must not block integration: %v", err)
	}
	st, _, _ := s.Load()
	v := ValidateProject(st, p)
	if !v.Ready {
		t.Fatalf("project with completed + cancelled subproject tasks must be ready: %+v", v)
	}
}

func TestTopLevelCompletedTaskRequiresEvidence(t *testing.T) {
	s, _ := setup(t)
	if err := s.Update("TopLevel", func(st *core.State) error {
		st.Tasks["t_top"] = core.Task{ID: "t_top", ProjectID: "p", State: "COMPLETED"}
		sp := st.Subprojects["s"]
		_ = sp
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	st, _, _ := s.Load()
	v := ValidateProject(st, "p")
	found := false
	for _, f := range v.Findings {
		if strings.Contains(f, "t_top") {
			found = true
		}
	}
	if !found || v.Ready {
		t.Fatalf("top-level completed task without evidence must be flagged: %+v", v)
	}
}

func TestIntegrationRespectsSubprojectDependencyOrder(t *testing.T) {
	s, p := setup(t)
	if err := s.Update("Deps", func(st *core.State) error {
		st.Subprojects["core"] = core.Subproject{ID: "core", ProjectID: p, Name: "core", Integration: "NOT_INTEGRATED"}
		st.Subprojects["app"] = core.Subproject{ID: "app", ProjectID: p, Name: "app", Integration: "NOT_INTEGRATED", Dependencies: []string{"core"}}
		st.Tasks["t_core"] = core.Task{ID: "t_core", ProjectID: p, SubprojectID: "core", State: "COMPLETED", Command: []string{"true"}}
		st.Tasks["t_app"] = core.Task{ID: "t_app", ProjectID: p, SubprojectID: "app", State: "COMPLETED", Command: []string{"true"}}
		for _, id := range []string{"t_core", "t_app"} {
			ev := core.Evidence{ID: "ev_" + id, ProjectID: p, TaskID: id, Outcome: "PASS", Claim: "ok", Level: "E2"}
			ev.Digest = engine.EvidenceDigest(ev)
			st.Evidence[ev.ID] = ev
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := IntegrateSubproject(s, p, "app"); err == nil {
		t.Fatal("dependent subproject must not integrate before its dependency")
	}
	if _, err := IntegrateSubproject(s, p, "core"); err != nil {
		t.Fatalf("core integrate: %v", err)
	}
	if _, err := IntegrateSubproject(s, p, "app"); err != nil {
		t.Fatalf("app integrate after core: %v", err)
	}
}
