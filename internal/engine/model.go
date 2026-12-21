package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"praxion/internal/core"
	"praxion/internal/models"
	"praxion/internal/skills"
)

// runModelTask executes a mode=model task through the independent Model Router.
// Model output is E5 evidence (report from another system), never a verified
// claim: completion is VERIFIED only if a verify command independently passes.
func (e Engine) runModelTask(ctx context.Context, t core.Task, projectID string) (core.Evidence, error) {
	if e.Router == nil {
		return core.Evidence{}, fmt.Errorf("model router not configured (provide .praxion/models.json)")
	}
	if e.Cfg.MaxCostUSD > 0 {
		if _, spent, _, err := e.Store.ProjectBudget(projectID); err != nil {
			return core.Evidence{}, err
		} else if spent >= e.Cfg.MaxCostUSD {
			return core.Evidence{}, models.BudgetFailure(fmt.Sprintf("BLOCKED_BY_BUDGET: project cost limit $%.4f reached", e.Cfg.MaxCostUSD))
		}
	}
	// Project-level budget: reserve an estimate atomically before spending so
	// concurrent workers cannot overspend the same project budget. The
	// reservation is reconciled with provider-reported actual cost afterwards.
	var reserved float64
	budgeted := false
	if p, _, _ := e.projectBudget(projectID); p > 0 {
		est := e.estimateModelCost(t.Model, t.Prompt)
		if err := e.Store.ReserveBudget(projectID, est); err != nil {
			return core.Evidence{}, err
		}
		reserved = est
		budgeted = true
	}
	reconcile := func(actual float64) {
		if budgeted {
			_ = e.Store.ReconcileBudget(projectID, reserved, actual)
		} else if actual > 0 {
			// no project budget: still record actual spend in the ledger
			_ = e.Store.RecordProjectSpend(projectID, actual)
		}
	}
	released := false
	defer func() {
		if budgeted && !released {
			_ = e.Store.ReconcileBudget(projectID, reserved, 0)
		}
	}()
	if err := os.MkdirAll(t.Workspace, 0o755); err != nil {
		return core.Evidence{}, err
	}
	prompt := t.Prompt
	if needsContinuationPrompt(t) {
		// Recovery from context/output exhaustion rebuilds a bounded prompt
		// from the persisted continuation package instead of resending the
		// oversized original prompt.
		prompt = continuationPrompt(t, 12000)
	}
	injectedSkills := []string{}
	if len(t.SkillNames) > 0 {
		var sb strings.Builder
		for _, name := range t.SkillNames {
			sk, err := skills.Find(name, e.SkillRoots...)
			if err != nil {
				return core.Evidence{}, fmt.Errorf("skill provisioning failed: %w", err)
			}
			injectedSkills = append(injectedSkills, sk.Name)
			sb.WriteString("# Skill: " + sk.Name + "\n\n" + sk.Body + "\n\n")
		}
		sb.WriteString("# Task\n\n" + prompt)
		prompt = sb.String()
	}
	res, usedModel, fallbackNote, err := e.chatWithFallback(ctx, t, prompt)
	if err != nil {
		return core.Evidence{}, err
	}
	reconcile(res.Cost)
	released = true
	rel := t.OutputPath
	if rel == "" {
		rel = "output.md"
	}
	rel = filepath.Clean(rel)
	if filepath.IsAbs(rel) || strings.HasPrefix(rel, "..") {
		return core.Evidence{}, fmt.Errorf("output_path must stay inside the task workspace: %q", t.OutputPath)
	}
	outFile := filepath.Join(t.Workspace, rel)
	if err := os.MkdirAll(filepath.Dir(outFile), 0o755); err != nil {
		return core.Evidence{}, err
	}
	if err := os.WriteFile(outFile, []byte(res.Content), 0o644); err != nil {
		return core.Evidence{}, err
	}
	return core.Evidence{
		ID: core.ID("ev"), ProjectID: projectID, TaskID: t.ID,
		Claim:       "Model produced a response saved to " + rel,
		Source:      "model:" + usedModel + " -> " + outFile,
		Level:       "E5",
		Outcome:     "PASS",
		Output:      res.Content,
		ExitCode:    0,
		Environment: fmt.Sprintf("model=%s latency_ms=%d", usedModel, res.LatencyMillis),
		Limitations: fmt.Sprintf("model-generated content (E5) — not independently verified unless a verify command passes; model_requested=%s model_used=%s tokens=%d%s%s",
			t.Model, usedModel, res.PromptTokens+res.CompletionTokens, skillNote(injectedSkills), fallbackNote),
		CostUSD: res.Cost,
		Tokens:  res.PromptTokens + res.CompletionTokens,
		At:      time.Now().UTC(),
	}, nil
}

