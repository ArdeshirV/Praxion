// Package circular implements the project continuity context for Praxion.
// It preserves human-readable project state across process boundaries,
// enabling recovery and continuation without depending on conversational memory.
package circular

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"praxion/internal/core"
)

// Context is the persisted project continuity context.
// It is stored as a JSON file in .circular/context.json within the workspace.
type Context struct {
	// Project metadata
	ProjectID   string `json:"project_id"`
	ProjectName string `json:"project_name"`
	Objective   string `json:"objective"`
	Version     string `json:"version"` // Circular context format version

	// Current situation
	Status           string    `json:"status"`            // ACTIVE, PAUSED, STOPPED, COMPLETED
	CurrentMilestone string    `json:"current_milestone"` // Human-readable current focus
	LastUpdated      time.Time `json:"last_updated"`      // When context was last saved

	// Decisions and rationale
	Decisions []Decision `json:"decisions,omitempty"`

	// Plan and priorities
	Plan PlanSummary `json:"plan"`

	// Discovery and backlog summary
	Discovery DiscoverySummary `json:"discovery,omitempty"`

	// Persistent problem summary
	Problems ProblemSummary `json:"problems,omitempty"`

	// Blockers and risks
	Blockers []Blocker `json:"blockers,omitempty"`
	Risks    []Risk    `json:"risks,omitempty"`

	// Evidence and verification references
	EvidenceRefs []EvidenceRef `json:"evidence_refs,omitempty"`

	// Recovery information
	Recovery RecoveryInfo `json:"recovery"`

	// Next actionable steps
	NextSteps []string `json:"next_steps,omitempty"`
}

// ProblemSummary summarizes persistent problem records for continuity.
type ProblemSummary struct {
	Total        int            `json:"total"`
	Open         int            `json:"open"`
	CriticalOpen int            `json:"critical_open"`
	ByStatus     map[string]int `json:"by_status,omitempty"`
}

// DiscoverySummary provides a summary of discovery and backlog state.
type DiscoverySummary struct {
	TotalDiscovered    int `json:"total_discovered"`
	AcceptedDiscovered int `json:"accepted_discovered"`
	RejectedDiscovered int `json:"rejected_discovered"`
	BacklogItems       int `json:"backlog_items"`
	ReadyItems         int `json:"ready_items"`
	AssignedItems      int `json:"assigned_items"`
	InProgressItems    int `json:"in_progress_items"`
	CompletedItems     int `json:"completed_items"`
	WorkersRegistered  int `json:"workers_registered"`
	ActiveWorkers      int `json:"active_workers"`
}

// Decision records an architectural or operational decision with rationale.
type Decision struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	Rationale string    `json:"rationale"`
	Status    string    `json:"status"` // PROPOSED, ACCEPTED, REJECTED, SUPERSEDED
	At        time.Time `json:"at"`
	Author    string    `json:"author,omitempty"`
}

// PlanSummary provides a high-level view of the current plan.
type PlanSummary struct {
	TotalTasks     int      `json:"total_tasks"`
	CompletedTasks int      `json:"completed_tasks"`
	ActiveTasks    int      `json:"active_tasks"`
	BlockedTasks   int      `json:"blocked_tasks"`
	PendingTasks   int      `json:"pending_tasks"`
	TopPriorities  []string `json:"top_priorities,omitempty"` // Task IDs or descriptions
	CurrentFocus   string   `json:"current_focus,omitempty"`
}

// Blocker records a blocking issue preventing progress.
type Blocker struct {
	ID          string    `json:"id"`
	Description string    `json:"description"`
	Affected    []string  `json:"affected,omitempty"` // Task IDs or component names
	Since       time.Time `json:"since"`
	Status      string    `json:"status"` // OPEN, INVESTIGATING, WORKAROUND, RESOLVED
	Notes       string    `json:"notes,omitempty"`
}

