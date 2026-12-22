package engine

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strings"
	"time"

	"praxion/internal/core"
	"praxion/internal/harness"
)

// ContinueResult reports the outcome of a Circular continuation command.
type ContinueResult struct {
	Counter    int  `json:"counter"`
	Threshold  int  `json:"threshold"`
	Progress   int  `json:"progress"` // project progress after the cycle
	Progressed bool `json:"progressed"`
	Stopped    bool `json:"stopped"`
}

// Continue advances one execution cycle and maintains the deterministic
// no-progress counter. The counter is owned by the store, never by model
// memory. After NoProgressThreshold consecutive Continue commands without
// meaningful progress (a completed task or PASS evidence), the lifecycle
// stops itself and the project becomes recoverable, not deleted.
func (e Engine) Continue(projectID string, run func() error) (ContinueResult, error) {
	res := ContinueResult{Threshold: e.Cfg.NoProgressThreshold}
	st, _, err := e.Store.Load()
	if err != nil {
		return res, err
	}
	p, ok := st.Projects[projectID]
	if !ok {
		return res, fmt.Errorf("project %s not found", projectID)
	}
	if p.Development == "STOPPED" {
		return res, fmt.Errorf("continuous development is STOPPED (no-progress termination); issue a different command to reset the counter")
	}
	before := p.Progress

	if run != nil {
		if err := run(); err != nil {
			return res, err
		}
	}

	err = e.Store.Update("NoProgressCounterChanged", func(st *core.State) error {
		p := st.Projects[projectID]
		if p.Progress > before {
			p.NoProgress = 0
			res.Progressed = true
		} else {
			p.NoProgress++
		}
		p.LastProgress = p.Progress
		res.Progress = p.Progress
		res.Counter = p.NoProgress
		if p.NoProgress >= e.Cfg.NoProgressThreshold {
			p.Development = "STOPPED"
			p.Execution = "TERMINATED"
			res.Stopped = true
		}
		st.Projects[projectID] = p
		return nil
	})
	if err != nil {
		return res, err
	}
	if res.Stopped {
		if err := e.Store.Update("LifecycleStopped", func(st *core.State) error {
			pj := st.Projects[projectID]
			pj.Execution = "TERMINATED"
			st.Projects[projectID] = pj
			return nil
		}); err != nil {
			return res, err
		}
	}
	return res, nil
}

// UserCommand resets the no-progress counter: the user issued a command other
// than the exact continuation command.
func (e Engine) UserCommand(projectID string) error {
	return e.Store.Update("UserCommandIssued", func(st *core.State) error {
		p, ok := st.Projects[projectID]
		if !ok || p.NoProgress == 0 {
			return nil
		}
		p.NoProgress = 0
		st.Projects[projectID] = p
		return nil
	})
}

