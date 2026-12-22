// Package engine implements the Circular execution core.
package engine

import (
	"context"
	"fmt"
	"strings"
	"time"

	"praxion/internal/circular"
	"praxion/internal/core"
	"praxion/internal/discovery"
	"praxion/internal/inspection"
	"praxion/internal/models"
)

// DiscoverAndPersist runs model-driven discovery and persists results.
func (e Engine) DiscoverAndPersist(ctx context.Context, projectID, modelName string) ([]discovery.DiscoveryItem, models.ChatResult, error) {
	st, _, err := e.Store.Load()
	if err != nil {
		return nil, models.ChatResult{}, err
	}
	proj, ok := st.Projects[projectID]
	if !ok {
		return nil, models.ChatResult{}, fmt.Errorf("project %s not found", projectID)
	}
	if !modeAllowsWork(core.EffectiveMode(proj)) {
		return nil, models.ChatResult{}, fmt.Errorf("project mode %s does not permit discovery", core.EffectiveMode(proj))
	}

	if err := e.checkModelBudget(projectID); err != nil {
		return nil, models.ChatResult{}, err
	}

	// Build project context for the model
	projectContext := e.buildProjectContext(st, projectID)

	// Collect observations from current state and from the actual workspace
	// (bounded: file inventory, build/test files, TODO/FIXME markers, findings).
	observations := e.collectObservations(st, projectID)
	if ws := strings.TrimSpace(st.Projects[projectID].Workspace); ws != "" {
		if rep, ierr := inspection.Inspect(ws, inspection.DefaultLimits()); ierr == nil {
			observations += "\nWorkspace inspection observations:\n" + rep.Observations()
		} else {
			observations += "\nWorkspace inspection unavailable: " + ierr.Error()
		}
	}

	// Use the persistent-breaker router so provider failures are recorded in
	// the shared circuit state, like model execution and fallback.
	router := e.router()
	if router == nil {
		return nil, models.ChatResult{}, fmt.Errorf("model router not configured (provide .praxion/models.json)")
	}
	items, chatRes, err := router.DiscoverWork(ctx, modelName, projectContext, observations)
	if err != nil {
		return nil, models.ChatResult{}, err
	}
	spend := chatRes.Cost
	if !chatRes.UsageReported {
		spend = e.estimateModelCost(modelName, projectContext+observations+projectContext)
	}
	_ = e.Store.RecordProjectSpend(projectID, spend)
	valid := make([]discovery.DiscoveryItem, 0, len(items))
	for _, item := range items {
		item.ProjectID = projectID
		if perr := discovery.ValidateDiscoveryItem(item); perr != nil {
			continue
		}
		valid = append(valid, item)
	}
	items = valid

	// Reconcile with existing tasks and backlog
	existingTasks := e.getSimpleTasks(st, projectID)
	existingBacklog := e.getSimpleBacklog(st, projectID)
	result := discovery.Reconcile(items, existingTasks, existingBacklog)

	// Record provider usage on the discovery items so cost is attributed and
	// persisted with the items.
	for i := range items {
		items[i].ModelCostUSD = chatRes.Cost
		items[i].ModelTokens = chatRes.PromptTokens + chatRes.CompletionTokens
	}

	// Persist all discovery items
	if len(items) > 0 {
		if err := e.Store.SaveDiscoveryItems(items); err != nil {
			return nil, models.ChatResult{}, fmt.Errorf("save discovery items: %w", err)
		}
	}

	// Convert accepted items to backlog and mirror them as persistent problem
	// records (model proposals are not verified facts: origin=discovery).
	for _, item := range result.Accepted {
		backlogItem := item.ToBacklogItem(100) // default priority, will be updated by prioritization
		now := time.Now().UTC()
		backlogItem.LastDiscoveryAt = &now
		backlogItem.DiscoveryTTL = "24h"
		backlogItem.ModelCostUSD = item.ModelCostUSD
		backlogItem.ModelTokens = item.ModelTokens
		if pr, perr := e.Store.CreateProblem(core.Problem{
			ProjectID:    projectID,
			Title:        item.Title,
			Description:  item.Description,
			Category:     item.Category,
			Origin:       "discovery",
			Severity:     severityFromImpact(item.Impact),
			Priority:     100,
			Risk:         discovery.RiskClass(item.Risk),
			Acceptance:   strings.Join(item.AcceptanceCriteria, "; "),
			EvidenceRefs: item.EvidenceRefs,
		}); perr == nil {
			backlogItem.ProblemID = pr.ID
		}
		if err := e.Store.SaveBacklogItems([]discovery.BacklogItem{backlogItem}); err != nil {
			return nil, models.ChatResult{}, fmt.Errorf("save backlog item: %w", err)
		}
		result.NewBacklog = append(result.NewBacklog, backlogItem)
	}

	// Update circular context with discovery summary
	e.updateCircularDiscovery(projectID, result)

	return items, chatRes, nil
}

