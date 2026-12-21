package engine

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"praxion/internal/core"
)

// maxContinuationPartial bounds the preserved partial output stored in a
// continuation package so the package stays small enough to fit a rebuilt
// context.
const maxContinuationPartial = 2000

// buildContinuation assembles the bounded, machine-readable package another
// Agent (or a restarted process) needs to resume this logical Task without the
// previous Agent's conversational memory. Secrets are never included.
func (e Engine) buildContinuation(st core.State, task core.Task, kind string, partial string) *core.Continuation {
	c := &core.Continuation{
		TaskID:      task.ID,
		ProjectID:   task.ProjectID,
		Objective:   task.Title,
		Mode:        task.Mode,
		Workspace:   task.Workspace,
		Attempts:    task.Retries,
		FailureKind: kind,
		UpdatedAt:   time.Now().UTC(),
	}
	if c.Objective == "" {
		if task.Prompt != "" {
			c.Objective = firstLine(task.Prompt)
		} else if len(task.Command) > 0 {
			c.Objective = "run command: " + strings.Join(task.Command, " ")
		} else {
			c.Objective = "task " + task.ID
		}
	}
	if len(task.Verify) > 0 {
		c.Acceptance = append(c.Acceptance, "verification command must pass: "+strings.Join(task.Verify, " "))
	} else if task.Mode == "autofix" {
		c.Acceptance = append(c.Acceptance, "independent verification must pass after applied edits")
	} else if task.Mode == "model" {
		c.Acceptance = append(c.Acceptance, "deliverable written in workspace and independently verified when a verify command is set")
	} else {
		c.Acceptance = append(c.Acceptance, "command must exit 0")
	}
	// Evidence references and completed work from persisted history.
	var evIDs []string
	for _, ev := range st.Evidence {
		if ev.TaskID != task.ID {
			continue
		}
		evIDs = append(evIDs, ev.ID)
		if ev.Outcome == "PASS" {
			c.Completed = append(c.Completed, ev.Claim)
		}
	}
	sort.Strings(evIDs)
	if len(evIDs) > 10 {
		evIDs = evIDs[len(evIDs)-10:]
	}
	c.EvidenceRefs = evIDs
	// Workspace artifacts (bounded listing, names only, no contents).
	if task.Workspace != "" {
		if entries, err := os.ReadDir(task.Workspace); err == nil {
			for i, ent := range entries {
				if i >= 50 {
					break
				}
				name := ent.Name()
				if ent.IsDir() {
					name += "/"
				}
				c.Artifacts = append(c.Artifacts, name)
			}
		}
	}
	if partial != "" {
		if len(partial) > maxContinuationPartial {
			partial = partial[:maxContinuationPartial]
		}
		c.PartialOutput = partial
	}
	if task.Risk != "" {
		c.Remaining = append(c.Remaining, "risk class "+task.Risk+": authorization requirements unchanged; approval digest invalidated by any task change")
	}
	if b, spent, _, err := e.Store.ProjectBudget(task.ProjectID); err == nil && b > 0 {
		c.BudgetSpentUSD = spent
	}
	if c.SecurityConstraints == "" {
		c.SecurityConstraints = "no secrets in continuation; workspace artifacts are name-listed only; re-run authorization checks before sensitive operations"
	}
	if c.AuthorizationRequirements == "" {
		c.AuthorizationRequirements = "unchanged from task risk class " + task.Risk + "; R2/R3 require approval digest over the exact task package"
	}
	// Remaining work and recovery guidance derived from the failure class.
	switch kind {
	case "CONTEXT_EXHAUSTED":
		c.Remaining = append(c.Remaining, "rebuild a smaller context from this package and finish the task")
		c.NextAction = "resume with a compact prompt built from this continuation package; do not resend the oversized prompt"
		c.Uncertainty = "the previous request never completed; no provider-side side effect was produced by a rejected context"
	case "OUTPUT_LIMIT", "TRUNCATED":
		c.Remaining = append(c.Remaining, "continue the incomplete response and validate the complete artifact")
		c.NextAction = "continue from the preserved partial output in bounded steps; never accept truncated structured output"
		c.Uncertainty = "partial output is valid but incomplete; it must not be treated as a finished deliverable"
	case "AUTH", "CREDENTIAL_MISSING":
		c.Remaining = append(c.Remaining, "resolve credential or authorized provider, then resume")
		c.NextAction = "wait for valid credential/authorized provider, then transition WAITING -> READY"
	case "INVALID_REQUEST", "POLICY", "UNKNOWN_MODEL":
		c.Remaining = append(c.Remaining, "correct the request/config/policy blocker, then resume")
		c.NextAction = "fix the request or choose an authorized compatible model, then transition WAITING -> READY"
	case "QUOTA":
		c.Remaining = append(c.Remaining, "reconcile or authorize budget, then resume")
		c.NextAction = "wait for budget authorization/reconciliation, then transition WAITING -> READY"
	case "RATE_LIMITED":
		c.NextAction = "retry after the provider cooldown deadline"
	case "SERVER_ERROR", "PROVIDER_UNAVAILABLE", "CONNECTION", "TIMEOUT":
		c.NextAction = "retry after backoff, or reassign to a compatible provider"
		c.Uncertainty = "whether the provider processed the request is unestablished; reconcile workspace/records before re-running non-idempotent work"
	default:
		if task.Prompt != "" {
			c.Remaining = append(c.Remaining, "complete the task objective and satisfy acceptance criteria")
		}
		c.NextAction = "inspect the failure evidence, then retry or reassign"
	}
	return c
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

// continuationPrompt builds a bounded prompt for a resumed attempt from the
// persisted continuation package instead of resending an oversized original
// prompt. maxBytes is the caller's context budget.
func continuationPrompt(task core.Task, maxBytes int) string {
	c := task.Continuation
	if c == nil {
		return task.Prompt
	}
	var sb strings.Builder
	sb.WriteString("# Continuation (resumed task; previous context is not available)\n")
	fmt.Fprintf(&sb, "Task: %s (%s)\n", c.TaskID, c.Objective)
	fmt.Fprintf(&sb, "Attempt: %d (last failure: %s)\n", c.Attempts, c.FailureKind)
	if c.Workspace != "" {
		fmt.Fprintf(&sb, "Workspace: %s\n", c.Workspace)
	}
	if len(c.Completed) > 0 {
		sb.WriteString("Completed:\n- " + strings.Join(c.Completed, "\n- ") + "\n")
	}
	if len(c.Remaining) > 0 {
		sb.WriteString("Remaining:\n- " + strings.Join(c.Remaining, "\n- ") + "\n")
	}
	if len(c.Artifacts) > 0 {
		sb.WriteString("Artifacts: " + strings.Join(c.Artifacts, ", ") + "\n")
	}
	if len(c.Acceptance) > 0 {
		sb.WriteString("Acceptance:\n- " + strings.Join(c.Acceptance, "\n- ") + "\n")
	}
	if c.PartialOutput != "" {
		sb.WriteString("Partial output (incomplete; continue it):\n" + c.PartialOutput + "\n")
	}
	if c.NextAction != "" {
		sb.WriteString("Next action: " + c.NextAction + "\n")
	}
	if len(task.Verify) > 0 {
		sb.WriteString("Verification: " + strings.Join(task.Verify, " ") + "\n")
	}
	s := sb.String()
	if maxBytes > 0 && len(s) > maxBytes {
		s = s[:maxBytes]
	}
	return s
}

// needsContinuationPrompt reports whether the next attempt must be rebuilt
// from the continuation package rather than resending the original prompt.
func needsContinuationPrompt(task core.Task) bool {
	if task.Continuation == nil {
		return false
	}
	switch task.Continuation.FailureKind {
	case "CONTEXT_EXHAUSTED", "OUTPUT_LIMIT", "TRUNCATED":
		return true
	}
	return false
}