func skillNote(names []string) string {
	if len(names) == 0 {
		return ""
	}
	return "; skills injected verbatim into prompt: " + strings.Join(names, ",") + " (instruction delivery, not deterministic enforcement)"
}

// projectBudget returns the project's configured budget.
func (e Engine) projectBudget(projectID string) (budget, spent, reserved float64) {
	b, s, r, err := e.Store.ProjectBudget(projectID)
	if err != nil {
		return 0, 0, 0
	}
	return b, s, r
}

// estimateModelCost prices a worst-case call from the model profile: prompt
// tokens approximated from characters (4 chars/token) plus the model's maximum
// output. It is a reservation estimate, not a measurement; actual cost comes
// from provider-reported usage and is reconciled afterwards.
func (e Engine) estimateModelCost(modelName, prompt string) float64 {
	if e.Router == nil {
		return 0
	}
	profile, _, err := e.Router.Find(modelName)
	if err != nil {
		return 0
	}
	inTokens := float64(len(prompt)) / 4
	outTokens := float64(profile.MaxOutput)
	if outTokens <= 0 {
		outTokens = 1024
	}
	return inTokens/1000*profile.CostPer1KIn + outTokens/1000*profile.CostPer1KOut
}

// fallbackEligible reports whether a classified provider failure permits
// switching to an authorized compatible alternative model/provider. Request
// and policy errors are never routed around, and context/output exhaustion
// needs continuation rather than another model.
func fallbackEligible(kind models.FailureKind) bool {
	switch kind {
	case models.KindRateLimited, models.KindServerError, models.KindProviderUnavail,
		models.KindConnection, models.KindTimeout, models.KindNoChoices,
		models.KindAuth, models.KindCredentialMissing, models.KindMalformed,
		models.KindUnknownModel:
		return true
	}
	return false
}

// chatWithFallback calls the requested model through the persistent-breaker
// router and, when the failure class permits and FallbackEnabled is set,
// selects a capability-compatible, authorized alternative. Provider and model
// transitions are returned as a bounded note for evidence (no secrets).
func (e Engine) chatWithFallback(ctx context.Context, t core.Task, prompt string) (models.ChatResult, string, string, error) {
	router := e.router()
	if router == nil {
		return models.ChatResult{}, t.Model, "", fmt.Errorf("model router not configured (provide .praxion/models.json)")
	}
	res, err := router.Chat(ctx, t.Model, []models.Message{{Role: "user", Content: prompt}}, 0)
	if err == nil {
		return res, t.Model, "", nil
	}
	f := models.AsFailure(err)
	if f == nil {
		return res, t.Model, "", fmt.Errorf("model call failed: %w", err)
	}
	if !e.Cfg.FallbackEnabled {
		return res, t.Model, "", fmt.Errorf("model call failed (fallback disabled): %w", err)
	}
	if !fallbackEligible(f.Kind) {
		return res, t.Model, "", fmt.Errorf("model call failed (failure class %s not eligible for fallback): %w", f.Kind, err)
	}
	allowed := func(provider string) bool {
		if len(e.Cfg.FallbackProviders) == 0 {
			return true
		}
		for _, p := range e.Cfg.FallbackProviders {
			if p == provider {
				return true
			}
		}
		return false
	}
	alternatives := router.Compatible(t.Model, allowed)
	if len(alternatives) == 0 {
		return res, t.Model, "", fmt.Errorf("model call failed: no authorized compatible fallback available (%w)", err)
	}
	var lastErr error
	for _, alt := range alternatives {
		res, altErr := router.Chat(ctx, alt.Name, []models.Message{{Role: "user", Content: prompt}}, 0)
		if altErr == nil {
			note := fmt.Sprintf("; fallback: original=%s reason=%s replacement=%s provider=%s provider_authorized=%v",
				t.Model, f.Kind, alt.Name, alt.Provider, allowed(alt.Provider))
			return res, alt.Name, note, nil
		}
		lastErr = altErr
	}
	return models.ChatResult{}, t.Model, "", fmt.Errorf("model call failed and all compatible fallbacks failed: original=%v last=%w", err, lastErr)
}
