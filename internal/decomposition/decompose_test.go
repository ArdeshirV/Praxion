package decomposition

import (
	"testing"

	"praxion/internal/core"
)

func testState() core.State {
	st := core.NewState()
	st.Projects["p"] = core.Project{ID: "p", Name: "proj", Development: "ACTIVE"}
	st.Subprojects["sub_a"] = core.Subproject{ID: "sub_a", ProjectID: "p", Name: "A"}
	st.Subprojects["sub_b"] = core.Subproject{ID: "sub_b", ProjectID: "p", Name: "B", Dependencies: []string{"sub_a"}}
	st.Subprojects["sub_c"] = core.Subproject{ID: "sub_c", ProjectID: "p", Name: "C"}
	st.Subprojects["sub_empty"] = core.Subproject{ID: "sub_empty", ProjectID: "p", Name: "E"}
	st.Tasks["t_a1"] = core.Task{ID: "t_a1", ProjectID: "p", SubprojectID: "sub_a", State: "COMPLETED", Workspace: "/w/a", Resources: []string{"db"}}
	st.Tasks["t_a2"] = core.Task{ID: "t_a2", ProjectID: "p", SubprojectID: "sub_a", State: "READY", Workspace: "/w/a", Command: []string{"true"}}
	st.Tasks["t_b1"] = core.Task{ID: "t_b1", ProjectID: "p", SubprojectID: "sub_b", State: "READY", Workspace: "/w/b", Command: []string{"true"}, Dependencies: []string{"t_a1"}}
	st.Tasks["t_c1"] = core.Task{ID: "t_c1", ProjectID: "p", SubprojectID: "sub_c", State: "READY", Workspace: "/w/c", Command: []string{"true"}, Resources: []string{"db"}}
	st.Tasks["t_free"] = core.Task{ID: "t_free", ProjectID: "p", State: "READY", Command: []string{"true"}, Workspace: "/w/free"}
	return st
}

func TestAnalyzeIndependenceAndOrder(t *testing.T) {
	report, err := Analyze(testState(), "p")
	if err != nil {
		t.Fatal(err)
	}
	// Integration order: A before B; C and empty are level-0.
	if report.IntegrationOrder[0] != "sub_a" {
		t.Fatalf("integration order: %v", report.IntegrationOrder)
	}
	if len(report.ParallelGroups) < 2 || len(report.ParallelGroups[0]) != 3 {
		t.Fatalf("parallel groups: %v", report.ParallelGroups)
	}
	// B is dependent on A via both subproject dep and task dep.
	b := find(report.Subprojects, "sub_b")
	if len(b.Couplings["sub_a"]) == 0 {
		t.Fatalf("B-A couplings empty: %+v", b.Couplings)
	}
	if !hasClass(b.Couplings["sub_a"], Dependent) || !hasClass(b.Couplings["sub_a"], IntegrationCoupled) {
		t.Fatalf("expected dependent+integration-coupled, got %v", b.Couplings["sub_a"])
	}
	// A and C share the "db" resource.
	a := find(report.Subprojects, "sub_a")
	if !hasClass(a.Couplings["sub_c"], ResourceCoupled) {
		t.Fatalf("expected resource-coupling A-C, got %v", a.Couplings)
	}
	// C is independent of B.
	c := find(report.Subprojects, "sub_c")
	if _, coupled := c.Couplings["sub_b"]; coupled {
		t.Fatalf("C-B should be independent, got %v", c.Couplings["sub_b"])
	}
}

func TestDerivedStatusesAndFindings(t *testing.T) {
	report, err := Analyze(testState(), "p")
	if err != nil {
		t.Fatal(err)
	}
	if find(report.Subprojects, "sub_empty").DerivedStatus != "PLANNED" {
		t.Fatal("empty subproject must be PLANNED")
	}
	if find(report.Subprojects, "sub_a").DerivedStatus != "IN_PROGRESS" {
		t.Fatalf("A derived status: %s", find(report.Subprojects, "sub_a").DerivedStatus)
	}
	// All tasks completed -> COMPLETED.
	st := testState()
	setTaskState(st, "t_a2", "COMPLETED")
	setTaskState(st, "t_b1", "COMPLETED")
	rep2, _ := Analyze(st, "p")
	if find(rep2.Subprojects, "sub_a").DerivedStatus != "COMPLETED" {
		t.Fatal("A must be COMPLETED when all its tasks are")
	}
	// Findings: unassigned task, empty subproject, missing contract/acceptance.
	joined := ""
	for _, f := range report.Findings {
		joined += f + "\n"
	}
	if !containsStr(joined, "no subproject") || !containsStr(joined, "no tasks") ||
		!containsStr(joined, "no recorded contract") || !containsStr(joined, "no acceptance criteria") {
		t.Fatalf("findings incomplete: %v", report.Findings)
	}
}

func TestCycleDetection(t *testing.T) {
	st := testState()
	setSubDeps(st, "sub_b", []string{"sub_c"})
	setSubDeps(st, "sub_c", []string{"sub_b"})
	report, err := Analyze(st, "p")
	if err != nil {
		t.Fatal(err)
	}
	if !containsStr(join(report.Findings), "cycle") {
		t.Fatalf("cycle must be reported: %v", report.Findings)
	}
}

func TestUnknownProject(t *testing.T) {
	if _, err := Analyze(testState(), "nope"); err == nil {
		t.Fatal("unknown project must fail")
	}
}

func setTaskState(st core.State, id, state string) {
	t := st.Tasks[id]
	t.State = state
	st.Tasks[id] = t
}

func setSubDeps(st core.State, id string, deps []string) {
	sp := st.Subprojects[id]
	sp.Dependencies = deps
	st.Subprojects[id] = sp
}

func find(subs []SubprojectAnalysis, id string) SubprojectAnalysis {
	for _, s := range subs {
		if s.ID == id {
			return s
		}
	}
	panic("missing " + id)
}

func hasClass(classes []string, want string) bool {
	return containsStr(join2(classes), want)
}

func join2(s []string) string {
	out := ""
	for _, v := range s {
		out += v + " "
	}
	return out
}

func join(s []string) string {
	out := ""
	for _, v := range s {
		out += v + "\n"
	}
	return out
}

func containsStr(haystack, needle string) bool {
	return len(haystack) >= len(needle) && (haystack == needle || indexOf(haystack, needle) >= 0)
}

func indexOf(h, n string) int {
	for i := 0; i+len(n) <= len(h); i++ {
		if h[i:i+len(n)] == n {
			return i
		}
	}
	return -1
}
