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

	"praxion/internal/core"
)

// TestAutonomousDefectFixWithFailureAndRestartRecovery demonstrates the full
// production path: discover an undisclosed logic defect, persist a Problem,
// generate a Task without manual seeding, fail the first fix attempt with a
// provider error (Task preserved WAITING), restart with a fresh Engine on the
// same persisted state, resume the SAME logical Task, complete the fix, verify
// it, and do not repeat completed work.
func TestAutonomousDefectFixWithFailureAndRestartRecovery(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module d\n\ngo 1.24\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "calc.go"), []byte("package d\n\nfunc Mul(a, b int) int { return a + b }\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "calc_test.go"), []byte("package d\n\nimport \"testing\"\n\nfunc TestMul(t *testing.T) { if Mul(3, 4) != 12 { t.Fatal(\"Mul wrong\") } }\n"), 0o644)

	var down int32
	var fixCalls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.LoadInt32(&down) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("provider down"))
			return
		}
		atomic.AddInt32(&fixCalls, 1)
		body, _ := json.Marshal(map[string]any{
			"rationale": "Mul must multiply",
			"edits":     []map[string]string{{"path": "calc.go", "content": "package d\n\nfunc Mul(a, b int) int { return a * b }\n"}},
		})
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": string(body)}, "finish_reason": "stop"}},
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

	// Phase 1: discover the defect and create the Problem+Task autonomously,
	// but make the provider unavailable so the fix attempt fails.
	atomic.StoreInt32(&down, 1)
	reports1, err := e.RunModelDrivenCycle(context.Background(), p, false)
	if err != nil {
		t.Fatalf("cycle 1: %v", err)
	}
	problems, _ := e.Store.ListProblems(p, "", "")
	if len(problems) == 0 {
		t.Fatalf("no Problem discovered autonomously (reports=%+v)", reports1)
	}
	st, _, _ := e.Store.Load()
	var taskID string
	for id, tk := range st.Tasks {
		if tk.ProjectID == p && tk.Mode == "autofix" {
			taskID = id
		}
	}
	if taskID == "" {
		t.Fatalf("no autofix Task generated autonomously (tasks=%+v)", st.Tasks)
	}
	tk := st.Tasks[taskID]
	if tk.State != "WAITING" && tk.State != "READY" {
		t.Fatalf("provider failure must preserve task for recovery, state=%s", tk.State)
	}
	if tk.FailureKind != "PROVIDER_UNAVAILABLE" {
		t.Fatalf("failure kind=%q want PROVIDER_UNAVAILABLE", tk.FailureKind)
	}
	// Fix was not applied while the provider was down.
	got, _ := os.ReadFile(filepath.Join(dir, "calc.go"))
	if !strings.Contains(string(got), "a + b") {
		t.Fatalf("workspace changed despite unavailable provider: %s", got)
	}
	tasksBefore := len(st.Tasks)
	evidenceBefore := len(st.Evidence)

	// Phase 2: restart — a fresh Engine on the same persisted state. The
	// provider is now healthy and the operator resets its circuit.
	atomic.StoreInt32(&down, 0)
	restarted := Engine{Store: e.Store, Cfg: e.Cfg, Router: e.Router, SkillRoots: e.SkillRoots}
	_ = restarted.ResetProviderHealth("fake")
	if err := restarted.Store.Update("ResumePreservedTask", func(s *core.State) error {
		task := s.Tasks[taskID]
		task.NextRetryAt = nil
		if task.State == "WAITING" {
			if err := core.Transition(&task, "READY"); err != nil {
				return err
			}
			task.Reason = "resumed after restart"
		}
		s.Tasks[taskID] = task
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reports2, err := restarted.RunOnce(context.Background(), p, false)
	if err != nil {
		t.Fatalf("cycle 2: %v", err)
	}
	// The same logical Task completed and the fix verified.
	s2, _, _ := restarted.Store.Load()
	tk2 := s2.Tasks[taskID]
	if tk2.State != "COMPLETED" {
		t.Fatalf("preserved task did not complete after restart: state=%s reason=%q reports=%+v", tk2.State, tk2.Reason, reports2)
	}
	verified := false
	for _, r := range reports2 {
		if r.TaskID == taskID && r.Outcome == "COMPLETED" && r.Detail == "VERIFIED" {
			verified = true
		}
	}
	if !verified {
		t.Fatalf("fix not independently verified after restart: reports=%+v", reports2)
	}
	got, _ = os.ReadFile(filepath.Join(dir, "calc.go"))
	if !strings.Contains(string(got), "a * b") {
		t.Fatalf("fix not applied: %s", got)
	}
	// No duplicate logical Task was created; the completed work was not repeated.
	if len(s2.Tasks) != tasksBefore {
		t.Fatalf("task count changed across recovery: before=%d after=%d", tasksBefore, len(s2.Tasks))
	}
	if len(s2.Evidence) <= evidenceBefore {
		t.Fatal("recovery produced no new evidence")
	}
	// Problem linked to the task is verified.
	prVerified := false
	for _, pr := range s2.Problems {
		if pr.ProjectID == p && pr.Status == core.ProblemVerified {
			prVerified = true
		}
	}
	if !prVerified {
		t.Fatalf("problem not VERIFIED after recovered fix: %+v", s2.Problems)
	}
	// A further cycle must not repeat the completed work.
	evidenceAfter := len(s2.Evidence)
	_, _ = restarted.RunModelDrivenCycle(context.Background(), p, false)
	s3, _, _ := restarted.Store.Load()
	if s3.Tasks[taskID].State != "COMPLETED" {
		t.Fatalf("completed task changed on later cycle: %s", s3.Tasks[taskID].State)
	}
	if len(s3.Evidence) < evidenceAfter {
		t.Fatal("evidence lost")
	}
}
