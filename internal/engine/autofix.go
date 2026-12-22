package engine

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strings"
	"time"

	"praxion/internal/core"
	"praxion/internal/fixer"
	"praxion/internal/harness"
	"praxion/internal/inspection"
	"praxion/internal/models"
)

// runAutoFixTask asks the model to propose full-file edits for a defect in the
// task's workspace, validates and applies them, then runs the task's verify
// command in that workspace. On a failed verification the edits are reverted
// and the task FAILS. The model output is untrusted: only validated edits
// inside the workspace are applied.
func (e Engine) runAutoFixTask(ctx context.Context, t core.Task, projectID string) (core.Evidence, error) {
	if e.Router == nil {
		return core.Evidence{}, fmt.Errorf("model router not configured")
	}
	ws := strings.TrimSpace(t.Workspace)
	if ws == "" {
		return core.Evidence{}, fmt.Errorf("autofix task %s has no workspace", t.ID)
	}
	if _, err := os.Stat(ws); err != nil {
		return core.Evidence{}, fmt.Errorf("workspace %s: %w", ws, err)
	}
	verifyCmd := t.Verify
	if len(verifyCmd) == 0 {
		verifyCmd = []string{"sh", "-c", "go test ./..."}
	}
	// Recovery-safe: if a previous interrupted attempt already left the
	// workspace in a verifying state, accept it without calling the model
	// (completed work is not repeated, and a partial fix is not reverted).
	runner := harness.Local{}
	// Only a task with a recorded prior attempt can be "already fixed" by an
	// interrupted autofix. A fresh task whose verify already passes must not
	// be certified VERIFIED without an attempt at the stated objective.
	if t.Retries > 0 {
		pre := runner.Run(ctx, harness.Package{
			ID: t.ID + "-autofix-precheck", Command: verifyCmd, Workspace: ws, TimeoutSeconds: t.TimeoutSeconds,
		})
		if ctx.Err() == nil && pre.ExitCode == 0 {
			return core.Evidence{
				ID: core.ID("ev"), ProjectID: projectID, TaskID: t.ID,
				Claim:  "Workspace verification already passes (fix already applied)",
				Source: "autofix:precheck", Level: "E2", Outcome: "PASS",
				Output: pre.Output, Environment: runtime.GOOS + "/" + runtime.GOARCH,
				Limitations: "verification passed without a new model-proposed edit (recovers an interrupted autofix)",
				At:          time.Now().UTC(),
			}, nil
		}
	}
	if err := e.checkModelBudget(projectID); err != nil {
		return core.Evidence{}, err
	}
	files, _ := inspection.ContextFiles(ws, 6, 64*1024)
	var sb strings.Builder
	names := make([]string, 0, len(files))
	for p := range files {
		names = append(names, p)
	}
	for _, p := range names {
		fmt.Fprintf(&sb, "=== %s ===\n%s\n", p, files[p])
	}
	reserved, budgeted := float64(0), false
	if b, _, _, berr := e.Store.ProjectBudget(projectID); berr == nil && b > 0 {
		est := e.estimateModelCost(t.Model, t.Prompt)
		if err := e.Store.ReserveBudget(projectID, est); err != nil {
			return core.Evidence{}, models.BudgetFailure(err.Error())
		}
		reserved, budgeted = est, true
	}
	router := e.router()
	if router == nil {
		return core.Evidence{}, fmt.Errorf("model router not configured")
	}
	prop, chatRes, err := router.ProposeFix(ctx, t.Model, t.Prompt, sb.String())
	if err != nil {
		if budgeted {
			_ = e.Store.ReconcileBudget(projectID, reserved, 0)
		}
		return core.Evidence{}, fmt.Errorf("fix proposal failed: %w", err)
	}
	autofixSpend := chatRes.Cost
	if !chatRes.UsageReported {
		autofixSpend = e.estimateModelCost(t.Model, t.Prompt)
	}
	if budgeted {
		_ = e.Store.ReconcileBudget(projectID, reserved, autofixSpend)
	} else {
		_ = e.Store.RecordProjectSpend(projectID, autofixSpend)
	}
	edits := make([]fixer.Edit, 0, len(prop.Edits))
	for _, ed := range prop.Edits {
		edits = append(edits, fixer.Edit{Path: ed.Path, Content: ed.Content})
	}
	if len(edits) == 0 {
		return core.Evidence{}, fmt.Errorf("model proposed no edits")
	}
	revert, changed, aerr := fixer.Apply(ws, edits, fixer.DefaultLimits())
	if aerr != nil {
		return core.Evidence{}, fmt.Errorf("fix edits rejected: %w", aerr)
	}
	// Verification runs in the project workspace (not the per-task dir) because
	// autofix edits real project files there.
	vres := runner.Run(ctx, harness.Package{
		ID: t.ID + "-autofix-verify", Command: verifyCmd, Workspace: ws,
		TimeoutSeconds: t.TimeoutSeconds,
	})
	if vres.ExitCode != 0 {
		if rerr := revert(); rerr != nil {
			return core.Evidence{}, fmt.Errorf("verification failed and revert failed: %v (verify: %s)", rerr, vres.Output)
		}
		return core.Evidence{}, fmt.Errorf("verification failed after fix; edits reverted: %s", tail(vres.Output, 800))
	}
	ev := core.Evidence{
		ID: core.ID("ev"), ProjectID: projectID, TaskID: t.ID,
		Claim:  "Model-proposed fix applied and workspace verification passed",
		Source: "autofix:" + t.Model + " edits=" + strings.Join(changed, ","),
		Level:  "E2", Outcome: "PASS", Classification: "VERIFIED",
		Output:      prop.Rationale + "\n--- verify ---\n" + vres.Output,
		Environment: runtime.GOOS + "/" + runtime.GOARCH,
		Limitations: "model output validated (workspace paths, text, size) and verified by the task verify command; not reviewed by a human",
		CostUSD:     chatRes.Cost, At: time.Now().UTC(),
	}
	return ev, nil
}