// PrioritizeBacklog asks the model to prioritize backlog items.
func (e Engine) PrioritizeBacklog(ctx context.Context, projectID, modelName string) ([]discovery.PrioritizationResult, models.ChatResult, error) {
	st, _, err := e.Store.Load()
	if err != nil {
		return nil, models.ChatResult{}, err
	}
	p, ok := st.Projects[projectID]
	if !ok {
		return nil, models.ChatResult{}, fmt.Errorf("project %s not found", projectID)
	}
	if !modeAllowsWork(core.EffectiveMode(p)) {
		return nil, models.ChatResult{}, fmt.Errorf("project mode %s does not permit prioritization", core.EffectiveMode(p))
	}

	backlogItems, err := e.Store.GetBacklogItems(projectID, []string{discovery.BacklogStateBacklog, discovery.BacklogStateReady})
	if err != nil {
		return nil, models.ChatResult{}, err
	}

	if len(backlogItems) == 0 {
		return nil, models.ChatResult{}, nil
	}

	if err := e.checkModelBudget(projectID); err != nil {
		return nil, models.ChatResult{}, err
	}

	// Convert to discovery items for prioritization
	var discItems []discovery.DiscoveryItem
	for _, b := range backlogItems {
		discItems = append(discItems, discovery.DiscoveryItem{
			ID:          b.ID,
			Title:       b.Title,
			Description: b.Description,
			Category:    b.Category,
			Impact:      "MEDIUM", // default
			Risk:        b.Risk,
		})
	}

	// Collect constraints from project
	constraints := e.collectConstraints(st, projectID)

	router := e.router()
	if router == nil {
		return nil, models.ChatResult{}, fmt.Errorf("model router not configured (provide .praxion/models.json)")
	}
	results, chatRes, err := router.PrioritizeItems(ctx, modelName, discItems, p.Objective, constraints)
	if err != nil {
		return nil, models.ChatResult{}, err
	}
	spend := chatRes.Cost
	if !chatRes.UsageReported {
		spend = e.estimateModelCost(modelName, p.Objective+strings.Join(constraints, " "))
	}
	_ = e.Store.RecordProjectSpend(projectID, spend)

	// Apply priorities to backlog items. Model output is untrusted: priorities
	// are clamped to the valid 1..1000 range and results naming unknown items
	// are ignored instead of aborting or corrupting the backlog.
	byID := map[string]int{}
	for i := range backlogItems {
		byID[backlogItems[i].ID] = i
		if backlogItems[i].DiscoveryItemID != "" {
			byID[backlogItems[i].DiscoveryItemID] = i
		}
	}
	for _, r := range results {
		idx, ok := byID[r.ItemID]
		if !ok {
			continue
		}
		prio := r.Priority
		if prio < 1 {
			prio = 1
		}
		if prio > 1000 {
			prio = 1000
		}
		backlogItems[idx].Priority = prio
		if err := e.Store.UpdateBacklogItem(&backlogItems[idx]); err != nil {
			return nil, models.ChatResult{}, fmt.Errorf("update backlog priority: %w", err)
		}
	}

	discovery.SortByPriority(backlogItems)

	return results, chatRes, nil
}