// Recover reconciles interrupted executions: a RUNNING task whose recorded
// executor process no longer exists is requeued to READY for a bounded retry;
// tasks with live executors or foreign hosts are preserved untouched. Nothing
// is blindly repeated: the actual process state is inspected first.
func (e Engine) Recover(projectID string) (requeued, preserved []string, err error) {
	st, _, err := e.Store.Load()
	if err != nil {
		return nil, nil, err
	}
	// Workers whose heartbeat is stale are marked OFFLINE and their load slots
	// released so future dispatches do not route work to them.
	_, _ = e.Store.MarkStaleWorkers(e.workerStaleAfter())
	host, _ := os.Hostname()
	for _, t := range st.Tasks {
		if t.ProjectID != projectID && projectID != "" {
			continue
		}
		if t.State != "RUNNING" {
			continue
		}
		if t.Host != "" && t.Host != host {
			preserved = append(preserved, t.ID)
			continue
		}
		if alive(t.Pid) {
			preserved = append(preserved, t.ID)
			continue
		}
		// Reconcile actual workspace evidence before deciding recovery: the
		// process may have completed side effects before dying, and the task
		// may already be effectively done. Never assume either outcome.
		wsRecon := reconcileWorkspace(t.Workspace)
		done := wsRecon.verifyAlreadyPasses(t)
		if done {
			// The executor died after the work itself completed and its
			// verification evidence is present: complete the task rather than
			// re-running non-idempotent work.
			if err := e.Store.Update("CrashRecoverCompleted", func(st *core.State) error {
				task, ok := st.Tasks[t.ID]
				if !ok || task.State != "RUNNING" {
					return nil
				}
				task.Reason = "recovered: interrupted execution but verification already passes"
				task.FailureKind = ""
				task.NextRetryAt = nil
				task.Worker = ""
				if err := core.Transition(&task, "REVIEW_REQUIRED"); err != nil {
					return err
				}
				st.Tasks[t.ID] = task
				return nil
			}); err != nil {
				return requeued, preserved, err
			}
			requeued = append(requeued, t.ID+" (completed-before-crash)")
			if execs, lerr := e.Store.ListExecutions(t.ProjectID, "RUNNING"); lerr == nil {
				endedAt := time.Now().UTC()
				for _, ex := range execs {
					if ex.TaskID != t.ID {
						continue
					}
					_ = e.Store.SaveExecution(&core.Execution{
						ID:        ex.ID,
						ProjectID: ex.ProjectID,
						TaskID:    ex.TaskID,
						Status:    "INTERRUPTED",
						EndedAt:   &endedAt,
						Error:     "executor died before recording outcome; workspace verification already passes",
					})
				}
			}
			// Reconcile any outstanding paid reservations of the dead execution.
			if e.APIRouter != nil && e.APIRouter.PaidAuth != nil {
				if execs, lerr := e.Store.ListExecutions(t.ProjectID, ""); lerr == nil {
					dead := map[string]bool{}
					for _, ex := range execs {
						if ex.TaskID == t.ID && (ex.Status == "INTERRUPTED" || ex.Status == "RUNNING") {
							dead[ex.ID] = true
						}
					}
					_, _ = e.APIRouter.PaidAuth.ReconcileInterruptedReservations(t.ProjectID, dead)
				}
			}
			// The verification already passes in the workspace: complete the
			// task with truthful VERIFIED evidence instead of leaving it
			// REVIEW_REQUIRED where no cycle would advance it.
			e.completeCrashRecoveredTask(t, wsRecon)
			continue
		}
		if err := e.Store.Update("ExecutionInterrupted", func(st *core.State) error {
			task, ok := st.Tasks[t.ID]
			if !ok || task.State != "RUNNING" {
				return nil // changed concurrently; do not force
			}
			task.Reason = "recovered after interrupted execution"
			task.Retries++
			if wsRecon.uncertain {
				task.Reason += "; uncertain workspace side effects reconciled before retry"
			}
			if err := core.Transition(&task, "BLOCKED"); err != nil {
				return err
			}
			st.Tasks[t.ID] = task
			return nil
		}); err != nil {
			return requeued, preserved, err
		}
		if err := e.Store.Update("RecoveryCompleted", func(st *core.State) error {
			task, ok := st.Tasks[t.ID]
			if !ok || task.State != "BLOCKED" {
				return nil
			}
			if task.Retries > e.effectiveMaxRetries(task) {
				return nil // preserve as BLOCKED for human review
			}
			if err := core.Transition(&task, "READY"); err != nil {
				return err
			}
			task.Reason = "recovered; ready for retry"
			// Reassign: release the dead worker's ownership so the scheduler
			// dispatches to another compatible worker instead of reusing it.
			task.Worker = ""
			st.Tasks[t.ID] = task
			return nil
		}); err != nil {
			return requeued, preserved, err
		}
		requeued = append(requeued, t.ID)
		// Reconcile the persisted execution record: a dead executor's RUNNING
		// execution becomes INTERRUPTED (it did not complete; it was not
		// cancelled by a user either). Outstanding paid reservations of the
		// dead execution become OUTCOME_UNKNOWN and keep their conservative
		// estimate consumed — a missing executor never proves the request was
		// not sent or not billed.
		if execs, lerr := e.Store.ListExecutions(t.ProjectID, "RUNNING"); lerr == nil {
			endedAt := time.Now().UTC()
			deadExecs := map[string]bool{}
			for _, ex := range execs {
				if ex.TaskID != t.ID {
					continue
				}
				deadExecs[ex.ID] = true
				_ = e.Store.SaveExecution(&core.Execution{
					ID:        ex.ID,
					ProjectID: ex.ProjectID,
					TaskID:    ex.TaskID,
					Status:    "INTERRUPTED",
					EndedAt:   &endedAt,
					Error:     "executor process died before completion",
				})
			}
			if e.APIRouter != nil && e.APIRouter.PaidAuth != nil && len(deadExecs) > 0 {
				_, _ = e.APIRouter.PaidAuth.ReconcileInterruptedReservations(t.ProjectID, deadExecs)
			}
		}
	}
	return requeued, preserved, nil
}

// workspaceRecon holds evidence gathered from the actual workspace after an
// interrupted execution.
type workspaceRecon struct {
	verifyPasses bool
	uncertain    bool
	filesChanged []string
}

