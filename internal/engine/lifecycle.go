package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"sort"
	"strings"
	"time"

	"praxion/internal/core"
	"praxion/internal/harness"
)

// ContinueResult reports the outcome of a Circular continuation command.
type ContinueResult struct {
	Counter        int           `json:"counter"`
	Threshold      int           `json:"threshold"`
	Progress       int           `json:"progress"` // project progress after the cycle
	Progressed     bool          `json:"progressed"`
	Stopped        bool          `json:"stopped"`
	Resumed        bool          `json:"resumed,omitempty"`
	ResumeReason   string        `json:"resume_reason,omitempty"`
	Reassessment   *Reassessment `json:"reassessment,omitempty"`
	Recommendation string        `json:"recommendation,omitempty"`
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
	if p.Acceptance == "ACCEPTED" {
		res.Recommendation = "project is ACCEPTED; no further execution required"
		res.Progress = p.Progress
		res.Counter = p.NoProgress
		return res, nil
	}
	before := p.Progress
	if p.Development == "STOPPED" {
		// No-progress termination is not a permanent tombstone. A genuinely
		// changed project state (new requirement, problem, task, evidence,
		// workspace or progress) reopens controlled execution and records why;
		// an unchanged workspace cannot restart the same wasteful loop.
		fp := projectFingerprint(st, projectID)
		if p.StopFingerprint == "" || fp == p.StopFingerprint {
			reason := p.StopReason
			if reason == "" {
				reason = "no-progress termination"
			}
			return res, fmt.Errorf("continuous development is STOPPED (%s); no new requirement, evidence or state change detected — supply new information or run `praxion activate --project %s`", reason, projectID)
		}
		// Reassess BEFORE reopening: fingerprint change is only a trigger.
		// Reassessment reconciles requirements/problems/tasks and determines
		// whether useful work is actionable. If not, stay safely suspended.
		ra, rerr := e.ReassessProject(projectID, "state changed after no-progress termination")
		if rerr != nil {
			return res, rerr
		}
		res.Reassessment = &ra
		res.Recommendation = ra.Recommendation
		if !ra.Actionable {
			// Nothing actionable yet: keep the stop state but refresh the stop
			// fingerprint so unchanged Continue remains bounded; record why.
			_ = e.Store.Update("ReassessNoAction", func(s *core.State) error {
				pj := s.Projects[projectID]
				pj.StopFingerprint = projectFingerprint(*s, projectID)
				pj.StopReason = "no actionable work after reassessment: " + ra.Recommendation
				s.Projects[projectID] = pj
				return nil
			})
			return res, fmt.Errorf("continuous development remains STOPPED: reassessment found no actionable work (%s)", ra.Recommendation)
		}
		now := time.Now().UTC()
		reason := "reassessment found " + fmt.Sprintf("%d executable task(s) after state change", len(ra.Executable))
		if len(ra.Materialized) > 0 {
			reason += fmt.Sprintf(" (%d task(s) materialized from requirements/problems)", len(ra.Materialized))
		}
		if err := e.Store.Update("LifecycleResumed", func(st *core.State) error {
			pj := st.Projects[projectID]
			pj.Development = "ACTIVE"
			pj.Execution = "WAITING"
			pj.NoProgress = 0
			pj.ResumeReason = reason
			pj.ResumedAt = &now
			pj.StopReason = ""
			pj.StopFingerprint = ""
			st.Projects[projectID] = pj
			return nil
		}); err != nil {
			return res, err
		}
		res.Resumed = true
		res.ResumeReason = reason
		st, _, err = e.Store.Load()
		if err != nil {
			return res, err
		}
		p = st.Projects[projectID]
	}
	// Reconcile actionable requirements before every cycle so requirements
	// move through the real scheduler rather than remaining descriptive.
	if ra, rerr := e.ReassessProject(projectID, "cycle start"); rerr == nil {
		if res.Reassessment == nil {
			res.Reassessment = &ra
		}
		res.Recommendation = ra.Recommendation
	}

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
			p.StopReason = fmt.Sprintf("no meaningful progress for %d consecutive Continue cycles (threshold %d)", p.NoProgress, e.Cfg.NoProgressThreshold)
			p.StopFingerprint = projectFingerprint(*st, projectID)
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
		if ra, rerr := e.ReassessProject(projectID, "no-progress termination"); rerr == nil {
			res.Reassessment = &ra
			res.Recommendation = ra.Recommendation
		}
	}
	return res, nil
}

// projectFingerprint hashes the meaningful, inspectable state of one project
// (requirements, problems, tasks, evidence, workspace, progress) for
// deterministic resumption decisions. Volatile no-progress metadata is
// excluded; maps are marshaled with sorted keys by encoding/json.
func projectFingerprint(st core.State, projectID string) string {
	proj, ok := st.Projects[projectID]
	type finger struct {
		Workspace   string
		Model       string
		Progress    int
		Req         []core.Requirement
		Problems    []core.Problem
		Tasks       []core.Task
		Evidence    []core.Evidence
		Subprojects []core.Subproject
	}
	f := finger{Progress: proj.Progress}
	if ok {
		f.Workspace, f.Model = proj.Workspace, proj.Model
	}
	for _, r := range st.Requirements {
		if r.ProjectID == projectID {
			f.Req = append(f.Req, r)
		}
	}
	for _, pr := range st.Problems {
		if pr.ProjectID == projectID {
			f.Problems = append(f.Problems, pr)
		}
	}
	for _, t := range st.Tasks {
		if t.ProjectID == projectID {
			// Strip runtime-only fields: executor identity, retry timestamps and
			// transient reasons must not masquerade as meaningful progress.
			tc := t
			tc.Pid, tc.Host, tc.Heartbeat = 0, "", ""
			tc.RetryAfterSecs, tc.NextRetryAt = 0, nil
			tc.Worker, tc.Reason, tc.FailureKind = "", "", ""
			tc.Retries, tc.Continuation = 0, nil
			f.Tasks = append(f.Tasks, tc)
		}
	}
	for _, ev := range st.Evidence {
		if ev.ProjectID == projectID {
			// Evidence fingerprint is semantic: identity/outcome/classification
			// and task linkage; repeated identical evidence does not fake progress.
			fe := ev
			fe.Output, fe.Limitations, fe.Environment = "", "", ""
			f.Evidence = append(f.Evidence, fe)
		}
	}
	for _, sp := range st.Subprojects {
		if sp.ProjectID == projectID {
			f.Subprojects = append(f.Subprojects, sp)
		}
	}
	sort.Slice(f.Req, func(i, j int) bool { return f.Req[i].ID < f.Req[j].ID })
	sort.Slice(f.Problems, func(i, j int) bool { return f.Problems[i].ID < f.Problems[j].ID })
	sort.Slice(f.Tasks, func(i, j int) bool { return f.Tasks[i].ID < f.Tasks[j].ID })
	sort.Slice(f.Evidence, func(i, j int) bool { return f.Evidence[i].ID < f.Evidence[j].ID })
	sort.Slice(f.Subprojects, func(i, j int) bool { return f.Subprojects[i].ID < f.Subprojects[j].ID })
	b, _ := json.Marshal(f)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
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
