package engine

import (
	"context"
	"os"
	"path/filepath"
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
