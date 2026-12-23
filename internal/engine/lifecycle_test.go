package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"praxion/internal/discovery"

	"praxion/internal/core"
)

func TestCrashRecoveryPreservesPartialWorkAndDoesNotRepeat(t *testing.T) {
	e, p := newEngine(t)
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "out.txt"), []byte("partial"), 0o644)
	err := e.Store.Update("TaskCrashed", func(st *core.State) error {
		st.Tasks["t_crash"] = core.Task{
			ID: "t_crash", ProjectID: p, State: "RUNNING", MaxRetries: 2,
			Command: []string{"sh", "-c", "echo more >> out.txt"}, Workspace: dir,
			Host: mustHostname(), Pid: 999999,
			Verify: []string{"sh", "-c", "test -f notdone.txt"},
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	requeued, preserved, err := e.Recover(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(requeued) == 0 {
		t.Fatalf("dead executor task must be recovered: %v %v", requeued, preserved)
	}
	s := taskState(t, e, "t_crash")
	if s.State != "READY" && s.State != "BLOCKED" {
		t.Fatalf("state=%s", s.State)
	}
	// partial artifact preserved
	b, _ := os.ReadFile(filepath.Join(dir, "out.txt"))
	if string(b) != "partial" {
		t.Fatalf("partial work must not be discarded: %q", b)
	}
}

func TestCrashRecoveryDetectsAlreadyVerifiedCompletion(t *testing.T) {
	e, p := newEngine(t)
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "done.txt"), []byte("x"), 0o644)
	err := e.Store.Update("TaskCrashedVerified", func(st *core.State) error {
		st.Tasks["t_crashv"] = core.Task{
			ID: "t_crashv", ProjectID: p, State: "RUNNING", MaxRetries: 2,
			Command: []string{"sh", "-c", "exit 0"}, Workspace: dir,
			Host: mustHostname(), Pid: 999999,
			Verify: []string{"sh", "-c", "test -f done.txt"},
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	requeued, _, err := e.Recover(p)
	if err != nil {
		t.Fatal(err)
	}
	s := taskState(t, e, "t_crashv")
	if s.State != "COMPLETED" {
		t.Fatalf("completed-before-crash task must complete without re-running: state=%s requeued=%v", s.State, requeued)
	}
	st, _, _ := e.Store.Load()
	verified := false
	for _, ev := range st.Evidence {
		if ev.TaskID == "t_crashv" && ev.Outcome == "PASS" && ev.Classification == "VERIFIED" {
			verified = true
		}
	}
	if !verified {
		t.Fatalf("crash-recovered completion must carry VERIFIED evidence: %+v", st.Evidence)
	}
}

func TestReassignTaskMovesOwnershipWithoutDuplicate(t *testing.T) {
	e, p := newEngine(t)
	dir := t.TempDir()
	err := e.Store.Update("TaskOwnedByDeadWorker", func(st *core.State) error {
		st.WorkerProfiles["dead-worker"] = discovery.WorkerProfile{ID: "dead-worker", Status: "OFFLINE", MaxLoad: 1, Capabilities: []string{"local-process"}}
		st.WorkerProfiles["live-worker"] = discovery.WorkerProfile{ID: "live-worker", Status: "AVAILABLE", MaxLoad: 2, CurrentLoad: 0, Capabilities: []string{"local-process"}}
		st.Tasks["t_re"] = core.Task{
			ID: "t_re", ProjectID: p, State: "READY", MaxRetries: 2,
			Command: []string{"sh", "-c", "exit 0"}, Workspace: dir,
			Worker: "dead-worker",
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	to, err := e.ReassignTask("t_re", "worker disappeared")
	if err != nil {
		t.Fatal(err)
	}
	if to != "live-worker" {
		t.Fatalf("reassigned to %s", to)
	}
	s := taskState(t, e, "t_re")
	if s.Worker != "live-worker" {
		t.Fatalf("ownership not transferred: %s", s.Worker)
	}
	st, _, _ := e.Store.Load()
	if _, ok := st.Tasks["t_re_dup"]; ok {
		t.Fatal("duplicate logical task created")
	}
	if len(st.Tasks) != 1 {
		t.Fatalf("tasks=%v", st.Tasks)
	}
	execs, _ := e.Store.ListExecutions(p, "")
	found := false
	for _, ex := range execs {
		if ex.Status == "REASSIGNED" && ex.TaskID == "t_re" {
			found = true
		}
	}
	if !found {
		t.Fatalf("handoff history not recorded: %+v", execs)
	}
}

func TestReassignTaskNoWorkerFailsPreservingTask(t *testing.T) {
	e, p := newEngine(t)
	dir := t.TempDir()
	err := e.Store.Update("TaskNoWorker", func(st *core.State) error {
		st.Tasks["t_now"] = core.Task{
			ID: "t_now", ProjectID: p, State: "READY", MaxRetries: 2,
			Command: []string{"sh", "-c", "exit 0"}, Workspace: dir,
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.ReassignTask("t_now", "no workers")
	if err == nil {
		t.Fatal("expected error when no compatible worker exists")
	}
	s := taskState(t, e, "t_now")
	if s.ID == "" || s.State != "READY" {
		t.Fatalf("task must be preserved: %+v", s)
	}
}

func TestWorkerDisappearanceReleasesTaskForReassignment(t *testing.T) {
	e, p := newEngine(t)
	dir := t.TempDir()
	err := e.Store.Update("TaskOnDeadWorker", func(st *core.State) error {
		st.WorkerProfiles["gone-worker"] = discovery.WorkerProfile{ID: "gone-worker", Status: "AVAILABLE", MaxLoad: 1, Capabilities: []string{"local-process"}}
		st.Tasks["t_wd"] = core.Task{
			ID: "t_wd", ProjectID: p, State: "ASSIGNED", MaxRetries: 2,
			Command: []string{"sh", "-c", "exit 0"}, Workspace: dir,
			Worker: "gone-worker",
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// mark the worker stale/offline then run the cycle
	_, _ = e.Store.MarkStaleWorkers(1 * time.Nanosecond)
	if err := e.Store.Update("WorkerOffline", func(st *core.State) error {
		w := st.WorkerProfiles["gone-worker"]
		w.Status = "OFFLINE"
		st.WorkerProfiles["gone-worker"] = w
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reports, err := e.RunOnce(context.Background(), p, false)
	if err != nil {
		t.Fatal(err)
	}
	s := taskState(t, e, "t_wd")
	if s.State == "ASSIGNED" {
		t.Fatalf("task stuck on disappeared worker: state=%s reason=%q reports=%+v", s.State, s.Reason, reports)
	}
	if s.Worker == "gone-worker" {
		t.Fatalf("dead worker ownership not released: %s", s.Worker)
	}
	completed := false
	for _, r := range reports {
		if r.TaskID == "t_wd" && r.Outcome == "COMPLETED" {
			completed = true
		}
	}
	if !completed {
		t.Fatalf("released task must proceed via reassignment: reports=%+v", reports)
	}
}

func TestConcurrentRecoverDoesNotDuplicateExecution(t *testing.T) {
	e, p := newEngine(t)
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "work.txt"), []byte("initial"), 0o644)
	err := e.Store.Update("TaskCrashedConc", func(st *core.State) error {
		st.Tasks["t_cc"] = core.Task{
			ID: "t_cc", ProjectID: p, State: "RUNNING", MaxRetries: 2,
			Command: []string{"sh", "-c", "echo x >> work.txt"}, Workspace: dir,
			Host: mustHostname(), Pid: 999999,
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, _, _ = e.Recover(p) }()
	}
	wg.Wait()
	s := taskState(t, e, "t_cc")
	readyCount := 0
	st, _, _ := e.Store.Load()
	for id, tk := range st.Tasks {
		if id == "t_cc" && tk.State == "READY" {
			readyCount++
		}
	}
	if readyCount != 1 {
		t.Fatalf("concurrent recover must requeue exactly once: state=%s readyCount=%d", s.State, readyCount)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "work.txt"))
	if string(b) != "initial" {
		t.Fatalf("recovery must not execute the task command: %q", b)
	}
}

func TestCrashRecoveredCompletionAdvancesProgressAndSyncs(t *testing.T) {
	e, p := newEngine(t)
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "done.txt"), []byte("x"), 0o644)
	err := e.Store.Update("TaskCrashedVerified", func(st *core.State) error {
		st.Tasks["t_cv"] = core.Task{
			ID: "t_cv", ProjectID: p, State: "RUNNING", MaxRetries: 2,
			Command: []string{"sh", "-c", "exit 0"}, Workspace: dir,
			Host: mustHostname(), Pid: 999999, Verify: []string{"sh", "-c", "test -f done.txt"},
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.Recover(p); err != nil {
		t.Fatal(err)
	}
	st, _, _ := e.Store.Load()
	if st.Tasks["t_cv"].State != "COMPLETED" {
		t.Fatalf("state=%s", st.Tasks["t_cv"].State)
	}
	if st.Projects[p].Progress != 1 {
		t.Fatalf("progress=%d want 1", st.Projects[p].Progress)
	}
}

func TestInfrastructureFailureDoesNotLeaveTaskRunning(t *testing.T) {
	e, p := newEngine(t)
	err := e.Store.Update("TaskRunningSetup", func(st *core.State) error {
		st.Tasks["t_infra"] = core.Task{ID: "t_infra", ProjectID: p, State: "RUNNING", MaxRetries: 2}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	e.releaseInfrastructureFailure("t_infra", "workspace provisioning failed")
	s := taskState(t, e, "t_infra")
	if s.State != "WAITING" || s.FailureKind != "HARNESS_CRASH" || !strings.Contains(s.Reason, "infrastructure") {
		t.Fatalf("task must be preserved WAITING, not stuck RUNNING: %+v", s)
	}
}

func TestWorkerMatchingRespectsTaskModeAndModel(t *testing.T) {
	e, _ := newEngine(t)
	local := discovery.WorkerProfile{ID: "w1", Capabilities: []string{"local-process"}, ModelName: "model-a"}
	proc := core.Task{Mode: "", Command: []string{"true"}}
	modA := core.Task{Mode: "model", Model: "model-a"}
	modB := core.Task{Mode: "model", Model: "model-b"}
	if !e.workerMatchesTask(local, proc) {
		t.Fatal("process task must match local-process worker")
	}
	if !e.workerMatchesTask(local, modA) {
		t.Fatal("model task matching worker model must match")
	}
	if e.workerMatchesTask(local, modB) {
		t.Fatal("model task for a different model must not route to this worker")
	}
}

func TestReassignTaskRejectsCompletedTask(t *testing.T) {
	e, p := newEngine(t)
	err := e.Store.Update("Done", func(st *core.State) error {
		st.Tasks["t_done"] = core.Task{ID: "t_done", ProjectID: p, State: "COMPLETED"}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.ReassignTask("t_done", "x"); err == nil {
		t.Fatal("completed task must not be reassigned")
	}
}

func TestStuckAssignedOnForeignHostIsPreserved(t *testing.T) {
	e, p := newEngine(t)
	err := e.Store.Update("Foreign", func(st *core.State) error {
		st.WorkerProfiles["w-stale"] = discovery.WorkerProfile{ID: "w-stale", Status: "OFFLINE", MaxLoad: 1}
		st.Tasks["t_foreign"] = core.Task{
			ID: "t_foreign", ProjectID: p, State: "ASSIGNED", Worker: "w-stale",
			Host: "other-host", Pid: 12345, Command: []string{"sh", "-c", "exit 0"},
			Workspace: t.TempDir(),
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	s := taskState(t, e, "t_foreign")
	if s.State != "ASSIGNED" || s.Host != "other-host" {
		t.Fatalf("foreign-host owned task must be preserved: %+v", s)
	}
}

func TestNoProgressStopAndResumeOnNewRequirement(t *testing.T) {
	e, p := newEngine(t)
	e.Cfg.NoProgressThreshold = 2
	for i := 0; i < 2; i++ {
		res, err := e.Continue(p, func() error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		if i == 1 && !res.Stopped {
			t.Fatalf("expected stop at threshold: %+v", res)
		}
	}
	// Same state: bounded, does not restart.
	if _, err := e.Continue(p, func() error { return nil }); err == nil || !strings.Contains(err.Error(), "STOPPED") {
		t.Fatalf("unchanged state must stay stopped: %v", err)
	}
	st, _, _ := e.Store.Load()
	proj := st.Projects[p]
	if proj.Development != "STOPPED" || proj.StopReason == "" || proj.StopFingerprint == "" {
		t.Fatalf("stop provenance not preserved: %+v", proj)
	}
	// New requirement changes state -> controlled resumption recorded.
	if err := e.Store.Update("ReqAdded", func(st *core.State) error {
		st.Requirements["r1"] = core.Requirement{ID: "r1", ProjectID: p, Description: "run the new requirement", Acceptance: "tested", Command: []string{"sh", "-c", "exit 0"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ran := false
	res, err := e.Continue(p, func() error { ran = true; return nil })
	if err != nil {
		t.Fatalf("new requirement must allow resumption: %v", err)
	}
	if !ran || res.Counter != 1 {
		t.Fatalf("resumption did not execute/count correctly: %+v ran=%v", res, ran)
	}
	st, _, _ = e.Store.Load()
	proj = st.Projects[p]
	if proj.Development != "ACTIVE" || proj.ResumeReason == "" || proj.ResumedAt == nil {
		t.Fatalf("resume provenance missing: %+v", proj)
	}
}

func TestReevaluateInspectionFindingsPreservesHistory(t *testing.T) {
	e, p := newEngine(t)
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module demox\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Line 2: marker inside a string literal (false positive under old scanner).
	// Line 3: genuine comment marker.
	body := "package demox\nvar x = \"TODO inside string\"\n// FIXME: genuine finding\n"
	if err := os.WriteFile(filepath.Join(ws, "a.go"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.Update("Setup", func(st *core.State) error {
		pr := st.Projects[p]
		pr.Workspace = ws
		st.Projects[p] = pr
		st.Problems["fp"] = core.Problem{ID: "fp", ProjectID: p, Title: "TODO marker in a.go:2", Origin: "inspection", Component: "a.go", Status: core.ProblemDiscovered, Risk: "R1", Severity: "LOW"}
		st.Problems["gen"] = core.Problem{ID: "gen", ProjectID: p, Title: "FIXME marker in a.go:3", Origin: "inspection", Component: "a.go", Status: core.ProblemDiscovered, Risk: "R1", Severity: "MEDIUM"}
		st.Problems["gone"] = core.Problem{ID: "gone", ProjectID: p, Title: "TODO marker in missing.go:1", Origin: "inspection", Component: "missing.go", Status: core.ProblemDiscovered, Risk: "R1", Severity: "LOW"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	res, err := e.ReevaluateInspectionFindings(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Superseded) != 1 || res.Superseded[0] != "fp" {
		t.Fatalf("false positive not superseded: %+v", res)
	}
	if len(res.Genuine) != 1 || res.Genuine[0] != "gen" || len(res.Inconclusive) != 1 || res.Inconclusive[0] != "gone" {
		t.Fatalf("genuine/inconclusive handling wrong: %+v", res)
	}
	st, _, _ := e.Store.Load()
	if st.Problems["fp"].Status != core.ProblemSuperseded || !strings.Contains(st.Problems["fp"].Resolution, "SUPERSEDED") || len(st.Problems["fp"].EvidenceRefs) == 0 || st.Problems["fp"].ResolvedAt == nil {
		t.Fatalf("false positive lifecycle provenance missing: %+v", st.Problems["fp"])
	}
	if st.Problems["gen"].Status != core.ProblemDiscovered {
		t.Fatalf("genuine finding must stay active: %+v", st.Problems["gen"])
	}
	if st.Problems["gone"].Status != core.ProblemDiscovered {
		t.Fatalf("unreproducible finding must stay unchanged: %+v", st.Problems["gone"])
	}
	// Idempotent: second run does not re-transition or duplicate.
	res2, err := e.ReevaluateInspectionFindings(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(res2.Superseded) != 0 || res2.Checked != 2 {
		t.Fatalf("re-evaluation not idempotent: %+v", res2)
	}
	st2, _, _ := e.Store.Load()
	if len(st.Problems["fp"].EvidenceRefs) != len(st2.Problems["fp"].EvidenceRefs) {
		t.Fatalf("evidence duplicated on rerun")
	}
}

func TestReassessNoActionableStaysStopped(t *testing.T) {
	e, p := newEngine(t)
	e.Cfg.NoProgressThreshold = 1
	res, err := e.Continue(p, func() error { return nil })
	if err != nil || !res.Stopped {
		t.Fatalf("expected stop: %+v err=%v", res, err)
	}
	// A change that is not actionable (requirement without command) triggers
	// reassessment but must not reopen execution.
	if err := e.Store.Update("ReqNoCmd", func(st *core.State) error {
		st.Requirements["rn"] = core.Requirement{ID: "rn", ProjectID: p, Description: "descriptive only"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_, err = e.Continue(p, func() error { return nil })
	if err == nil || !strings.Contains(err.Error(), "no actionable work") {
		t.Fatalf("non-actionable change must stay stopped with reassessment reason: %v", err)
	}
	st, _, _ := e.Store.Load()
	if st.Projects[p].Development != "STOPPED" || st.Projects[p].ReassessResult == "" {
		t.Fatalf("state/reassessment provenance wrong: %+v", st.Projects[p])
	}
	// Same state again remains stopped and bounded.
	if _, err := e.Continue(p, func() error { return nil }); err == nil || !strings.Contains(err.Error(), "STOPPED") {
		t.Fatalf("unchanged non-actionable state must stay stopped: %v", err)
	}
}

func TestFingerprintIgnoresExecutorRuntimeNoise(t *testing.T) {
	st := core.State{
		Projects: map[string]core.Project{"p": {ID: "p", Development: "ACTIVE"}},
		Tasks:    map[string]core.Task{"t": {ID: "t", ProjectID: "p", State: "READY", Command: []string{"true"}}},
	}
	a := projectFingerprint(st, "p")
	task := st.Tasks["t"]
	task.Pid, task.Host, task.Heartbeat, task.RetryAfterSecs = 1234, "host", "now", 30
	task.Worker, task.Reason, task.Retries = "w1", "runtime note", 3
	st.Tasks["t"] = task
	b := projectFingerprint(st, "p")
	if a != b {
		t.Fatal("runtime executor/retry noise must not change the semantic fingerprint")
	}
	task.Command = []string{"rm", "-rf", "/"}
	st.Tasks["t"] = task
	if projectFingerprint(st, "p") == a {
		t.Fatal("meaningful task change must change the fingerprint")
	}
}

func TestAcceptedProjectShortCircuitsContinue(t *testing.T) {
	e, p := newEngine(t)
	if err := e.Store.Update("Accepted", func(st *core.State) error {
		pr := st.Projects[p]
		pr.Acceptance = "ACCEPTED"
		st.Projects[p] = pr
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ran := false
	res, err := e.Continue(p, func() error { ran = true; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if ran || !strings.Contains(res.Recommendation, "ACCEPTED") || res.Stopped {
		t.Fatalf("accepted project must not execute further: %+v ran=%v", res, ran)
	}
}

func TestMaterializedProblemKeepsRiskAndApprovalGate(t *testing.T) {
	e, p := newEngine(t)
	e.Cfg.NoProgressThreshold = 1
	_, _ = e.Continue(p, func() error { return nil })
	if err := e.Store.Update("NewProblem", func(st *core.State) error {
		st.Problems["r2p"] = core.Problem{ID: "r2p", ProjectID: p, Title: "risky change", Origin: "manual",
			Status: core.ProblemDiscovered, Risk: "R2", Severity: "HIGH",
			Command: []string{"sh", "-c", "echo x > risky.txt"}, Verify: []string{"sh", "-c", "test -f risky.txt"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Reassess must materialize but NOT mark R2 task executable without approval.
	ra, err := e.ReassessProject(p, "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(ra.Materialized) != 1 || ra.Actionable {
		t.Fatalf("R2 materialized task must not be actionable without approval: %+v", ra)
	}
	if !strings.Contains(strings.Join(mapValues(ra.Blocked), " "), "approval") {
		t.Fatalf("blocked reason must mention approval: %+v", ra.Blocked)
	}
	st, _, _ := e.Store.Load()
	mk := st.Tasks[ra.Materialized[0]]
	if mk.Risk != "R2" || mk.ApprovedDigest != "" {
		t.Fatalf("materialized risk/approval wrong: %+v", mk)
	}
}

func mapValues(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

func TestReassessHonorsOperatingMode(t *testing.T) {
	e, p := newEngine(t)
	if err := e.Store.Update("Mode", func(st *core.State) error {
		pr := st.Projects[p]
		pr.Mode = "OBSERVE"
		st.Projects[p] = pr
		st.Requirements["r1"] = core.Requirement{ID: "r1", ProjectID: p, Description: "work", Command: []string{"sh", "-c", "true"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ra, err := e.ReassessProject(p, "observe")
	if err != nil {
		t.Fatal(err)
	}
	if len(ra.Materialized) != 0 || ra.Actionable {
		t.Fatalf("OBSERVE mode must not materialize or execute: %+v", ra)
	}
	st, _, _ := e.Store.Load()
	if len(st.Tasks) != 0 || st.Requirements["r1"].TaskID != "" {
		t.Fatal("OBSERVE reassessment mutated task linkage")
	}
}