func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}

// AutoPromoteProblems converts open inspection-origin problems without a task
// into READY autofix tasks when the project has a workspace and a model. The
// generated task is verified by an allow-listed workspace verification command.
func (e Engine) AutoPromoteProblems(projectID string) ([]string, error) {
	st, _, err := e.Store.Load()
	if err != nil {
		return nil, err
	}
	p, ok := st.Projects[projectID]
	if !ok {
		return nil, fmt.Errorf("project %s not found", projectID)
	}
	if strings.TrimSpace(p.Workspace) == "" || strings.TrimSpace(p.Model) == "" {
		return nil, nil
	}
	if mode := core.EffectiveMode(p); mode != "AUTONOMOUS_EXECUTION" && mode != "MAINTENANCE" {
		return nil, nil
	}
	if e.Router == nil {
		return nil, nil
	}
	problems, err := e.Store.ListProblems(projectID, "", "")
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, pr := range problems {
		if pr.TaskID != "" || pr.Origin != "inspection" {
			continue
		}
		if pr.Status == core.ProblemVerified || pr.Status == core.ProblemResolved ||
			pr.Status == core.ProblemRejected || pr.Status == core.ProblemWontFix ||
			pr.Status == core.ProblemBlocked || pr.Status == core.ProblemDeferred {
			continue
		}
		// Only autonomous fixes for evidence-backed defects: a LOW-severity
		// TODO/technical-debt marker is not worth an automatic source edit.
		if pr.Category != "defect" && !strings.EqualFold(pr.Severity, "HIGH") && !strings.EqualFold(pr.Severity, "CRITICAL") {
			continue
		}
		verify := autofixVerifyArgv(p.Workspace)
		if len(verify) == 0 {
			continue
		}
		task, perr := e.Store.PromoteProblem(pr.ID, core.Task{
			Mode: "autofix", Model: p.Model, Workspace: p.Workspace,
			Prompt: fmt.Sprintf("Fix this problem:\nTitle: %s\nDescription: %s\nRoot cause: %s\nAcceptance: %s", pr.Title, pr.Description, pr.RootCause, pr.Acceptance),
			Verify: verify, Risk: pr.Risk, TimeoutSeconds: 600,
		}, e.CircularRoot(), true)
		if perr != nil {
			continue
		}
		ids = append(ids, task.ID)
	}
	return ids, nil
}

func autofixVerifyArgv(ws string) []string {
	rep, err := inspection.Inspect(ws, inspection.DefaultLimits())
	if err != nil || len(rep.VerificationCommands) == 0 {
		return nil
	}
	switch rep.VerificationCommands[0] {
	case "go test ./...":
		return []string{"go", "test", "./..."}
	case "go build ./...":
		return []string{"go", "build", "./..."}
	case "make test":
		return []string{"make", "test"}
	}
	return nil
}