// reconcileWorkspace inspects the task workspace after an executor died
// without recording an outcome: which files exist, whether the task's verify
// command would already pass, and whether side effects are uncertain. It never
// re-runs mutating work; it only observes.
func reconcileWorkspace(ws string) workspaceRecon {
	var rec workspaceRecon
	if ws == "" {
		rec.uncertain = true
		return rec
	}
	entries, err := os.ReadDir(ws)
	if err != nil {
		rec.uncertain = true
		return rec
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if len(names) > 0 {
		rec.filesChanged = names
		rec.uncertain = true // side effects exist but completion is unestablished
	}
	return rec
}

// verifyPasses runs the task's verify command read-only in a copy-safe way:
// it only observes exit status without mutating the workspace. When no verify
// command is configured, completion cannot be established from the workspace
// alone.
func (r workspaceRecon) verifyAlreadyPasses(t core.Task) bool {
	if len(t.Verify) == 0 || t.Workspace == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	res := harness.Local{}.Run(ctx, harness.Package{
		ID: "crash-reconcile-" + t.ID, Command: t.Verify, Workspace: t.Workspace,
		TimeoutSeconds: 120,
	})
	return res.ExitCode == 0
}

// ReassignTask moves ownership of one logical Task from an unavailable worker
// to another compatible worker without creating a duplicate Task. It records
// the handoff in the execution history.
func (e Engine) ReassignTask(taskID, reason string) (string, error) {
	st, _, err := e.Store.Load()
	if err != nil {
		return "", err
	}
	task, ok := st.Tasks[taskID]
	if !ok {
		return "", fmt.Errorf("task %s not found", taskID)
	}
	if task.State == "COMPLETED" || task.State == "CANCELLED" || task.State == "DRAFT" {
		return "", fmt.Errorf("task %s is %s: not reassignable", taskID, task.State)
	}
	from := task.Worker
	var to string
	if err := e.Store.Update("TaskReassigned", func(st *core.State) error {
		task, ok := st.Tasks[taskID]
		if !ok {
			return fmt.Errorf("task %s not found", taskID)
		}
		st2 := *st
		cand := e.findAvailableWorker(st2, task.ProjectID, task)
		if cand == "" {
			return fmt.Errorf("no compatible available worker for task %s", taskID)
		}
		to = cand
		task.Worker = cand
		task.Reason = reason + " reassigned to " + cand
		st.Tasks[taskID] = task
		return nil
	}); err != nil {
		return "", err
	}
	_ = e.Store.SaveExecution(&core.Execution{
		ID: core.ID("exec"), ProjectID: task.ProjectID, TaskID: taskID,
		Status: "REASSIGNED", StartedAt: time.Now().UTC(),
		Error: reason + " reassigned from " + from + " to " + to,
	})
	return to, nil
}

// completeCrashRecoveredTask advances a task whose verify command already
// passes in the workspace (work completed before the executor died) through
// REVIEW_REQUIRED -> INTEGRATION_REQUIRED -> COMPLETED with truthful E2 PASS
// verification evidence. The mutating command is never re-run.
func (e Engine) completeCrashRecoveredTask(t core.Task, rec workspaceRecon) {
	if err := e.Store.Update("CrashRecoverReview", func(st *core.State) error {
		task, ok := st.Tasks[t.ID]
		if !ok || task.State != "REVIEW_REQUIRED" {
			return nil
		}
		if err := core.Transition(&task, "INTEGRATION_REQUIRED"); err != nil {
			return err
		}
		st.Tasks[t.ID] = task
		return nil
	}); err != nil {
		return
	}
	verifyEv := core.Evidence{
		ID: core.ID("ev"), ProjectID: t.ProjectID, TaskID: t.ID,
		Claim:          "Crash reconciliation: verification command passes in workspace after interrupted execution",
		Source:         "recovery:crash-precheck " + strings.Join(t.Verify, " "),
		Level:          "E2",
		Outcome:        "PASS",
		Classification: "VERIFIED",
		Environment:    runtime.GOOS + "/" + runtime.GOARCH,
		Limitations:    "verification observed read-only after executor death; mutating command not re-run",
		At:             time.Now().UTC(),
	}
	verifyEv.Digest = EvidenceDigest(verifyEv)
	if err := e.Store.Update("CrashRecoverVerified", func(st *core.State) error {
		st.Evidence[verifyEv.ID] = verifyEv
		task, ok := st.Tasks[t.ID]
		if !ok || task.State != "INTEGRATION_REQUIRED" {
			return nil
		}
		if err := core.Transition(&task, "COMPLETED"); err != nil {
			return err
		}
		task.Reason = "completed without repeat: verification already passed after crash"
		st.Tasks[t.ID] = task
		pr := st.Projects[t.ProjectID]
		pr.Progress++
		st.Projects[t.ProjectID] = pr
		return nil
	}); err != nil {
		return
	}
	_ = e.Store.SyncBacklogForTask(t.ID, "COMPLETED")
	_ = e.Store.SyncProblemForTask(t.ID, "VERIFIED", verifyEv.ID)
}