// DecomposeBacklogItem decomposes a complex backlog item into subprojects.
func (e Engine) DecomposeBacklogItem(ctx context.Context, projectID, modelName, backlogItemID string) (discovery.DecompositionRecommendation, models.ChatResult, error) {
	st, _, err := e.Store.Load()
	if err != nil {
		return discovery.DecompositionRecommendation{}, models.ChatResult{}, err
	}

	backlogItem, err := e.Store.GetBacklogItem(backlogItemID)
	if err != nil {
		return discovery.DecompositionRecommendation{}, models.ChatResult{}, err
	}
	if backlogItem.ProjectID != projectID {
		return discovery.DecompositionRecommendation{}, models.ChatResult{}, fmt.Errorf("backlog item %s does not belong to project %s", backlogItemID, projectID)
	}
	if proj, ok := st.Projects[projectID]; ok && !modeAllowsWork(core.EffectiveMode(proj)) {
		return discovery.DecompositionRecommendation{}, models.ChatResult{}, fmt.Errorf("project mode %s does not permit decomposition", core.EffectiveMode(proj))
	}

	// Find the original discovery item for context
	var discItem discovery.DiscoveryItem
	if backlogItem.DiscoveryItemID != "" {
		discItems, _ := e.Store.GetDiscoveryItems(projectID)
		for _, d := range discItems {
			if d.ID == backlogItem.DiscoveryItemID {
				discItem = d
				break
			}
		}
	}
	if discItem.ID == "" {
		// Create minimal discovery item from backlog
		discItem = discovery.DiscoveryItem{
			ID:          backlogItem.ID,
			Title:       backlogItem.Title,
			Description: backlogItem.Description,
			Category:    backlogItem.Category,
			Impact:      "HIGH",
			Risk:        backlogItem.Risk,
		}
	}

	if err := e.checkModelBudget(projectID); err != nil {
		return discovery.DecompositionRecommendation{}, models.ChatResult{}, err
	}
	projectContext := e.buildProjectContext(st, projectID)
	router := e.router()
	if router == nil {
		return discovery.DecompositionRecommendation{}, models.ChatResult{}, fmt.Errorf("model router not configured (provide .praxion/models.json)")
	}
	rec, chatRes, err := router.DecomposeWork(ctx, modelName, discItem, projectContext)
	if err != nil {
		return discovery.DecompositionRecommendation{}, models.ChatResult{}, err
	}
	spend := chatRes.Cost
	if !chatRes.UsageReported {
		spend = e.estimateModelCost(modelName, projectContext+discItem.Title+discItem.Description)
	}
	_ = e.Store.RecordProjectSpend(projectID, spend)

	// Validate the model recommendation before it can become authoritative
	// state: dependencies must reference proposed subprojects, no duplicates,
	// no cycles. Invalid output is rejected without persisting anything.
	if err := validateRecommendation(rec); err != nil {
		return rec, models.ChatResult{}, fmt.Errorf("invalid decomposition recommendation: %w", err)
	}

	// Create all subprojects and their dependency graph atomically in one
	// journaled transaction (no partial writes on failure).
	idByName := map[string]string{}
	subprojects := make([]core.Subproject, 0, len(rec.Subprojects))
	seen := map[string]bool{}
	for _, sp := range rec.Subprojects {
		name := strings.TrimSpace(sp.Name)
		if name == "" {
			return rec, models.ChatResult{}, fmt.Errorf("invalid decomposition recommendation: subproject name is required")
		}
		key := strings.ToLower(name)
		if seen[key] {
			return rec, models.ChatResult{}, fmt.Errorf("invalid decomposition recommendation: duplicate subproject %q", name)
		}
		seen[key] = true
		id := core.ID("sp")
		idByName[key] = id
		subprojects = append(subprojects, core.Subproject{
			ID: id, ProjectID: projectID, Name: name, Objective: sp.Objective, Scope: sp.Scope,
			Contract:    strings.Join(sp.Deliverables, "; "),
			Acceptance:  strings.Join(sp.Deliverables, "; "),
			Resources:   sp.Capabilities,
			Integration: "NOT_INTEGRATED",
		})
	}
	for i := range subprojects {
		for _, dep := range rec.Dependencies {
			from := strings.ToLower(strings.TrimSpace(dep.From))
			to := strings.ToLower(strings.TrimSpace(dep.To))
			if from == strings.ToLower(subprojects[i].Name) {
				if id, ok := idByName[to]; ok {
					subprojects[i].Dependencies = append(subprojects[i].Dependencies, id)
				}
			}
		}
	}
	if len(subprojects) > 12 {
		return rec, chatRes, fmt.Errorf("invalid decomposition recommendation: %d subprojects exceeds bound 12", len(subprojects))
	}
	if err := e.Store.Update("SubprojectCreated", func(st *core.State) error {
		for _, sp := range subprojects {
			st.Subprojects[sp.ID] = sp
		}
		return core.Validate(*st)
	}); err != nil {
		return rec, chatRes, fmt.Errorf("create subprojects: %w", err)
	}

	return rec, chatRes, nil
}