// Risk records an identified risk with mitigation status.
type Risk struct {
	ID          string    `json:"id"`
	Description string    `json:"description"`
	Likelihood  string    `json:"likelihood"` // LOW, MEDIUM, HIGH
	Impact      string    `json:"impact"`     // LOW, MEDIUM, HIGH
	Mitigation  string    `json:"mitigation,omitempty"`
	Status      string    `json:"status"` // OPEN, MITIGATING, ACCEPTED, CLOSED
	At          time.Time `json:"at"`
}

// EvidenceRef references an evidence record for traceability.
type EvidenceRef struct {
	ID             string    `json:"id"`
	Claim          string    `json:"claim"`
	Level          string    `json:"level"`
	Classification string    `json:"classification"`
	Outcome        string    `json:"outcome"`
	At             time.Time `json:"at"`
}

// RecoveryInfo contains information needed for recovery.
type RecoveryInfo struct {
	LastCheckpointRevision int       `json:"last_checkpoint_revision"`
	LastJournalSeq         int       `json:"last_journal_seq"`
	LastKnownState         string    `json:"last_known_state"`               // JSON summary of last state
	InterruptedTasks       []string  `json:"interrupted_tasks,omitempty"`    // Task IDs that were RUNNING
	UncertainOperations    []string  `json:"uncertain_operations,omitempty"` // Operations with unknown completion
	LastRecoveryAt         time.Time `json:"last_recovery_at,omitempty"`
	RecoveryCount          int       `json:"recovery_count"`
}

// ContextFile is the filesystem representation of the continuity context.
const ContextFile = "context.json"

// DirName is the directory name for circular continuity context.
const DirName = ".circular"

// DefaultPath returns the default path for the circular context directory.
func DefaultPath(workspaceRoot string) string {
	return filepath.Join(workspaceRoot, DirName)
}

// LoadContext loads the continuity context from the workspace.
func LoadContext(workspaceRoot string) (*Context, error) {
	path := filepath.Join(DefaultPath(workspaceRoot), ContextFile)
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil // No context yet
		}
		return nil, fmt.Errorf("read context: %w", err)
	}
	var ctx Context
	if err := json.Unmarshal(data, &ctx); err != nil {
		return nil, fmt.Errorf("unmarshal context: %w", err)
	}
	return &ctx, nil
}

