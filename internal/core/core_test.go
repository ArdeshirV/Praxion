package core

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"praxion/internal/discovery"
)

func newTestStore(t *testing.T) Store {
	t.Helper()
	s := Store{Path: filepath.Join(t.TempDir(), "praxion.db")}
	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestTransitionMatrix(t *testing.T) {
	valid := [][2]string{
		{"DRAFT", "READY"}, {"READY", "ASSIGNED"}, {"ASSIGNED", "RUNNING"},
		{"RUNNING", "REVIEW_REQUIRED"}, {"REVIEW_REQUIRED", "INTEGRATION_REQUIRED"},
		{"INTEGRATION_REQUIRED", "COMPLETED"}, {"RUNNING", "FAILED"},
		{"FAILED", "READY"}, {"READY", "BLOCKED"}, {"BLOCKED", "READY"},
		{"RUNNING", "WAITING"}, {"WAITING", "READY"}, {"WAITING", "BLOCKED"},
	}
	for _, v := range valid {
		task := Task{State: v[0]}
		if err := Transition(&task, v[1]); err != nil || task.State != v[1] {
			t.Errorf("expected %s->%s, got %s (%v)", v[0], v[1], task.State, err)
		}
	}
	for _, inv := range [][2]string{{"DRAFT", "COMPLETED"}, {"COMPLETED", "READY"}, {"RUNNING", "READY"}, {"ASSIGNED", "COMPLETED"}} {
		task := Task{State: inv[0]}
		if err := Transition(&task, inv[1]); err == nil {
			t.Errorf("invalid transition %s->%s was allowed", inv[0], inv[1])
		}
	}
}

func TestStoreRoundtripAndJournal(t *testing.T) {
	s := newTestStore(t)
	st, rev, err := s.Load()
	if err != nil || rev != 0 || len(st.Projects) != 0 {
		t.Fatalf("fresh state: %+v rev=%d err=%v", st, rev, err)
	}
	err = s.Update("ProjectCreated", func(st *State) error {
		st.Projects["prj_1"] = Project{ID: "prj_1", Name: "demo", Development: "ACTIVE"}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	err = s.Update("TaskCreated", func(st *State) error {
		st.Tasks["task_1"] = Task{ID: "task_1", ProjectID: "prj_1", State: "READY", Command: []string{"true"}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	st, rev, err = s.Load()
	if err != nil || rev != 2 || st.Projects["prj_1"].Name != "demo" || st.Tasks["task_1"].State != "READY" {
		t.Fatalf("roundtrip failed: rev=%d err=%v", rev, err)
	}
	if err := s.Doctor(); err != nil {
		t.Fatalf("doctor after writes: %v", err)
	}
	b, err := s.Journal()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "ProjectCreated") || !strings.Contains(string(b), "TaskCreated") {
		t.Fatalf("journal missing events: %s", b)
	}
}

func TestCycleDetection(t *testing.T) {
	st := NewState()
	st.Projects["p"] = Project{ID: "p", Development: "ACTIVE"}
	st.Tasks["a"] = Task{ID: "a", ProjectID: "p", State: "READY", Dependencies: []string{"b"}}
	st.Tasks["b"] = Task{ID: "b", ProjectID: "p", State: "READY", Dependencies: []string{"a"}}
	if err := Validate(st); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("cycle not detected: %v", err)
	}
}

func TestReadyGating(t *testing.T) {
	st := NewState()
	st.Projects["p"] = Project{ID: "p", Development: "ACTIVE"}
	st.Tasks["a"] = Task{ID: "a", ProjectID: "p", State: "READY", Command: []string{"true"}}
	st.Tasks["b"] = Task{ID: "b", ProjectID: "p", State: "READY", Command: []string{"true"}, Dependencies: []string{"a"}}
	if reason := Ready(st, st.Tasks["a"]); reason != "" {
		t.Fatalf("a should be ready, got %q", reason)
	}
	if reason := Ready(st, st.Tasks["b"]); reason == "" {
		t.Fatal("b must be gated on incomplete dependency a")
	}
	a := st.Tasks["a"]
	a.State = "COMPLETED"
	st.Tasks["a"] = a
	if reason := Ready(st, st.Tasks["b"]); reason != "" {
		t.Fatalf("b should be ready after a completes, got %q", reason)
	}
	// R2 tasks require human approval of the exact package.
	b := st.Tasks["b"]
	b.Risk = "R2"
	st.Tasks["b"] = b
	if reason := Ready(st, st.Tasks["b"]); reason == "" {
		t.Fatal("R2 task must require approval")
	}
	b = st.Tasks["b"]
	b.ApprovedDigest = Digest(b)
	st.Tasks["b"] = b
	if reason := Ready(st, st.Tasks["b"]); reason != "" {
		t.Fatalf("approved R2 task should be ready, got %q", reason)
	}
	// Any mutation to the package invalidates the approval.
	b = st.Tasks["b"]
	b.Priority = 1
	st.Tasks["b"] = b
	if reason := Ready(st, st.Tasks["b"]); reason == "" {
		t.Fatal("stale approval must not authorize execution")
	}
}

func TestConflictDetection(t *testing.T) {
	a := Task{ID: "a", Workspace: "/w/sub", Resources: []string{"db"}}
	b := Task{ID: "b", Workspace: "/w", Resources: []string{"queue"}}
	if !Conflicts(a, b) {
		t.Fatal("nested workspaces must conflict")
	}
	c := Task{ID: "c", Workspace: "/other", Resources: []string{"queue"}}
	if !Conflicts(b, c) {
		t.Fatal("shared resource must conflict")
	}
	d := Task{ID: "d", Workspace: "/island"}
	if Conflicts(a, d) {
		t.Fatal("independent tasks must not conflict")
	}
}

func TestOperatingModeGating(t *testing.T) {
	st := NewState()
	st.Projects["p"] = Project{ID: "p", Development: "ACTIVE", Mode: "OBSERVE"}
	st.Tasks["a"] = Task{ID: "a", ProjectID: "p", State: "READY", Command: []string{"true"}}
	if reason := Ready(st, st.Tasks["a"]); reason == "" {
		t.Fatal("OBSERVE mode must block execution")
	}
	for _, mode := range []string{"PLAN", "REVIEW", "RECOVERY"} {
		p := st.Projects["p"]
		p.Mode = mode
		st.Projects["p"] = p
		if reason := Ready(st, st.Tasks["a"]); reason == "" {
			t.Fatalf("%s mode must block execution", mode)
		}
	}
	// AUTONOMOUS_EXECUTION allows R1 tasks; ASSISTED requires approval for R1.
	p := st.Projects["p"]
	p.Mode = "AUTONOMOUS_EXECUTION"
	st.Projects["p"] = p
	if reason := Ready(st, st.Tasks["a"]); reason != "" {
		t.Fatalf("AUTONOMOUS should allow R1 task, got %q", reason)
	}
	p.Mode = "ASSISTED_EXECUTION"
	st.Projects["p"] = p
	if reason := Ready(st, st.Tasks["a"]); reason == "" {
		t.Fatal("ASSISTED_EXECUTION must require approval for R1 tasks")
	}
	a := st.Tasks["a"]
	a.Risk = "R2"
	a.ApprovedDigest = Digest(a)
	st.Tasks["a"] = a
	if reason := Ready(st, st.Tasks["a"]); reason != "" {
		t.Fatalf("approved task should be ready in ASSISTED, got %q", reason)
	}
	// empty mode defaults to AUTONOMOUS_EXECUTION
	p.Mode = ""
	st.Projects["p"] = p
	if EffectiveMode(st.Projects["p"]) != "AUTONOMOUS_EXECUTION" {
		t.Fatal("empty mode must default to AUTONOMOUS_EXECUTION")
	}
}

func TestSubprojectDependencyGate(t *testing.T) {
	st := NewState()
	st.Projects["p"] = Project{ID: "p", Development: "ACTIVE"}
	st.Subprojects["sa"] = Subproject{ID: "sa", ProjectID: "p", Name: "A"}
	st.Subprojects["sb"] = Subproject{ID: "sb", ProjectID: "p", Name: "B", Dependencies: []string{"sa"}}
	st.Tasks["ta"] = Task{ID: "ta", ProjectID: "p", SubprojectID: "sa", State: "READY", Command: []string{"true"}}
	st.Tasks["tb"] = Task{ID: "tb", ProjectID: "p", SubprojectID: "sb", State: "READY", Command: []string{"true"}}
	if reason := Ready(st, st.Tasks["tb"]); reason == "" {
		t.Fatal("task in B must be gated until A's tasks complete")
	}
	ta := st.Tasks["ta"]
	ta.State = "COMPLETED"
	st.Tasks["ta"] = ta
	if reason := Ready(st, st.Tasks["tb"]); reason != "" {
		t.Fatalf("task in B should be ready after A completes, got %q", reason)
	}
}

func TestBackupAndRestore(t *testing.T) {
	s := newTestStore(t)
	if err := s.Update("ProjectCreated", func(st *State) error {
		st.Projects["prj_1"] = Project{ID: "prj_1", Name: "original", Development: "ACTIVE"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(t.TempDir(), "backup.db")
	if err := s.Backup(backup); err != nil {
		t.Fatalf("backup: %v", err)
	}
	// mutate after backup
	if err := s.Update("TaskCreated", func(st *State) error {
		st.Tasks["task_1"] = Task{ID: "task_1", ProjectID: "prj_1", State: "READY", Command: []string{"true"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	preRestore, err := s.Restore(backup)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	st, _, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	if st.Projects["prj_1"].Name != "original" {
		t.Fatalf("project not restored: %+v", st.Projects)
	}
	if _, exists := st.Tasks["task_1"]; exists {
		t.Fatal("mutation after backup must not survive restore")
	}
	if err := s.Doctor(); err != nil {
		t.Fatalf("doctor after restore: %v", err)
	}
	if _, _, err := (Store{Path: preRestore}).Load(); err != nil {
		t.Fatalf("pre-restore backup invalid: %v", preRestore)
	}
	// invalid backup must be rejected and state untouched
	bad := filepath.Join(t.TempDir(), "bad.db")
	if err := os.WriteFile(bad, []byte("not sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Restore(bad); err == nil {
		t.Fatal("invalid backup must be rejected")
	}
	if err := s.Doctor(); err != nil {
		t.Fatalf("state damaged by rejected restore: %v", err)
	}
}

func TestConcurrentUpdatesAreOptimisticAndConsistent(t *testing.T) {
	s := newTestStore(t)
	if err := s.Update("ProjectCreated", func(st *State) error {
		st.Projects["p"] = Project{ID: "p", Name: "stress", Development: "ACTIVE"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	const writers = 8
	const perWriter = 3
	errs := make(chan error, writers*perWriter)
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				id := ID("task")
				err := s.Update("TaskCreated", func(st *State) error {
					st.Tasks[id] = Task{ID: id, ProjectID: "p", State: "READY", Command: []string{"true"}}
					return nil
				})
				errs <- err
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent update failed: %v", err)
		}
	}
	st, rev, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Tasks) != writers*perWriter {
		t.Fatalf("lost updates: got %d tasks, want %d", len(st.Tasks), writers*perWriter)
	}
	if rev != 1+writers*perWriter {
		t.Fatalf("revision=%d want %d", rev, 1+writers*perWriter)
	}
	if err := s.Doctor(); err != nil {
		t.Fatalf("doctor after concurrent writes: %v", err)
	}
}

func TestCheckpointOwnershipAndAtomicRestore(t *testing.T) {
	s := newTestStore(t)
	if err := s.Update("ProjectCreated", func(st *State) error {
		st.Projects["p1"] = Project{ID: "p1", Name: "one", Development: "ACTIVE"}
		st.Projects["p2"] = Project{ID: "p2", Name: "two", Development: "ACTIVE"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateCheckpoint("p1"); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListCheckpoints("p1")
	if err != nil || len(list) != 1 || list[0].ProjectID != "p1" {
		t.Fatalf("p1 checkpoints: %+v err=%v", list, err)
	}
	cpID := list[0].ID
	// cross-project restore must be rejected without changing state
	if _, err := s.RestoreCheckpoint(cpID, "p2"); err == nil {
		t.Fatal("cross-project restore must be rejected")
	}
	// mutate state after the checkpoint
	if err := s.Update("ProjectCreated", func(st *State) error {
		st.Projects["p3"] = Project{ID: "p3", Name: "three", Development: "ACTIVE"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// same-project restore succeeds and is journaled
	if _, err := s.RestoreCheckpoint(cpID, "p1"); err != nil {
		t.Fatalf("restore: %v", err)
	}
	st, _, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st.Projects["p3"]; ok {
		t.Fatal("state after checkpoint must not survive restore")
	}
	if _, ok := st.Projects["p1"]; !ok {
		t.Fatal("checkpointed project lost after restore")
	}
	if err := s.Doctor(); err != nil {
		t.Fatalf("doctor after checkpoint restore: %v", err)
	}
	// corrupt digest must fail closed
	db, err := s.OpenDB()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE checkpoints SET digest='bad' WHERE id=?", cpID); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if _, err := s.RestoreCheckpoint(cpID, "p1"); err == nil {
		t.Fatal("corrupt checkpoint must be rejected")
	}
	if err := s.Doctor(); err != nil {
		t.Fatalf("doctor after rejected restore: %v", err)
	}
}

func TestExecutionTimestampsPreservedOnUpdate(t *testing.T) {
	s := newTestStore(t)
	start := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	if err := s.SaveExecution(&Execution{
		ID: "exec_1", ProjectID: "p", TaskID: "t", WorkerID: "w1", HarnessID: "local",
		Status: "RUNNING", StartedAt: start, Command: []string{"echo", "hi"},
	}); err != nil {
		t.Fatal(err)
	}
	// completion record carries only status/result: identity and start keep
	if err := s.SaveExecution(&Execution{
		ID: "exec_1", ProjectID: "p", TaskID: "t", Status: "COMPLETED", Result: "VERIFIED",
	}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetExecution("exec_1")
	if err != nil {
		t.Fatal(err)
	}
	if !got.StartedAt.Equal(start) {
		t.Fatalf("started_at lost: got %v want %v", got.StartedAt, start)
	}
	if got.WorkerID != "w1" || got.HarnessID != "local" {
		t.Fatalf("identity lost: %+v", got)
	}
	if len(got.Command) != 2 || got.Status != "COMPLETED" {
		t.Fatalf("record wrong: %+v", got)
	}
}

func TestBudgetsAreConcurrencySafe(t *testing.T) {
	s := newTestStore(t)
	if err := s.Update("ProjectCreated", func(st *State) error {
		st.Projects["p"] = Project{ID: "p", Name: "budgeted", Development: "ACTIVE", BudgetUSD: 1.0}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// 10 workers each reserve 0.15 concurrently: only 6 fit in $1.00.
	const workers = 10
	const est = 0.15
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.ReserveBudget("p", est); err == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if ok != 6 {
		t.Fatalf("reservations admitted=%d want 6 (1.0 / 0.15)", ok)
	}
	_, spent, reserved, err := s.ProjectBudget("p")
	if err != nil {
		t.Fatal(err)
	}
	if reserved < 0.899 || reserved > 0.901 || spent != 0 {
		t.Fatalf("reserved=%v spent=%v", reserved, spent)
	}
	// Reconcile one reservation with its actual cost.
	if err := s.ReconcileBudget("p", est, 0.2); err != nil {
		t.Fatal(err)
	}
	_, spent, reserved, _ = s.ProjectBudget("p")
	if spent != 0.2 || reserved < 0.749 || reserved > 0.751 {
		t.Fatalf("after reconcile spent=%v reserved=%v", spent, reserved)
	}
	// Unbudgeted project cannot reserve.
	if err := s.Update("ProjectCreated", func(st *State) error {
		st.Projects["u"] = Project{ID: "u", Name: "unbounded", Development: "ACTIVE"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.ReserveBudget("u", 0.01); err == nil {
		t.Fatal("unbudgeted project must refuse reservations")
	}
}

func TestWorkerSlotsAndStaleDetection(t *testing.T) {
	s := newTestStore(t)
	w := &discovery.WorkerProfile{ID: "w1", Name: "w", HarnessType: "local-process", MaxLoad: 2, Status: "AVAILABLE", LastHeartbeat: time.Now().UTC()}
	if err := s.SaveWorkerProfile(w); err != nil {
		t.Fatal(err)
	}
	if err := s.ClaimWorkerSlot("w1", time.Minute); err != nil {
		t.Fatalf("first claim: %v", err)
	}
	if err := s.ClaimWorkerSlot("w1", time.Minute); err != nil {
		t.Fatalf("second claim: %v", err)
	}
	if err := s.ClaimWorkerSlot("w1", time.Minute); err == nil {
		t.Fatal("third claim must be refused at max load")
	}
	if err := s.ReleaseWorkerSlot("w1"); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetWorkerProfile("w1")
	if got.CurrentLoad != 1 || got.Status != "BUSY" {
		t.Fatalf("after release: %+v", got)
	}
	if err := s.ReleaseWorkerSlot("w1"); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetWorkerProfile("w1")
	if got.CurrentLoad != 0 || got.Status != "AVAILABLE" {
		t.Fatalf("after full release: %+v", got)
	}
	// stale worker is marked offline and load released
	if err := s.ClaimWorkerSlot("w1", time.Minute); err != nil {
		t.Fatal(err)
	}
	stale, err := s.MarkStaleWorkers(time.Nanosecond)
	if err != nil || len(stale) != 1 || stale[0] != "w1" {
		t.Fatalf("stale=%v err=%v", stale, err)
	}
	got, _ = s.GetWorkerProfile("w1")
	if got.Status != "OFFLINE" || got.CurrentLoad != 0 {
		t.Fatalf("stale worker: %+v", got)
	}
	if err := s.ClaimWorkerSlot("w1", time.Minute); err == nil {
		t.Fatal("offline worker must refuse claims")
	}
}

func TestProblemLifecycleDedupAndEvidence(t *testing.T) {
	s := newTestStore(t)
	if err := s.Update("ProjectCreated", func(st *State) error {
		st.Projects["p"] = Project{ID: "p", Name: "proj", Development: "ACTIVE"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	pr, err := s.CreateProblem(Problem{ProjectID: "p", Title: "Broken save", Category: "defect", Severity: "HIGH", Priority: 2})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if pr.Status != ProblemDiscovered {
		t.Fatalf("status=%s", pr.Status)
	}
	// duplicate open problem refused (case-insensitive)
	if _, err := s.CreateProblem(Problem{ProjectID: "p", Title: "broken SAVE"}); err == nil {
		t.Fatal("duplicate open problem must be refused")
	}
	// invalid transition: DISCOVERED -> VERIFIED
	if _, err := s.TransitionProblemStatus(pr.ID, ProblemVerified, "", nil); err == nil {
		t.Fatal("DISCOVERED->VERIFIED must be rejected")
	}
	// DISCOVERED -> READY -> IN_PROGRESS -> RESOLVED -> VERIFIED (needs evidence)
	for _, to := range []string{ProblemReady, ProblemInProgress, ProblemResolved} {
		if _, err := s.TransitionProblemStatus(pr.ID, to, "fixed in commit", nil); err != nil {
			t.Fatalf("-> %s: %v", to, err)
		}
	}
	if _, err := s.TransitionProblemStatus(pr.ID, ProblemVerified, "", nil); err == nil {
		t.Fatal("VERIFIED without evidence must be rejected")
	}
	got, err := s.TransitionProblemStatus(pr.ID, ProblemVerified, "", []string{"ev_1"})
	if err != nil || got.Status != ProblemVerified {
		t.Fatalf("verified: %v %+v", err, got)
	}
	// summary: one verified problem is not open
	sum, err := s.ProblemsSummary("p")
	if err != nil || sum.Total != 1 || sum.Open != 0 || sum.CriticalOpen != 0 {
		t.Fatalf("summary=%+v err=%v", sum, err)
	}
	// reopen regression: VERIFIED -> READY
	if _, err := s.TransitionProblemStatus(pr.ID, ProblemReopened(), "regressed", nil); err != nil {
		t.Fatalf("reopen: %v", err)
	}
	sum, _ = s.ProblemsSummary("p")
	if sum.Open != 1 {
		t.Fatalf("reopened problem must be open: %+v", sum)
	}
}

func TestPromoteProblemToTask(t *testing.T) {
	s := newTestStore(t)
	if err := s.Update("ProjectCreated", func(st *State) error {
		st.Projects["p"] = Project{ID: "p", Name: "proj", Development: "ACTIVE"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	pr, err := s.CreateProblem(Problem{ProjectID: "p", Title: "Fix stale state", Severity: "HIGH", Priority: 1, Risk: "R2"})
	if err != nil {
		t.Fatal(err)
	}
	task, err := s.PromoteProblem(pr.ID, Task{Command: []string{"true"}}, t.TempDir(), true)
	if err != nil {
		t.Fatalf("promote: %v", err)
	}
	if task.ID == "" || task.State != "READY" || task.Risk != "R2" || task.Priority != 1 || task.Title != "Fix stale state" {
		t.Fatalf("task=%+v", task)
	}
	st, _, _ := s.Load()
	if st.Problems[pr.ID].TaskID != task.ID {
		t.Fatalf("problem link=%q", st.Problems[pr.ID].TaskID)
	}
	if st.Problems[pr.ID].Status != ProblemReady {
		t.Fatalf("problem status=%s", st.Problems[pr.ID].Status)
	}
	// second promote refused
	if _, err := s.PromoteProblem(pr.ID, Task{Command: []string{"true"}}, t.TempDir(), false); err == nil {
		t.Fatal("double promote must be refused")
	}
	if err := s.Doctor(); err != nil {
		t.Fatalf("doctor: %v", err)
	}
}

func TestPromoteBacklogItem(t *testing.T) {
	s := newTestStore(t)
	if err := s.Update("ProjectCreated", func(st *State) error {
		st.Projects["p"] = Project{ID: "p", Name: "proj", Development: "ACTIVE"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := s.SaveBacklogItems([]discovery.BacklogItem{
		{ID: "bl_1", ProjectID: "p", Title: "Add feature", Priority: 1, State: discovery.BacklogStateReady, Risk: "R1"},
		{ID: "bl_2", ProjectID: "p", Title: "Dependent", Priority: 2, State: discovery.BacklogStateReady, Risk: "R1", Dependencies: []string{"bl_1"}},
	}); err != nil {
		t.Fatal(err)
	}
	// dependency without linked task is refused
	if _, err := s.PromoteBacklogItem("bl_2", Task{Command: []string{"true"}}, t.TempDir(), true); err == nil {
		t.Fatal("promote must refuse dependency without linked task")
	}
	t1, err := s.PromoteBacklogItem("bl_1", Task{Command: []string{"true"}}, t.TempDir(), true)
	if err != nil {
		t.Fatalf("promote bl_1: %v", err)
	}
	if t1.State != "READY" || t1.Priority != 1 || t1.Title != "Add feature" {
		t.Fatalf("task=%+v", t1)
	}
	b1, _ := s.GetBacklogItem("bl_1")
	if b1.TaskID != t1.ID {
		t.Fatalf("backlog link=%q", b1.TaskID)
	}
	// double promote refused
	if _, err := s.PromoteBacklogItem("bl_1", Task{Command: []string{"true"}}, t.TempDir(), false); err == nil {
		t.Fatal("double promote must be refused")
	}
	// dependent now inherits the linked task dependency
	t2, err := s.PromoteBacklogItem("bl_2", Task{Command: []string{"true"}}, t.TempDir(), false)
	if err != nil {
		t.Fatalf("promote bl_2: %v", err)
	}
	if len(t2.Dependencies) != 1 || t2.Dependencies[0] != t1.ID {
		t.Fatalf("deps=%v", t2.Dependencies)
	}
	_ = now
	if err := s.Doctor(); err != nil {
		t.Fatalf("doctor: %v", err)
	}
}

func TestBacklogSyncsFromLinkedTask(t *testing.T) {
	s := newTestStore(t)
	if err := s.Update("ProjectCreated", func(st *State) error {
		st.Projects["p"] = Project{ID: "p", Name: "proj", Development: "ACTIVE"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveBacklogItems([]discovery.BacklogItem{
		{ID: "bl_1", ProjectID: "p", Title: "Work", State: discovery.BacklogStateBacklog, Risk: "R1"},
	}); err != nil {
		t.Fatal(err)
	}
	task, err := s.PromoteBacklogItem("bl_1", Task{Command: []string{"true"}}, t.TempDir(), true)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := s.GetBacklogItem("bl_1")
	if b.State != discovery.BacklogStateReady {
		t.Fatalf("state after promote=%s want READY", b.State)
	}
	if err := s.SyncBacklogForTask(task.ID, discovery.BacklogStateCompleted); err != nil {
		t.Fatal(err)
	}
	b, _ = s.GetBacklogItem("bl_1")
	if b.State != discovery.BacklogStateCompleted || b.CompletedAt == nil {
		t.Fatalf("state after sync=%s completed=%v", b.State, b.CompletedAt)
	}
}

func TestProblemSyncsFromVerifiedTask(t *testing.T) {
	s := newTestStore(t)
	if err := s.Update("ProjectCreated", func(st *State) error {
		st.Projects["p"] = Project{ID: "p", Name: "proj", Development: "ACTIVE"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	pr, _ := s.CreateProblem(Problem{ProjectID: "p", Title: "Fix bug", Severity: "HIGH"})
	task, err := s.PromoteProblem(pr.ID, Task{Command: []string{"true"}}, t.TempDir(), true)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SyncProblemForTask(task.ID, "INFERRED", "ev_1"); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetProblem(pr.ID)
	if got.Status != ProblemResolved {
		t.Fatalf("INFERRED should leave problem RESOLVED, got %s", got.Status)
	}
	// a second verified completion advances to VERIFIED with evidence
	pr2, _ := s.CreateProblem(Problem{ProjectID: "p", Title: "Fix bug 2", Severity: "LOW"})
	task2, _ := s.PromoteProblem(pr2.ID, Task{Command: []string{"true"}}, t.TempDir(), true)
	if err := s.SyncProblemForTask(task2.ID, "VERIFIED", "ev_2"); err != nil {
		t.Fatal(err)
	}
	got2, _ := s.GetProblem(pr2.ID)
	if got2.Status != ProblemVerified || len(got2.EvidenceRefs) == 0 {
		t.Fatalf("VERIFIED sync: %+v", got2)
	}
}

func TestProblemBlockedWhenTaskFails(t *testing.T) {
	s := newTestStore(t)
	if err := s.Update("ProjectCreated", func(st *State) error {
		st.Projects["p"] = Project{ID: "p", Name: "proj", Development: "ACTIVE"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	pr, _ := s.CreateProblem(Problem{ProjectID: "p", Title: "Broken", Severity: "HIGH"})
	task, _ := s.PromoteProblem(pr.ID, Task{Command: []string{"false"}}, t.TempDir(), true)
	if err := s.SyncProblemBlockedForTask(task.ID, "task failed: exit=1"); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetProblem(pr.ID)
	if got.Status != ProblemBlocked {
		t.Fatalf("status=%s want BLOCKED", got.Status)
	}
	if !strings.Contains(got.RootCause, "exit=1") {
		t.Fatalf("root cause=%q", got.RootCause)
	}
	// already blocked: idempotent (no duplicate reason)
	if err := s.SyncProblemBlockedForTask(task.ID, "task failed: exit=1"); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetProblem(pr.ID)
	if strings.Count(got.RootCause, "exit=1") != 1 {
		t.Fatalf("duplicated reason: %q", got.RootCause)
	}
}