// validateRecommendation rejects malformed model decomposition output: empty
// names, duplicate names, dependencies referencing unknown subprojects, and
// dependency cycles. It also rejects self-dependencies.
func validateRecommendation(rec discovery.DecompositionRecommendation) error {
	names := map[string]bool{}
	for _, sp := range rec.Subprojects {
		n := strings.ToLower(strings.TrimSpace(sp.Name))
		if n == "" {
			return fmt.Errorf("subproject name is empty")
		}
		if names[n] {
			return fmt.Errorf("duplicate subproject %q", sp.Name)
		}
		names[n] = true
	}
	adj := map[string][]string{}
	for _, d := range rec.Dependencies {
		from := strings.ToLower(strings.TrimSpace(d.From))
		to := strings.ToLower(strings.TrimSpace(d.To))
		if !names[from] {
			return fmt.Errorf("dependency references unknown subproject %q", d.From)
		}
		if !names[to] {
			return fmt.Errorf("dependency references unknown subproject %q", d.To)
		}
		if from == to {
			return fmt.Errorf("subproject %q depends on itself", d.From)
		}
		adj[from] = append(adj[from], to)
	}
	// cycle detection (DFS colouring)
	state := map[string]int{} // 0 unvisited, 1 visiting, 2 done
	var visit func(string) error
	visit = func(n string) error {
		state[n] = 1
		for _, next := range adj[n] {
			if state[next] == 1 {
				return fmt.Errorf("dependency cycle involving %q and %q", n, next)
			}
			if state[next] == 0 {
				if err := visit(next); err != nil {
					return err
				}
			}
		}
		state[n] = 2
		return nil
	}
	for n := range names {
		if state[n] == 0 {
			if err := visit(n); err != nil {
				return err
			}
		}
	}
	return nil
}

// Worker management

// RegisterWorker registers a new worker profile.
func (e Engine) RegisterWorker(w *discovery.WorkerProfile) error {
	if w.ID == "" {
		w.ID = core.ID("wkr")
	}
	w.LastHeartbeat = time.Now().UTC()
	if w.Status == "" {
		w.Status = "AVAILABLE"
	}
	if w.MaxLoad == 0 {
		w.MaxLoad = 2
	}
	return e.Store.SaveWorkerProfile(w)
}

// GetAvailableWorkers returns workers that can accept more work.
func (e Engine) GetAvailableWorkers() ([]discovery.WorkerProfile, error) {
	workers, err := e.Store.ListWorkerProfiles()
	if err != nil {
		return nil, err
	}
	var available []discovery.WorkerProfile
	for _, w := range workers {
		if w.Status == "AVAILABLE" && w.CurrentLoad < w.MaxLoad {
			available = append(available, w)
		}
	}
	return available, nil
}

// AssignBacklogItem assigns a backlog item to a worker atomically (worker
// availability/capacity, worker slot, assignment record and backlog link in
// one journaled transaction).
func (e Engine) AssignBacklogItem(workerID, backlogItemID, subprojectID string) (*discovery.Assignment, error) {
	return e.Store.AssignBacklogToWorker(workerID, backlogItemID, subprojectID, e.workerStaleAfter())
}

// Heartbeat updates worker last heartbeat without clobbering load/status.
func (e Engine) Heartbeat(workerID string) error {
	return e.Store.TouchWorkerHeartbeat(workerID)
}

// CompleteAssignment marks an assignment completed atomically: assignment,
// worker slot release and linked backlog completion in one transaction.
func (e Engine) CompleteAssignment(assignmentID, evidenceID string) error {
	return e.Store.CompleteAssignmentAtomically(assignmentID, evidenceID)
}

// Helper methods

func (e Engine) buildProjectContext(st core.State, projectID string) string {
	p := st.Projects[projectID]
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Project: %s (%s)\n", p.Name, p.ID))
	sb.WriteString(fmt.Sprintf("Objective: %s\n", p.Objective))
	sb.WriteString(fmt.Sprintf("Domain: %s\n", p.Domain))
	sb.WriteString(fmt.Sprintf("Mode: %s\n", p.Mode))
	sb.WriteString(fmt.Sprintf("Development: %s\n", p.Development))
	sb.WriteString(fmt.Sprintf("Acceptance: %s\n", p.Acceptance))

	// Add subprojects
	for _, sp := range st.Subprojects {
		if sp.ProjectID == projectID {
			sb.WriteString(fmt.Sprintf("\nSubproject: %s\n", sp.Name))
			sb.WriteString(fmt.Sprintf("  Objective: %s\n", sp.Objective))
			sb.WriteString(fmt.Sprintf("  Scope: %s\n", sp.Scope))
			sb.WriteString(fmt.Sprintf("  Contract: %s\n", sp.Contract))
			sb.WriteString(fmt.Sprintf("  Acceptance: %s\n", sp.Acceptance))
		}
	}

	// Add requirements
	for _, r := range st.Requirements {
		if r.ProjectID == projectID {
			sb.WriteString(fmt.Sprintf("\nRequirement: %s\n", r.Description))
			sb.WriteString(fmt.Sprintf("  Acceptance: %s\n", r.Acceptance))
		}
	}

	return sb.String()
}