// SaveContext saves the continuity context to the workspace.
func SaveContext(workspaceRoot string, ctx *Context) error {
	dir := DefaultPath(workspaceRoot)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	ctx.LastUpdated = time.Now().UTC()
	data, err := json.MarshalIndent(ctx, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, ContextFile+".tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, ContextFile))
}

// UpdateFromState updates the context from the current core.State.
func (ctx *Context) UpdateFromState(st core.State, projectID string) {
	p, ok := st.Projects[projectID]
	if !ok {
		return
	}
	ctx.ProjectID = p.ID
	ctx.ProjectName = p.Name
	ctx.Objective = p.Objective

	// Update status from project lifecycle
	switch p.Development {
	case "ACTIVE":
		ctx.Status = "ACTIVE"
	case "PAUSED":
		ctx.Status = "PAUSED"
	case "STOPPED":
		ctx.Status = "STOPPED"
	}

	// Count tasks by state
	var completed, active, blocked, pending int
	var topPriorities []string
	for _, t := range st.Tasks {
		if t.ProjectID != projectID {
			continue
		}
		switch t.State {
		case "COMPLETED":
			completed++
		case "READY", "ASSIGNED", "RUNNING", "REVIEW_REQUIRED", "INTEGRATION_REQUIRED":
			active++
			if len(topPriorities) < 5 {
				topPriorities = append(topPriorities, t.ID+" "+t.Title)
			}
		case "BLOCKED", "FAILED", "WAITING":
			blocked++
		case "DRAFT":
			pending++
		}
	}
	totalTasks := 0
	for _, t := range st.Tasks {
		if t.ProjectID == projectID {
			totalTasks++
		}
	}
	ctx.Plan.TotalTasks = totalTasks
	ctx.Plan.CompletedTasks = completed
	ctx.Plan.ActiveTasks = active
	ctx.Plan.BlockedTasks = blocked
	ctx.Plan.PendingTasks = pending
	ctx.Plan.TopPriorities = topPriorities

	// Discovery and backlog summary
	var totalDisc, acceptedDisc, rejectedDisc int
	for _, d := range st.DiscoveryItems {
		if d.ProjectID != projectID {
			continue
		}
		totalDisc++
		switch d.Status {
		case "ACCEPTED":
			acceptedDisc++
		case "REJECTED":
			rejectedDisc++
		}
	}

	var backlogTotal, ready, assigned, inProgress, completedBL int
	for _, b := range st.BacklogItems {
		if b.ProjectID != projectID {
			continue
		}
		backlogTotal++
		switch b.State {
		case "READY":
			ready++
		case "ASSIGNED":
			assigned++
		case "IN_PROGRESS":
			inProgress++
		case "COMPLETED":
			completedBL++
		}
	}

	var workersReg, workersActive int
	for _, w := range st.WorkerProfiles {
		workersReg++
		if w.Status == "AVAILABLE" || w.Status == "BUSY" {
			workersActive++
		}
	}

	ctx.Discovery = DiscoverySummary{
		TotalDiscovered:    totalDisc,
		AcceptedDiscovered: acceptedDisc,
		RejectedDiscovered: rejectedDisc,
		BacklogItems:       backlogTotal,
		ReadyItems:         ready,
		AssignedItems:      assigned,
		InProgressItems:    inProgress,
		CompletedItems:     completedBL,
		WorkersRegistered:  workersReg,
		ActiveWorkers:      workersActive,
	}

	// Persistent problem summary
	var pTotal, pOpen, pCriticalOpen int
	var pByStatus = map[string]int{}
	for _, pb := range st.Problems {
		if pb.ProjectID != projectID {
			continue
		}
		pTotal++
		pByStatus[pb.Status]++
		if pb.Status != "RESOLVED" && pb.Status != "VERIFIED" && pb.Status != "REJECTED" && pb.Status != "WONT_FIX" {
			pOpen++
			if strings.EqualFold(pb.Severity, "CRITICAL") {
				pCriticalOpen++
			}
		}
	}
	ctx.Problems = ProblemSummary{Total: pTotal, Open: pOpen, CriticalOpen: pCriticalOpen, ByStatus: pByStatus}

	// Update recovery info
	evCount := 0
	for _, ev := range st.Evidence {
		if ev.ProjectID == projectID {
			evCount++
		}
	}
	ctx.Recovery.LastKnownState = fmt.Sprintf("tasks=%d evidence=%d disc=%d backlog=%d workers=%d problems=%d",
		totalTasks, evCount, totalDisc, backlogTotal, workersReg, pTotal)
}

// AddDecision adds or updates a decision.
func (ctx *Context) AddDecision(d Decision) {
	d.At = time.Now().UTC()
	// Replace if exists
	for i, existing := range ctx.Decisions {
		if existing.ID == d.ID {
			ctx.Decisions[i] = d
			return
		}
	}
	ctx.Decisions = append(ctx.Decisions, d)
}

// AddBlocker adds or updates a blocker.
func (ctx *Context) AddBlocker(b Blocker) {
	b.Since = time.Now().UTC()
	for i, existing := range ctx.Blockers {
		if existing.ID == b.ID {
			ctx.Blockers[i] = b
			return
		}
	}
	ctx.Blockers = append(ctx.Blockers, b)
}

// AddRisk adds or updates a risk.
func (ctx *Context) AddRisk(r Risk) {
	r.At = time.Now().UTC()
	for i, existing := range ctx.Risks {
		if existing.ID == r.ID {
			ctx.Risks[i] = r
			return
		}
	}
	ctx.Risks = append(ctx.Risks, r)
}

// AddEvidenceRef adds an evidence reference.
func (ctx *Context) AddEvidenceRef(e EvidenceRef) {
	e.At = time.Now().UTC()
	ctx.EvidenceRefs = append(ctx.EvidenceRefs, e)
	// Keep only last 50
	if len(ctx.EvidenceRefs) > 50 {
		ctx.EvidenceRefs = ctx.EvidenceRefs[len(ctx.EvidenceRefs)-50:]
	}
}

// SetNextSteps sets the next actionable steps.
func (ctx *Context) SetNextSteps(steps []string) {
	ctx.NextSteps = steps
}

// Format returns a human-readable summary of the context.
func (ctx *Context) Format() string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Project: %s (%s)\n", ctx.ProjectName, ctx.ProjectID))
	sb.WriteString(fmt.Sprintf("Objective: %s\n", ctx.Objective))
	sb.WriteString(fmt.Sprintf("Status: %s | Milestone: %s\n", ctx.Status, ctx.CurrentMilestone))
	sb.WriteString(fmt.Sprintf("Updated: %s\n", ctx.LastUpdated.Format(time.RFC3339)))
	sb.WriteString(fmt.Sprintf("\nPlan: %d total, %d done, %d active, %d blocked, %d pending\n",
		ctx.Plan.TotalTasks, ctx.Plan.CompletedTasks, ctx.Plan.ActiveTasks, ctx.Plan.BlockedTasks, ctx.Plan.PendingTasks))
	if len(ctx.Plan.TopPriorities) > 0 {
		sb.WriteString("Priorities:\n")
		for _, p := range ctx.Plan.TopPriorities {
			sb.WriteString(fmt.Sprintf("  - %s\n", p))
		}
	}
	if ctx.Discovery.TotalDiscovered > 0 || ctx.Discovery.BacklogItems > 0 {
		sb.WriteString(fmt.Sprintf("\nDiscovery: %d items (%d accepted, %d rejected)\n",
			ctx.Discovery.TotalDiscovered, ctx.Discovery.AcceptedDiscovered, ctx.Discovery.RejectedDiscovered))
		sb.WriteString(fmt.Sprintf("Backlog: %d items (%d ready, %d assigned, %d in-progress, %d completed)\n",
			ctx.Discovery.BacklogItems, ctx.Discovery.ReadyItems, ctx.Discovery.AssignedItems, ctx.Discovery.InProgressItems, ctx.Discovery.CompletedItems))
		sb.WriteString(fmt.Sprintf("Workers: %d registered (%d active)\n",
			ctx.Discovery.WorkersRegistered, ctx.Discovery.ActiveWorkers))
	}
	if ctx.Problems.Total > 0 {
		sb.WriteString(fmt.Sprintf("\nProblems: %d total, %d open, %d critical-open %v\n",
			ctx.Problems.Total, ctx.Problems.Open, ctx.Problems.CriticalOpen, ctx.Problems.ByStatus))
	}
	if len(ctx.Blockers) > 0 {
		sb.WriteString("\nBlockers:\n")
		for _, b := range ctx.Blockers {
			sb.WriteString(fmt.Sprintf("  [%s] %s (since %s)\n", b.Status, b.Description, b.Since.Format(time.RFC3339)))
		}
	}
	if len(ctx.Risks) > 0 {
		sb.WriteString("\nRisks:\n")
		for _, r := range ctx.Risks {
			sb.WriteString(fmt.Sprintf("  [%s/%s] %s\n", r.Likelihood, r.Impact, r.Description))
		}
	}
	if len(ctx.NextSteps) > 0 {
		sb.WriteString("\nNext Steps:\n")
		for _, s := range ctx.NextSteps {
			sb.WriteString(fmt.Sprintf("  - %s\n", s))
		}
	}
	return sb.String()
}
