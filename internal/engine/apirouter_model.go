package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"praxion/internal/apirouter"
	"praxion/internal/core"
	"praxion/internal/models"
	"praxion/internal/skills"
)

// runModelTaskViaAPIRouter executes a model task by selecting a concrete API
// endpoint through the API-centric router, honoring free/paid authorization,
// dual-scope experience, and budget bounds.
func (e Engine) runModelTaskViaAPIRouter(ctx context.Context, t core.Task, projectID, execID string) (core.Evidence, error) {
	router := e.APIRouter
	if err := os.MkdirAll(t.Workspace, 0o755); err != nil {
		return core.Evidence{}, err
	}
	prompt := t.Prompt
	if needsContinuationPrompt(t) {
		prompt = continuationPrompt(t, 12000)
	}
	stable := []models.PromptComponent{{ID: "instructions:harness", Content: "Follow the task instructions. Report uncertainty honestly; never invent verification results."}}
	for _, name := range t.SkillNames {
		sk, err := skills.Find(name, e.SkillRoots...)
		if err != nil {
			return core.Evidence{}, fmt.Errorf("skill provisioning failed: %w", err)
		}
		stable = append(stable, models.PromptComponent{ID: "skill:" + sk.Name, Content: "# Skill: " + sk.Name + "\n\n" + sk.Body})
	}
	plan := models.CompilePrompt(stable, "# Task\n\n"+prompt)
	messages := promptMessages(plan)

	estTokens := t.ExpectedTokens
	if estTokens <= 0 {
		estTokens = (len(plan.Full)/4 + 512) * 2
		if estTokens < 1024 {
			estTokens = 1024
		}
	}
	req := apirouter.TaskRequirement{
		TaskID: t.ID, Capabilities: t.Capabilities, Category: t.Category,
		MinContext: len(plan.Full)/4 + 512, MaxCostUSD: t.MaxCostUSD, EstimateTokens: estTokens,
	}
	var exclude []string
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		req.Exclude = exclude
		dec, endpointID, err := router.Select(projectID, req)
		if err != nil {
			return core.Evidence{}, err
		}
		// Persist every routing decision (selected, rejected or unroutable) for
		// auditability. Payload contains only candidate IDs, scores, stats and
		// reasons — no prompts or credentials. An audit persistence failure
		// must not silently allow an unrecorded dispatch.
		if derr := router.RecordDecision(projectID, t.ID, dec); derr != nil {
			return core.Evidence{}, fmt.Errorf("routing decision audit failed: %w", derr)
		}
		if !dec.Routed {
			if lastErr != nil {
				return core.Evidence{}, lastErr
			}
			return core.Evidence{}, fmt.Errorf("api router: %s", dec.Reason)
		}
		ep, _ := router.Cfg.EndpointByID(endpointID)
		// Paid endpoint: atomically validate authorization and reserve the
		// conservative estimate BEFORE dispatch. Reservation persistence
		// failure aborts the dispatch (nothing is sent without an accounting
		// record). Each attempt gets a unique reservation identity.
		paid := strings.EqualFold(ep.Billing, apirouter.BillingPaid)
		estTokens := req.EstimateTokens
		if estTokens <= 0 {
			estTokens = 1024
		}
		estIn := estTokens / 2
		estOut := estTokens - estIn
		if ep.MaxOutput > 0 && estOut > ep.MaxOutput {
			estOut = ep.MaxOutput
		}
		estCost := endpointEstimate(ep, estTokens)
		var reservation apirouter.Reservation
		if paid {
			r, rerr := router.PaidAuth.ReserveAttempt(projectID, t.ID, execID, endpointID, attempt, estIn, estOut, estCost)
			if rerr != nil {
				exclude = append(exclude, endpointID)
				lastErr = fmt.Errorf("paid endpoint %s: %w", endpointID, rerr)
				continue
			}
			reservation = r
			_ = router.PaidAuth.SetReservationEndpointInfo(r.ID, ep.Model, ep.Provider)
		}
		// Reserve project budget estimate atomically when project budget is set.
		var reserved float64
		budgeted := false
		if b, _, _ := e.projectBudget(projectID); b > 0 {
			if err := e.Store.ReserveBudget(projectID, estCost); err != nil {
				if paid {
					// Nothing was dispatched: release the paid reservation so
					// a budget rejection does not leak estimate consumption.
					_ = router.PaidAuth.FinalizeReservation(reservation.ID, apirouter.FinalizeOutcome{
						PreDispatchError: true, Note: "project budget reservation refused: " + err.Error(),
					})
				}
				exclude = append(exclude, endpointID)
				lastErr = models.BudgetFailure(err.Error())
				continue
			}
			reserved = estCost
			budgeted = true
		}
		if paid {
			if derr := router.PaidAuth.MarkReservationDispatched(reservation.ID); derr != nil {
				_ = router.PaidAuth.FinalizeReservation(reservation.ID, apirouter.FinalizeOutcome{
					PreDispatchError: true, Note: "reservation dispatch marker failed: " + derr.Error(),
				})
				if budgeted {
					_ = e.Store.ReconcileBudget(projectID, reserved, 0)
				}
				exclude = append(exclude, endpointID)
				lastErr = fmt.Errorf("paid endpoint %s: reservation dispatch marker failed: %w", endpointID, derr)
				continue
			}
		}
		start := time.Now()
		res, callErr := router.ChatEndpoint(ctx, endpointID, e.Router, messages, 0)
		latency := time.Since(start)
		obs := apirouter.Observation{
			ProjectID: projectID, TaskID: t.ID, ExecutionID: execID, EndpointID: endpointID,
			Provider: ep.Provider, Model: ep.Model, ModelVersion: ep.ModelVersion,
			Category: t.Category, HTTPReported: true, ObservedAt: time.Now().UTC(),
		}
		if callErr != nil {
			obs.HTTPOK = false
			if f := models.AsFailure(callErr); f != nil {
				obs.FailureKind = string(f.Kind)
			}
			obs.LatencyMS, obs.LatencyReported = latency.Milliseconds(), true
			_ = router.RecordExecution(projectID, obs)
			// Only failures that conclusively prove the request never left the
			// process release the reservation. Credential lookup and local
			// context-window validation happen before any HTTP call; every
			// other failure (timeout, connection drop, HTTP status, malformed
			// body, cancellation) may have been billed and is conservatively
			// retained in both the reservation and the project budget ledger.
			preDispatch := false
			if f := models.AsFailure(callErr); f != nil &&
				(f.Kind == models.KindCredentialMissing || f.Kind == models.KindContextExhausted) {
				preDispatch = true
			}
			failSpend := endpointEstimate(ep, req.EstimateTokens)
			if preDispatch {
				failSpend = 0
			}
			if budgeted {
				_ = e.Store.ReconcileBudget(projectID, reserved, failSpend)
			} else if failSpend > 0 {
				_ = e.Store.RecordProjectSpend(projectID, failSpend)
			}
			if paid {
				_ = router.PaidAuth.FinalizeReservation(reservation.ID, apirouter.FinalizeOutcome{
					Success: false, PreDispatchError: preDispatch,
					Note: "paid attempt failed: " + callErr.Error(),
				})
			}
			lastErr = callErr
			// Retain output/evidence only on success; switch endpoint for
			// provider/availability failures, bounded.
			if f := models.AsFailure(callErr); f != nil && f.Retryable {
				exclude = append(exclude, endpointID)
				continue
			}
			return core.Evidence{}, callErr
		}
		obs.HTTPOK = true
		// Model identity: if the provider reports a concrete returned model
		// different from the configured model name, record it as the observed
		// revision rather than attributing it to the unchanged historical
		// identity. Unknown stays unknown (never invented).
		observedVersion := ep.ModelVersion
		if res.ResponseModel != "" {
			if res.ResponseModel != ep.Model {
				observedVersion = res.ResponseModel
			} else if observedVersion == "" {
				observedVersion = "unknown"
			}
		} else if observedVersion == "" {
			observedVersion = "unknown"
		}
		obs.ModelVersion = observedVersion
		obs.LatencyMS, obs.LatencyReported = res.LatencyMillis, true
		obs.PromptTokens, obs.CompletionTokens = res.PromptTokens, res.CompletionTokens
		// Usage/cost are recorded as measured only when the provider reported
		// them; an absent usage block is never treated as a measured zero.
		obs.CostUSD, obs.CostReported = res.Cost, res.UsageReported
		obs.EvidenceID = execID
		_ = router.RecordExecution(projectID, obs)
		// Project budget actual cost: provider-reported cost when available;
		// conservative estimate when the provider omitted usage, so an
		// unreported call cannot silently look free in the spent ledger.
		actualSpend := res.Cost
		if !res.UsageReported {
			actualSpend = endpointEstimate(ep, req.EstimateTokens)
		}
		if budgeted {
			_ = e.Store.ReconcileBudget(projectID, reserved, actualSpend)
		} else if actualSpend > 0 {
			_ = e.Store.RecordProjectSpend(projectID, actualSpend)
		}
		var reconcileNote string
		if paid {
			// Reconcile the reservation exactly once: reported usage releases
			// the estimate and charges the measured values; unknown usage
			// retains the conservative estimate as SUCCEEDED_USAGE_UNKNOWN
			// (never fabricated as measured zero).
			if ferr := router.PaidAuth.FinalizeReservation(reservation.ID, apirouter.FinalizeOutcome{
				Success: true, UsageReported: res.UsageReported,
				ReportedIn: res.PromptTokens, ReportedOut: res.CompletionTokens, ReportedCostUSD: res.Cost,
			}); ferr != nil {
				// The provider call already succeeded: do not repeat it. The
				// reservation stays conservatively consumed and the evidence
				// records that reconciliation failed.
				reconcileNote = "; WARNING reconciliation_failed=" + ferr.Error()
			}
		}
		rel := t.OutputPath
		if rel == "" {
			rel = "output.md"
		}
		rel = filepath.Clean(rel)
		if filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return core.Evidence{}, fmt.Errorf("output_path must stay inside the task workspace: %q", t.OutputPath)
		}
		outFile := filepath.Join(t.Workspace, rel)
		if err := os.MkdirAll(filepath.Dir(outFile), 0o755); err != nil {
			return core.Evidence{}, err
		}
		if err := ensureInsideWorkspace(t.Workspace, filepath.Dir(outFile)); err != nil {
			return core.Evidence{}, fmt.Errorf("output_path must stay inside the task workspace: %q", t.OutputPath)
		}
		if err := os.WriteFile(outFile, []byte(res.Content), 0o644); err != nil {
			return core.Evidence{}, err
		}
		costEnv := "cost_usd=unknown"
		if res.UsageReported {
			costEnv = fmt.Sprintf("cost_usd=%.6f", res.Cost)
		} else {
			costEnv = "cost_usd=unknown (provider did not report usage)"
		}
		return core.Evidence{
			ID: core.ID("ev"), ProjectID: projectID, TaskID: t.ID,
			Claim:          "Model produced a response saved to " + rel,
			Source:         "apirouter:" + endpointID + " model:" + ep.Model + " -> " + outFile,
			Level:          "E5",
			Outcome:        "PASS",
			Classification: "INFERRED",
			Output:         res.Content,
			ExitCode:       0,
			Environment:    fmt.Sprintf("endpoint=%s model=%s latency_ms=%d %s estimated_cost_usd=%.6f billing=%s", endpointID, ep.Model, res.LatencyMillis, costEnv, endpointEstimate(ep, req.EstimateTokens), strings.ToUpper(ep.Billing)),
			Limitations: fmt.Sprintf("model-generated content (E5) — not independently verified unless a verify command passes; endpoint=%s model=%s tokens=%d%s%s%s",
				endpointID, ep.Model, res.PromptTokens+res.CompletionTokens, cacheNote(res, plan), selectedNote(dec), reconcileNote),
			CostUSD: res.Cost,
			Tokens:  res.PromptTokens + res.CompletionTokens,
			At:      time.Now().UTC(),
		}, nil
	}
	if lastErr != nil {
		return core.Evidence{}, lastErr
	}
	return core.Evidence{}, fmt.Errorf("api router: no endpoint could be used")
}

func endpointEstimate(ep apirouter.Endpoint, tokens int) float64 {
	in := float64(tokens) / 2
	out := float64(tokens) / 2
	if ep.MaxOutput > 0 && out > float64(ep.MaxOutput) {
		out = float64(ep.MaxOutput)
	}
	return in/1000*ep.CostPer1KIn + out/1000*ep.CostPer1KOut
}

func selectedNote(dec apirouter.Decision) string {
	scope := dec.Scope
	if scope == "" {
		scope = "unknown"
	}
	return fmt.Sprintf("; routing_scope=%s routing_decision=%s", scope, dec.Reason)
}