func (e Engine) collectObservations(st core.State, projectID string) string {
	var obs []string

	// Task state observations
	stateCounts := map[string]int{}
	for _, t := range st.Tasks {
		if t.ProjectID == projectID {
			stateCounts[t.State]++
		}
	}
	for state, count := range stateCounts {
		obs = append(obs, fmt.Sprintf("%d tasks in %s state", count, state))
	}

	// Evidence observations
	evidenceCounts := map[string]int{}
	for _, ev := range st.Evidence {
		if ev.ProjectID == projectID {
			evidenceCounts[ev.Outcome]++
		}
	}
	for outcome, count := range evidenceCounts {
		obs = append(obs, fmt.Sprintf("%d evidence records with outcome %s", count, outcome))
	}

	// Blocked tasks
	for _, t := range st.Tasks {
		if t.ProjectID == projectID && (t.State == "BLOCKED" || t.State == "FAILED" || t.State == "WAITING") {
			obs = append(obs, fmt.Sprintf("Task %s (%s) is %s: %s", t.ID, t.Title, t.State, t.Reason))
		}
	}

	// Unverified completions
	for _, t := range st.Tasks {
		if t.ProjectID == projectID && t.State == "COMPLETED" {
			hasVerify := false
			for _, ev := range st.Evidence {
				if ev.TaskID == t.ID && ev.Classification == "VERIFIED" {
					hasVerify = true
					break
				}
			}
			if !hasVerify {
				obs = append(obs, fmt.Sprintf("Task %s (%s) completed but not independently verified", t.ID, t.Title))
			}
		}
	}

	return strings.Join(obs, "\n")
}

func (e Engine) collectConstraints(st core.State, projectID string) []string {
	var constraints []string
	p := st.Projects[projectID]
	if p.Mission != "" {
		constraints = append(constraints, "Mission: "+p.Mission)
	}
	if e.Cfg.MaxCostUSD > 0 {
		constraints = append(constraints, fmt.Sprintf("Budget: $%.2f max cost", e.Cfg.MaxCostUSD))
	}
	if e.Cfg.Parallelism > 0 {
		constraints = append(constraints, fmt.Sprintf("Parallelism: max %d concurrent", e.Cfg.Parallelism))
	}
	if e.Cfg.MaxRetries > 0 {
		constraints = append(constraints, fmt.Sprintf("Max retries per task: %d", e.Cfg.MaxRetries))
	}
	return constraints
}

func (e Engine) getSimpleTasks(st core.State, projectID string) []discovery.SimpleTask {
	var tasks []discovery.SimpleTask
	for _, t := range st.Tasks {
		if t.ProjectID == projectID {
			tasks = append(tasks, discovery.SimpleTask{ID: t.ID, Title: t.Title})
		}
	}
	return tasks
}

func (e Engine) getSimpleBacklog(st core.State, projectID string) []discovery.SimpleBacklogItem {
	var items []discovery.SimpleBacklogItem
	for _, b := range st.BacklogItems {
		if b.ProjectID == projectID {
			items = append(items, discovery.SimpleBacklogItem{ID: b.ID, Title: b.Title})
		}
	}
	return items
}

func (e Engine) updateCircularDiscovery(projectID string, result discovery.ReconcileResult) {
	st, _, err := e.Store.Load()
	if err != nil {
		return
	}
	ctx, err := circular.LoadContext(e.CircularRoot())
	if err != nil || ctx == nil {
		ctx = &circular.Context{Version: "1.0"}
	}
	ctx.UpdateFromState(st, projectID)
	if len(result.NewBacklog) > 0 {
		ctx.CurrentMilestone = fmt.Sprintf("Discovery added %d backlog item(s)", len(result.NewBacklog))
	}
	_ = circular.SaveContext(e.CircularRoot(), ctx)
}

// severityFromImpact maps a discovery impact level to a problem severity.
func severityFromImpact(impact string) string {
	switch strings.ToUpper(impact) {
	case "CRITICAL":
		return "CRITICAL"
	case "HIGH":
		return "HIGH"
	case "LOW":
		return "LOW"
	default:
		return "MEDIUM"
	}
}

