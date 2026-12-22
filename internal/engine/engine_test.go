package engine

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"praxion/internal/core"
	"praxion/internal/harness"
)

func newEngine(t *testing.T) (Engine, string) {
	t.Helper()
	store := core.Store{Path: filepath.Join(t.TempDir(), "praxion.db")}
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	projectID := "prj_test"
	if err := store.Update("ProjectCreated", func(st *core.State) error {
		st.Projects[projectID] = core.Project{ID: projectID, Name: "test", Development: "ACTIVE"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return Engine{Store: store, Cfg: DefaultConfig()}, projectID
}

// okCmd/failCmd use sh -c so they do not depend on host coreutils paths.
func okCmd() []string   { return []string{"sh", "-c", "exit 0"} }
func failCmd() []string { return []string{"sh", "-c", "exit 1"} }

func addTask(t *testing.T, e Engine, projectID, id string, deps []string, cmd []string) {
	t.Helper()
	err := e.Store.Update("TaskCreated", func(st *core.State) error {
		st.Tasks[id] = core.Task{
			ID: id, ProjectID: projectID, State: "READY", Command: cmd,
			Dependencies: deps, MaxRetries: e.Cfg.MaxRetries,
			Workspace: filepath.Join(t.TempDir(), id),
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func taskState(t *testing.T, e Engine, id string) core.Task {
	t.Helper()
	st, _, err := e.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	return st.Tasks[id]
}

func TestExecutionPipeline(t *testing.T) {
	e, p := newEngine(t)
	addTask(t, e, p, "t_ok", nil, okCmd())
	reports, err := e.RunOnce(context.Background(), p, false)
	if err != nil || len(reports) != 1 || reports[0].Outcome != "COMPLETED" {
		t.Fatalf("reports=%+v err=%v", reports, err)
	}
	if s := taskState(t, e, "t_ok"); s.State != "COMPLETED" {
		t.Fatalf("t_ok state=%s", s.State)
	}
	st, _, _ := e.Store.Load()
	if st.Projects[p].Progress != 1 {
		t.Fatalf("progress=%d", st.Projects[p].Progress)
	}
}

func TestFailureAndBoundedRetry(t *testing.T) {
	e, p := newEngine(t)
	e.Cfg.MaxRetries = 1
	// false exits 1: each RunOnce round retries once more then requeues.
	addTask(t, e, p, "t_fail", nil, failCmd())
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	// Retries happen within the cycle: attempt 1 fails, bounded requeue runs
	// attempt 2, then retry budget is exhausted. Agent failure is not Task
	// failure: the Task is preserved as BLOCKED for intervention, never FAILED.
	s := taskState(t, e, "t_fail")
	if s.State != "BLOCKED" || s.Retries != 2 {
		t.Fatalf("after bounded retry: state=%s retries=%d (want BLOCKED/2)", s.State, s.Retries)
	}
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	// A later cycle must not resurrect an exhausted task.
	s = taskState(t, e, "t_fail")
	if s.State != "BLOCKED" || s.Retries != 2 {
		t.Fatalf("exhausted task must stay blocked: state=%s retries=%d", s.State, s.Retries)
	}
}

func TestDependencyOrdering(t *testing.T) {
	e, p := newEngine(t)
	dir := t.TempDir()
	marker := filepath.Join(dir, "marker")
	err := e.Store.Update("TaskCreated", func(st *core.State) error {
		st.Tasks["t_dep"] = core.Task{
			ID: "t_dep", ProjectID: p, State: "READY", MaxRetries: e.Cfg.MaxRetries,
			Command: []string{"sh", "-c", "echo done > marker"}, Workspace: dir,
			Verify: []string{"sh", "-c", "test -f marker"},
		}
		st.Tasks["t_child"] = core.Task{
			ID: "t_child", ProjectID: p, State: "READY", MaxRetries: e.Cfg.MaxRetries,
			Command:      []string{"test", "-f", marker},
			Workspace:    dir,
			Dependencies: []string{"t_dep"},
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	if s := taskState(t, e, "t_dep"); s.State != "COMPLETED" {
		t.Fatalf("t_dep=%s", s.State)
	}
	if s := taskState(t, e, "t_child"); s.State != "COMPLETED" {
		t.Fatalf("t_child=%s (dependency must complete first)", s.State)
	}
}

func TestBlockedTaskDoesNotStopIndependentWork(t *testing.T) {
	e, p := newEngine(t)
	dir := t.TempDir()
	err := e.Store.Update("TaskCreated", func(st *core.State) error {
		st.Tasks["t_blocked"] = core.Task{
			ID: "t_blocked", ProjectID: p, State: "READY", MaxRetries: e.Cfg.MaxRetries,
			Command: failCmd(), Workspace: dir, Dependencies: []string{"t_missing"},
		}
		st.Tasks["t_free"] = core.Task{
			ID: "t_free", ProjectID: p, State: "READY", MaxRetries: e.Cfg.MaxRetries,
			Command: okCmd(), Workspace: dir + "/independent",
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// Validate() must reject the unknown dependency; independent work still reports.
	st0 := mustLoad(t, e)
	if _, err := e.ComputePlan(st0, p); err == nil {
		t.Fatal("unknown dependency must fail validation")
	}
	// Recreate cleanly: blocked via FAILED dependency.
	err = e.Store.Update("TaskCreated", func(st *core.State) error {
		delete(st.Tasks, "t_blocked")
		st.Tasks["t_blocked"] = core.Task{
			ID: "t_blocked", ProjectID: p, State: "READY", MaxRetries: e.Cfg.MaxRetries,
			Command: okCmd(), Workspace: dir, Dependencies: []string{"t_stuck"},
		}
		st.Tasks["t_stuck"] = core.Task{
			ID: "t_stuck", ProjectID: p, State: "FAILED", MaxRetries: e.Cfg.MaxRetries,
			Command: failCmd(), Workspace: dir, Reason: "permanently failed",
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	if s := taskState(t, e, "t_free"); s.State != "COMPLETED" {
		t.Fatalf("independent task t_free=%s (must complete despite blocked sibling)", s.State)
	}
	if s := taskState(t, e, "t_blocked"); s.State != "READY" {
		t.Fatalf("blocked task state=%s", s.State)
	}
	st, _, _ := e.Store.Load()
	plan, err := e.ComputePlan(st, p)
	if err != nil {
		t.Fatal(err)
	}
	if reason, ok := plan.Blocked["t_blocked"]; !ok || reason == "" {
		t.Fatalf("plan must report blocked task with reason, got %+v", plan.Blocked)
	}
	if len(plan.Executable) != 0 {
		t.Fatalf("nothing executable should remain, got %v", plan.Executable)
	}
}

func TestNoProgressCounterAndTermination(t *testing.T) {
	e, p := newEngine(t)
	e.Cfg.NoProgressThreshold = 3
	// No executable work: every Continue must count.
	for i := 1; i <= 2; i++ {
		res, err := e.Continue(p, nil)
		if err != nil || res.Counter != i || res.Stopped {
			t.Fatalf("continue %d: %+v err=%v", i, res, err)
		}
	}
	res, err := e.Continue(p, nil)
	if err != nil || !res.Stopped || res.Counter != 3 {
		t.Fatalf("termination expected: %+v err=%v", res, err)
	}
	st, _, _ := e.Store.Load()
	if st.Projects[p].Development != "STOPPED" || st.Projects[p].Execution != "TERMINATED" {
		t.Fatalf("lifecycle state after termination: %+v", st.Projects[p])
	}
	// Continue while STOPPED must be refused.
	if _, err := e.Continue(p, nil); err == nil {
		t.Fatal("continue after termination must fail")
	}
	// A different user command resets the counter.
	if err := e.UserCommand(p); err != nil {
		t.Fatal(err)
	}
	st, _, _ = e.Store.Load()
	if st.Projects[p].NoProgress != 0 {
		t.Fatalf("counter not reset: %d", st.Projects[p].NoProgress)
	}
}

func TestRecoverRequeuesDeadExecutor(t *testing.T) {
	e, p := newEngine(t)
	// Simulate a crash: task left RUNNING under a dead pid.
	err := e.Store.Update("ExecutionStarted", func(st *core.State) error {
		st.Tasks["t_crash"] = core.Task{
			ID: "t_crash", ProjectID: p, State: "RUNNING", MaxRetries: 2,
			Command: []string{"true"}, Workspace: t.TempDir(),
			Host: mustHostname(), Pid: 999999, // guaranteed dead
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	requeued, preserved, err := e.Recover(p)
	if err != nil || len(requeued) != 1 || len(preserved) != 0 {
		t.Fatalf("requeued=%v preserved=%v err=%v", requeued, preserved, err)
	}
	if s := taskState(t, e, "t_crash"); s.State != "READY" {
		t.Fatalf("recovered task state=%s", s.State)
	}
	// A live executor must be preserved, never force-requeued.
	err = e.Store.Update("ExecutionStarted", func(st *core.State) error {
		st.Tasks["t_live"] = core.Task{
			ID: "t_live", ProjectID: p, State: "RUNNING", MaxRetries: 2,
			Command: []string{"true"}, Workspace: t.TempDir(),
			Host: mustHostname(), Pid: osGetpid(),
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	requeued, preserved, err = e.Recover(p)
	if err != nil || len(requeued) != 0 || len(preserved) != 1 {
		t.Fatalf("requeued=%v preserved=%v err=%v", requeued, preserved, err)
	}
	if s := taskState(t, e, "t_live"); s.State != "RUNNING" {
		t.Fatalf("live task must stay RUNNING, got %s", s.State)
	}
}

func mustLoad(t *testing.T, e Engine) core.State {
	t.Helper()
	st, _, err := e.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func mustHostname() string { return aliveTestHost() }

func TestParallelExecutionAndConflictSerialization(t *testing.T) {
	// Two independent half-second tasks with Parallelism=2 must overlap:
	// concurrent wall time ~0.5s, sequential would be >=1.0s.
	e, p := newEngine(t)
	e.Cfg.Parallelism = 2
	base := t.TempDir()
	err := e.Store.Update("TaskCreated", func(st *core.State) error {
		for _, id := range []string{"t_p1", "t_p2"} {
			st.Tasks[id] = core.Task{
				ID: id, ProjectID: p, State: "READY", MaxRetries: e.Cfg.MaxRetries,
				Command: []string{"sh", "-c", "sleep 0.5"}, Workspace: filepath.Join(base, id),
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := e.RunOnce(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	if elapsed > 900*time.Millisecond {
		t.Fatalf("independent tasks did not run in parallel: elapsed=%v (expected ~0.5s)", elapsed)
	}
	if s := taskState(t, e, "t_p1"); s.State != "COMPLETED" {
		t.Fatalf("t_p1=%s", s.State)
	}
	if s := taskState(t, e, "t_p2"); s.State != "COMPLETED" {
		t.Fatalf("t_p2=%s", s.State)
	}

	// Two tasks sharing a workspace must never run concurrently: the
	// scheduler serializes them into separate rounds.
	e2, p2 := newEngine(t)
	e2.Cfg.Parallelism = 2
	shared := t.TempDir()
	err = e2.Store.Update("TaskCreated", func(st *core.State) error {
		for _, id := range []string{"t_s1", "t_s2"} {
			st.Tasks[id] = core.Task{
				ID: id, ProjectID: p2, State: "READY", MaxRetries: e2.Cfg.MaxRetries,
				Command: []string{"sh", "-c", "sleep 0.5"}, Workspace: shared,
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	if _, err := e2.RunOnce(context.Background(), p2, false); err != nil {
		t.Fatal(err)
	}
	elapsed = time.Since(start)
	if elapsed < 950*time.Millisecond {
		t.Fatalf("conflicting tasks overlapped: elapsed=%v (expected >=1.0s)", elapsed)
	}
	if s := taskState(t, e2, "t_s1"); s.State != "COMPLETED" {
		t.Fatalf("t_s1=%s", s.State)
	}
	if s := taskState(t, e2, "t_s2"); s.State != "COMPLETED" {
		t.Fatalf("t_s2=%s", s.State)
	}
}

// fakeHarness is a test adapter implementing harness.Harness to verify the
// engine uses the adapter contract rather than the concrete Local type.
type fakeHarness struct {
	calls []harness.Package
}

func (f *fakeHarness) Capabilities() []string { return []string{"fake"} }
func (f *fakeHarness) Run(ctx context.Context, p harness.Package) harness.Result {
	f.calls = append(f.calls, p)
	return harness.Result{ExitCode: 0, Output: "fake-output", StartedAt: time.Now(), FinishedAt: time.Now()}
}

func TestEngineUsesHarnessAdapter(t *testing.T) {
	e, p := newEngine(t)
	fh := &fakeHarness{}
	e.Harness = fh
	addTask(t, e, p, "t_adapter", nil, []string{"never-executed-real-command"})
	reports, err := e.RunOnce(context.Background(), p, false)
	if err != nil || len(reports) != 1 || reports[0].Outcome != "COMPLETED" {
		t.Fatalf("reports=%+v err=%v", reports, err)
	}
	if len(fh.calls) != 1 || fh.calls[0].ID != "t_adapter" {
		t.Fatalf("adapter not invoked through interface: %+v", fh.calls)
	}
	st, _, _ := e.Store.Load()
	if ev := st.Evidence[reports[0].Evidence]; ev.Output != "fake-output" || ev.Level != "E2" {
		t.Fatalf("evidence must record what the adapter actually returned: %+v", ev)
	}
}

func TestConfigValidate(t *testing.T) {
	if err := DefaultConfig().Validate(); err != nil {
		t.Fatalf("default config must validate: %v", err)
	}
	bad := []Config{
		{Parallelism: -1, NoProgressThreshold: 1},
		{Parallelism: 1, NoProgressThreshold: 0},
		{Parallelism: 1, NoProgressThreshold: 1, MaxRetries: -1},
		{Parallelism: 1, NoProgressThreshold: 1, MaxCostUSD: -1},
		{Parallelism: 1, NoProgressThreshold: 1, WorkerStaleAfter: "nope"},
		{Parallelism: 1, NoProgressThreshold: 1, WorkerStaleAfter: "-5m"},
	}
	for i, c := range bad {
		if err := c.Validate(); err == nil {
			t.Fatalf("case %d should be invalid: %+v", i, c)
		}
	}
}

func TestValidTaskMode(t *testing.T) {
	for _, m := range []string{"", "process", "model", "autofix"} {
		if !ValidTaskMode(m) {
			t.Fatalf("mode %q must be valid", m)
		}
	}
	if ValidTaskMode("bogus") {
		t.Fatal("bogus mode must be invalid")
	}
}

func TestCircularRootDerivation(t *testing.T) {
	root := t.TempDir()
	e1 := Engine{Store: core.Store{Path: filepath.Join(root, ".praxion", "praxion.db")}}
	if got := e1.CircularRoot(); got != root {
		t.Fatalf("workspace store root=%q want %q", got, root)
	}
	e2 := Engine{Store: core.Store{Path: filepath.Join(root, "praxion.db")}}
	if got := e2.CircularRoot(); got != root {
		t.Fatalf("standalone store root=%q want %q (must not escape to parent)", got, root)
	}
}

func TestTimeoutEvidenceClaimIsTruthful(t *testing.T) {
	e, p := newEngine(t)
	e.Cfg.MaxRetries = 0
	err := e.Store.Update("TaskTimeout", func(st *core.State) error {
		st.Tasks["t_to"] = core.Task{ID: "t_to", ProjectID: p, State: "READY", MaxRetries: 0,
			Command: []string{"sh", "-c", "sleep 5"}, Workspace: t.TempDir(), TimeoutSeconds: 1}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	reports, err := e.RunOnce(context.Background(), p, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) != 1 || (reports[0].Outcome != "WAITING" && reports[0].Outcome != "BLOCKED") {
		t.Fatalf("reports=%+v", reports)
	}
	st, _, _ := e.Store.Load()
	for _, ev := range st.Evidence {
		if ev.TaskID == "t_to" {
			if strings.HasPrefix(ev.Claim, "Task command exited with status 0") {
				t.Fatalf("timeout evidence falsely claims exit 0: %+v", ev)
			}
			if ev.Outcome != "FAIL" {
				t.Fatalf("timeout outcome=%s", ev.Outcome)
			}
		}
	}
}

func TestEffectiveMaxRetriesHonorsTaskOverride(t *testing.T) {
	e := Engine{Cfg: DefaultConfig()} // MaxRetries 2
	if got := e.effectiveMaxRetries(core.Task{MaxRetries: 5}); got != 5 {
		t.Fatalf("task override ignored: got %d want 5", got)
	}
	if got := e.effectiveMaxRetries(core.Task{MaxRetries: 0}); got != 2 {
		t.Fatalf("zero task retries must fall back to config: got %d", got)
	}
	if got := e.effectiveMaxRetries(core.Task{MaxRetries: 1}); got != 1 {
		t.Fatalf("per-task retry budget must win over config: got %d", got)
	}
}
