package engine

import (
	"fmt"
	"time"

	"praxion/internal/core"
	"praxion/internal/models"
)

// recoverFailedAttempt applies Praxion-owned recovery to one failed execution
// attempt of a logical Task. Agent Failure != Task Failure:
//
//   - the attempt is recorded as FAILED with its classification;
//   - the Task was moved to WAITING (never terminal FAILED by the attempt);
//   - transient retryable failures are requeued READY with backoff/Retry-After
//     while retry budget remains;
//   - retry budget exhaustion moves the Task to BLOCKED (waiting for
//     intervention), not FAILED;
//   - permanent and non-retryable failures leave the Task WAITING with the
//     exact recovery requirement recorded (credential/config/provider/recovery),
//     resumable once the blocker is resolved.
func (e Engine) recoverFailedAttempt(projectID, taskID string, ev core.Evidence, attemptKind string, attemptRetryAfter int, partial string, execID string) TaskReport {
	// Attribute the failed attempt to the endpoint that produced it when the
	// API router recorded an observation for this execution. HTTP-level
	// failures keep task_success unset (not every 5xx proves a task failure),
	// but an attempt that ran and produced a result failing acceptance is a
	// genuine task-level failure observation.
	if e.APIRouter != nil && taskSuccessShouldBeFalse(attemptKind) {
		e.APIRouter.RecordOutcome(execID, false, false, 0, "task-outcome-failed")
	}
	kind := attemptKind
	ra := attemptRetryAfter
	var cont *core.Continuation
	st, _, err := e.Store.Load()
	if err == nil {
		if task, ok := st.Tasks[taskID]; ok {
			if task.FailureKind != "" {
				kind = task.FailureKind
			}
			if task.RetryAfterSecs > 0 {
				ra = task.RetryAfterSecs
			}
			// Carry forward any earlier partial output when the current
			// attempt produced none (e.g. a retry after output truncation).
			if partial == "" && task.Continuation != nil {
				partial = task.Continuation.PartialOutput
			}
			cont = e.buildContinuation(st, task, kind, partial)
		}
	}
	perm := models.FailureClassOfKind(kind) == models.ClassPermanent
	nr := kind != "" && !models.KindRetryable(kind)

	outcome := "WAITING"
	if perm || nr {
		decision := "waiting for credential/config resolution"
		if nr {
			decision = "recovery required before retry"
		}
		if kind == string(models.KindAuth) || kind == string(models.KindCredentialMissing) {
			decision = "waiting for valid credential or authorized provider"
		}
		if err := e.Store.Update("TaskRecoveryDeferred", func(st *core.State) error {
			task, ok := st.Tasks[taskID]
			if !ok || task.State != "WAITING" {
				return nil
			}
			prev := task.Reason
			if perm {
				task.Reason = fmt.Sprintf("%s | permanent execution failure (%s): not retried; %s", prev, kind, decision)
			} else {
				task.Reason = fmt.Sprintf("%s | non-retryable execution failure (%s): %s", prev, kind, decision)
			}
			if cont != nil {
				task.Continuation = cont
			}
			st.Tasks[taskID] = task
			return nil
		}); err != nil {
			return TaskReport{TaskID: taskID, Outcome: "ERROR", Detail: err.Error()}
		}
		task, _ := e.taskByID(taskID)
		if task != nil && task.State != "WAITING" {
			outcome = task.State
		}
	} else {
		requeued := false
		exhausted := false
		var nextAt *time.Time
		if err := e.Store.Update("TaskRecoveryDecided", func(st *core.State) error {
			task, ok := st.Tasks[taskID]
			if !ok || task.State != "WAITING" {
				return nil
			}
			maxRetries := e.effectiveMaxRetries(task)
			if task.Retries > maxRetries {
				if err := core.Transition(&task, "BLOCKED"); err != nil {
					return err
				}
				task.Reason = fmt.Sprintf("%s | retry budget exhausted (%d/%d): task preserved for intervention", task.Reason, task.Retries, maxRetries)
				task.NextRetryAt = nil
				if cont != nil {
					task.Continuation = cont
				}
				exhausted = true
				st.Tasks[taskID] = task
				return nil
			}
			if err := core.Transition(&task, "READY"); err != nil {
				return err
			}
			delay := time.Duration(2<<min(task.Retries, 4)) * time.Second
			if delay > 60*time.Second {
				delay = 60 * time.Second
			}
			if kind == string(models.KindRateLimited) && ra > 0 {
				if raSecs := time.Duration(ra) * time.Second; raSecs > delay {
					delay = raSecs
				}
			}
			if kind != "" && delay > 0 {
				next := time.Now().Add(delay)
				nextAt = &next
				task.NextRetryAt = &next
				task.Reason = fmt.Sprintf("scheduled retry (backoff %s)", delay.Round(time.Second))
			} else {
				task.NextRetryAt = nil
				task.Reason = "scheduled retry"
			}
			requeued = true
			if cont != nil {
				task.Continuation = cont
			}
			st.Tasks[taskID] = task
			return nil
		}); err != nil {
			return TaskReport{TaskID: taskID, Outcome: "ERROR", Detail: err.Error()}
		}
		_ = nextAt
		if exhausted {
			outcome = "BLOCKED"
		} else if requeued {
			outcome = "RETRYING"
		}
		if !exhausted && !requeued {
			if task, _ := e.taskByID(taskID); task != nil {
				switch task.State {
				case "READY":
					outcome = "RETRYING"
				case "BLOCKED":
					outcome = "BLOCKED"
				case "FAILED":
					outcome = "FAILED"
				}
			}
		}
	}

	endedAt := time.Now().UTC()
	execStatus := "FAILED"
	execErr := ev.Limitations
	if outcome == "WAITING" || outcome == "BLOCKED" {
		// Attempt ended; keep the classified attempt record.
		execStatus = "FAILED"
	}
	if err := e.Store.SaveExecution(&core.Execution{
		ID:          execID,
		ProjectID:   projectID,
		TaskID:      taskID,
		Status:      execStatus,
		EndedAt:     &endedAt,
		Error:       execErr,
		EvidenceID:  ev.ID,
		ExitCode:    ev.ExitCode,
		FailureKind: kind,
	}); err != nil {
		return TaskReport{TaskID: taskID, Outcome: "ERROR", Detail: fmt.Sprintf("execution record: %v", err)}
	}
	if outcome == "BLOCKED" {
		_ = e.Store.SyncBacklogForTask(taskID, "BLOCKED")
		_ = e.Store.SyncProblemBlockedForTask(taskID, "retry budget exhausted: "+ev.Limitations)
	}
	detail := ev.Limitations
	if kind != "" {
		detail = kind + ": " + detail
	}
	return TaskReport{TaskID: taskID, Outcome: outcome, Detail: detail, Evidence: ev.ID}
}

// taskByID loads one task from persisted state.
func (e Engine) taskByID(taskID string) (*core.Task, error) {
	st, _, err := e.Store.Load()
	if err != nil {
		return nil, err
	}
	t, ok := st.Tasks[taskID]
	if !ok {
		return nil, fmt.Errorf("task %s not found", taskID)
	}
	return &t, nil
}

// effectiveMaxRetries returns the per-task retry budget when the task
// specifies a positive value, otherwise the engine configuration default.
func (e Engine) effectiveMaxRetries(t core.Task) int {
	if t.MaxRetries > 0 {
		return t.MaxRetries
	}
	return e.Cfg.MaxRetries
}

// taskSuccessShouldBeFalse reports whether the failure kind represents an
// executed attempt whose result failed acceptance (not a transport/provider
// fault where the task outcome is unestablished).
func taskSuccessShouldBeFalse(kind string) bool {
	switch kind {
	case "", string(models.KindOutputLimit), string(models.KindTruncated), string(models.KindContextExhausted), string(models.KindMalformed), string(models.KindNoChoices):
		return true
	}
	return false
}