// checkModelBudget enforces the effective model budget before a model call:
// the project budget when set, else the global MaxCostUSD ceiling.
func (e Engine) checkModelBudget(projectID string) error {
	budget, spent, reserved, err := e.Store.ProjectBudget(projectID)
	if err != nil {
		return nil
	}
	// Include in-flight reservations in both ceilings so concurrent or
	// spending-adjacent calls cannot appear under the limit while estimates
	// are reserved.
	if e.Cfg.MaxCostUSD > 0 && spent+reserved >= e.Cfg.MaxCostUSD {
		return models.BudgetFailure(fmt.Sprintf("BLOCKED_BY_BUDGET: project cost limit $%.4f reached", e.Cfg.MaxCostUSD))
	}
	if budget > 0 && spent+reserved >= budget {
		return models.BudgetFailure(fmt.Sprintf("BLOCKED_BY_BUDGET: project budget $%.4f reached (spent $%.4f reserved $%.4f)", budget, spent, reserved))
	}
	return nil
}

// InspectWorkspace performs a bounded deterministic inspection of the
// project's configured workspace directory and persists new findings as
// persistent problems (origin=inspection, deduplicated against open problems).
// It returns the inspection report and the newly created problems.
func (e Engine) InspectWorkspace(projectID string) (inspection.Report, []core.Problem, error) {
	st, _, err := e.Store.Load()
	if err != nil {
		return inspection.Report{}, nil, err
	}
	p, ok := st.Projects[projectID]
	if !ok {
		return inspection.Report{}, nil, fmt.Errorf("project %s not found", projectID)
	}
	if strings.TrimSpace(p.Workspace) == "" {
		return inspection.Report{}, nil, fmt.Errorf("project %s has no workspace directory configured", projectID)
	}
	rep, err := inspection.Inspect(p.Workspace, inspection.DefaultLimits())
	if err != nil {
		return inspection.Report{}, nil, err
	}
	var created []core.Problem
	for _, f := range rep.Findings {
		pr, cerr := e.Store.CreateProblem(core.Problem{
			ProjectID:    projectID,
			Title:        f.Title,
			Description:  f.Description,
			Category:     f.Category,
			Origin:       "inspection",
			Component:    f.Component,
			Severity:     f.Severity,
			Priority:     100,
			Risk:         "R1",
			EvidenceRefs: []string{f.Evidence},
		})
		if cerr == nil {
			created = append(created, pr)
		}
	}
	return rep, created, nil
}

// VerifyWorkspace runs the first suggested verification command for the
// project's workspace (allow-listed, bounded) and records a HIGH defect
// problem when it fails. It returns the verification results.
func (e Engine) VerifyWorkspace(ctx context.Context, projectID string) ([]inspection.VerificationResult, []core.Problem, error) {
	st, _, err := e.Store.Load()
	if err != nil {
		return nil, nil, err
	}
	p, ok := st.Projects[projectID]
	if !ok {
		return nil, nil, fmt.Errorf("project %s not found", projectID)
	}
	if strings.TrimSpace(p.Workspace) == "" {
		return nil, nil, fmt.Errorf("project %s has no workspace directory configured", projectID)
	}
	rep, err := inspection.Inspect(p.Workspace, inspection.DefaultLimits())
	if err != nil {
		return nil, nil, err
	}
	if len(rep.VerificationCommands) == 0 {
		return nil, nil, nil
	}
	var results []inspection.VerificationResult
	var created []core.Problem
	for _, cmd := range rep.VerificationCommands {
		res, verr := inspection.Verify(ctx, p.Workspace, cmd, 0)
		if verr != nil {
			return results, created, verr
		}
		results = append(results, res)
		if res.Passed || res.TimedOut {
			continue
		}
		evidence := fmt.Sprintf("%s (exit %d) in %s", cmd, res.ExitCode, p.Workspace)
		pr, cerr := e.Store.CreateProblem(core.Problem{
			ProjectID:    projectID,
			Title:        fmt.Sprintf("Verification command fails: %s", cmd),
			Description:  "Workspace verification failed. Output: " + res.Output,
			Category:     "defect",
			Origin:       "inspection",
			Component:    "workspace",
			Severity:     "HIGH",
			Priority:     1,
			Risk:         "R1",
			EvidenceRefs: []string{evidence},
		})
		if cerr == nil {
			created = append(created, pr)
		}
	}
	return results, created, nil
}
