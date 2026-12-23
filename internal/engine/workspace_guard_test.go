package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"praxion/internal/core"
)

func TestWorkspaceContainmentAtExecutionBoundary(t *testing.T) {
	e, p := newEngine(t)
	parent := t.TempDir()
	allowed := filepath.Join(parent, "allowed")
	outside := filepath.Join(parent, "outside")
	for _, d := range []string{allowed, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(allowed, "link")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if err := e.Store.Update("ProjectWS", func(st *core.State) error {
		pr := st.Projects[p]
		pr.Workspace = allowed
		st.Projects[p] = pr
		st.Tasks["t_outside"] = core.Task{ID: "t_outside", ProjectID: p, State: "READY",
			Command: []string{"sh", "-c", "echo escaped > pwn.txt"}, Workspace: outside}
		st.Tasks["t_link"] = core.Task{ID: "t_link", ProjectID: p, State: "READY",
			Command: []string{"sh", "-c", "echo escaped > pwn.txt"}, Workspace: filepath.Join(allowed, "link")}
		st.Tasks["t_root"] = core.Task{ID: "t_root", ProjectID: p, State: "READY",
			Command: []string{"sh", "-c", "true"}, Workspace: "/"}
		st.Tasks["t_ok"] = core.Task{ID: "t_ok", ProjectID: p, State: "READY",
			Command: []string{"sh", "-c", "echo ok > ok.txt"}, Workspace: filepath.Join(allowed, "sub")}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reports, err := e.RunOnce(context.Background(), p, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range reports {
		if r.TaskID == "t_ok" && r.Outcome != "COMPLETED" {
			t.Fatalf("authorized workspace task should complete: %+v", r)
		}
		if (r.TaskID == "t_outside" || r.TaskID == "t_link" || r.TaskID == "t_root") && r.Outcome == "COMPLETED" {
			t.Fatalf("unauthorized workspace executed: %+v", r)
		}
	}
	if _, err := os.Stat(filepath.Join(outside, "pwn.txt")); err == nil {
		t.Fatal("command escaped authorized project workspace")
	}
	if _, err := os.Stat(filepath.Join(allowed, "sub", "ok.txt")); err != nil {
		t.Fatal("authorized task did not run in its workspace")
	}
}

func TestEvidenceDependencyRequiresVerifiedPassFromSameProject(t *testing.T) {
	e, p := newEngine(t)
	if err := e.Store.Update("Tasks", func(st *core.State) error {
		st.Tasks["a"] = core.Task{ID: "a", ProjectID: p, State: "COMPLETED", Command: []string{"true"}}
		st.Tasks["b"] = core.Task{ID: "b", ProjectID: p, State: "READY", Command: []string{"sh", "-c", "echo b > b.txt"},
			EvidenceDependencies: []string{"a"}, Workspace: t.TempDir()}
		// Unverified evidence (INFERRED / non-PASS) is not enough.
		st.Evidence["e1"] = core.Evidence{ID: "e1", ProjectID: p, TaskID: "a", Outcome: "PASS", Classification: "INFERRED"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if st, _, _ := e.Store.Load(); core.Ready(st, st.Tasks["b"]) == "" {
		t.Fatal("task must not be ready without verified PASS evidence")
	}
	if err := e.Store.Update("Verified", func(st *core.State) error {
		st.Evidence["e2"] = core.Evidence{ID: "e2", ProjectID: p, TaskID: "a", Outcome: "PASS", Classification: "VERIFIED", Source: "verification"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if st, _, _ := e.Store.Load(); core.Ready(st, st.Tasks["b"]) != "" {
		t.Fatalf("task should be ready with verified evidence: %s", core.Ready(st, st.Tasks["b"]))
	}
}

func TestConcurrentMaterializationCreatesOneTask(t *testing.T) {
	e, p := newEngine(t)
	if err := e.Store.Update("Req", func(st *core.State) error {
		st.Requirements["r1"] = core.Requirement{ID: "r1", ProjectID: p, Description: "work",
			Command: []string{"sh", "-c", "true"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 4)
	for i := 0; i < 4; i++ {
		go func() {
			_, err := e.ReassessProject(p, "concurrent")
			done <- err
		}()
	}
	for i := 0; i < 4; i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	st, _, _ := e.Store.Load()
	req := st.Requirements["r1"]
	if req.TaskID == "" {
		t.Fatal("requirement not linked")
	}
	count := 0
	for _, tk := range st.Tasks {
		if tk.ProjectID == p && strings.HasPrefix(tk.Reason, "materialized from requirement r1") {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected exactly one materialized task, got %d", count)
	}
}

func TestMaterializedWorkspaceStableAcrossReassessmentAndRestart(t *testing.T) {
	e, p := newEngine(t)
	if err := e.Store.Update("Req", func(st *core.State) error {
		st.Requirements["r1"] = core.Requirement{ID: "r1", ProjectID: p, Description: "work", Command: []string{"sh", "-c", "true"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ReassessProject(p, "first"); err != nil {
		t.Fatal(err)
	}
	st, _, _ := e.Store.Load()
	tid := st.Requirements["r1"].TaskID
	ws := st.Tasks[tid].Workspace
	if ws == "" {
		t.Fatal("materialized task has no workspace")
	}
	// Repeated reassessment must not change workspace or create a new task.
	if _, err := e.ReassessProject(p, "second"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ReassessProject(p, "third"); err != nil {
		t.Fatal(err)
	}
	st2, _, _ := e.Store.Load()
	if st2.Tasks[tid].Workspace != ws || st2.Requirements["r1"].TaskID != tid {
		t.Fatalf("workspace/link changed across reassessment: %q -> %q", ws, st2.Tasks[tid].Workspace)
	}
	// Reopen the same database to simulate process restart.
	e2 := Engine{Store: core.Store{Path: e.Store.Path}, Cfg: e.Cfg}
	st3, _, err := e2.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if st3.Tasks[tid].Workspace != ws {
		t.Fatalf("workspace changed across restart: %q -> %q", ws, st3.Tasks[tid].Workspace)
	}
	if count := len(st3.Tasks); count != 1 {
		t.Fatalf("unexpected task count: %d", count)
	}
}

func TestMaterializationIsSingleTransaction(t *testing.T) {
	e, p := newEngine(t)
	if err := e.Store.Update("Req", func(st *core.State) error {
		st.Requirements["r1"] = core.Requirement{ID: "r1", ProjectID: p, Description: "work", Command: []string{"sh", "-c", "true"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ReassessProject(p, "tx"); err != nil {
		t.Fatal(err)
	}
	st, _, _ := e.Store.Load()
	tid := st.Requirements["r1"].TaskID
	// Task and linkage must be consistent: never a task without linkage or a
	// linkage without task.
	if _, ok := st.Tasks[tid]; !ok {
		t.Fatalf("linked task %s missing", tid)
	}
	found := 0
	for _, tk := range st.Tasks {
		if tk.ProjectID == p {
			found++
		}
	}
	if found != 1 {
		t.Fatalf("orphaned materialized task(s): %d", found)
	}
}
