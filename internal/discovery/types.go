// Package discovery implements model-driven project work discovery,
// validation, and backlog management. Models propose; Praxion validates,
// reconciles, and persists.
package discovery

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// ID generates a unique ID with the given prefix.
func ID(prefix string) string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return prefix + "_" + hex.EncodeToString(b)
}

// SimpleTask is a minimal task representation for reconciliation.
type SimpleTask struct {
	ID    string
	Title string
}

// SimpleBacklogItem is a minimal backlog item for reconciliation.
type SimpleBacklogItem struct {
	ID    string
	Title string
}

// DiscoveryItem represents a single piece of work discovered by a model.
// It is a proposal, not a verified fact. Praxion validates structure,
// reconciles with existing tasks, and prevents duplicates.
type DiscoveryItem struct {
	ID                  string     `json:"id"`
	ProjectID           string     `json:"project_id"`
	Title               string     `json:"title"`
	Description         string     `json:"description"`
	Category            string     `json:"category"`                // requirement, defect, improvement, integration, risk, technical_debt
	Observations        []string   `json:"observations"`            // Supporting evidence from inspection
	EvidenceRefs        []string   `json:"evidence_refs,omitempty"` // References to existing evidence
	Confidence          float64    `json:"confidence"`              // 0.0-1.0 model confidence
	Impact              string     `json:"impact"`                  // LOW, MEDIUM, HIGH, CRITICAL
	Risk                string     `json:"risk"`                    // LOW, MEDIUM, HIGH
	Dependencies        []string   `json:"dependencies,omitempty"`  // Other discovery item IDs
	SuggestedResolution string     `json:"suggested_resolution,omitempty"`
	AcceptanceCriteria  []string   `json:"acceptance_criteria,omitempty"`
	EstimatedEffort     string     `json:"estimated_effort,omitempty"` // e.g. "S", "M", "L", "XL"
	ProposedAt          time.Time  `json:"proposed_at"`
	ProposedBy          string     `json:"proposed_by"` // Model identifier
	Status              string     `json:"status"`      // PROPOSED, VALIDATED, ACCEPTED, REJECTED, DUPLICATE, SUPERSEDED
	ValidatedAt         *time.Time `json:"validated_at,omitempty"`
	ValidatedBy         string     `json:"validated_by,omitempty"`
	ReconciledTask      string     `json:"reconciled_task,omitempty"` // Task ID if converted to task
	// Budget tracking
	ModelCostUSD float64 `json:"model_cost_usd,omitempty"` // Cost incurred for this discovery
	ModelTokens  int     `json:"model_tokens,omitempty"`   // Tokens used for this discovery
}

// DiscoveryResult is the structured output from a model discovery call.
type DiscoveryResult struct {
	ProjectID   string          `json:"project_id"`
	Items       []DiscoveryItem `json:"items"`
	RawResponse string          `json:"raw_response,omitempty"` // For debugging
	ModelUsed   string          `json:"model_used"`
	TokensUsed  int             `json:"tokens_used"`
	CostUSD     float64         `json:"cost_usd"`
	CompletedAt time.Time       `json:"completed_at"`
}

// PrioritizationInput is a discovery item with context for prioritization.
type PrioritizationInput struct {
	Item        DiscoveryItem `json:"item"`
	ProjectGoal string        `json:"project_goal"`
	Constraints []string      `json:"constraints,omitempty"` // Budget, timeline, resources
}

// PrioritizationResult is the model's priority recommendation.
type PrioritizationResult struct {
	ItemID       string   `json:"item_id"`
	Priority     int      `json:"priority"` // Lower = higher priority (1 = highest)
	Score        float64  `json:"score"`    // 0.0-1.0 composite score
	Rationale    string   `json:"rationale"`
	Dependencies []string `json:"dependencies"` // Other item IDs that should come first
}

// DecompositionRecommendation is the model's suggestion for breaking down work.
type DecompositionRecommendation struct {
	ItemID          string               `json:"item_id"`
	SubprojectCount int                  `json:"subproject_count"`
	Subprojects     []SubprojectProposal `json:"subprojects"`
	Dependencies    []DependencyProposal `json:"dependencies"`
	ParallelGroups  [][]string           `json:"parallel_groups"` // Subproject IDs that can run in parallel
	Rationale       string               `json:"rationale"`
}

// SubprojectProposal is a suggested subproject from decomposition.
type SubprojectProposal struct {
	Name         string   `json:"name"`
	Objective    string   `json:"objective"`
	Scope        string   `json:"scope"`
	Deliverables []string `json:"deliverables"`
	Capabilities []string `json:"capabilities"` // Required capabilities
	Risk         string   `json:"risk"`         // R0-R3
}

// DependencyProposal is a suggested dependency between subprojects.
type DependencyProposal struct {
	From   string `json:"from"` // Subproject name
	To     string `json:"to"`   // Subproject name
	Type   string `json:"type"` // Dependent, ResourceCoupled, WorkspaceCoupled, IntegrationCoupled
	Reason string `json:"reason"`
}

// BacklogItem is a validated, accepted discovery item ready for execution.
type BacklogItem struct {
	ID                 string     `json:"id"`
	ProjectID          string     `json:"project_id"`
	DiscoveryItemID    string     `json:"discovery_item_id"`
	Title              string     `json:"title"`
	Description        string     `json:"description"`
	Category           string     `json:"category"`
	Priority           int        `json:"priority"` // 1 = highest
	State              string     `json:"state"`    // BACKLOG, READY, ASSIGNED, IN_PROGRESS, BLOCKED, COMPLETED, CANCELLED
	AssignedWorker     string     `json:"assigned_worker,omitempty"`
	AssignedSubproject string     `json:"assigned_subproject,omitempty"`
	Dependencies       []string   `json:"dependencies"` // Other backlog item IDs
	AcceptanceCriteria []string   `json:"acceptance_criteria"`
	EstimatedEffort    string     `json:"estimated_effort"`
	Risk               string     `json:"risk"`                 // R0-R3
	TaskID             string     `json:"task_id,omitempty"`    // linked executable task, when promoted
	ProblemID          string     `json:"problem_id,omitempty"` // linked persistent problem record
	CreatedAt          time.Time  `json:"created_at"`
	UpdatedAt          time.Time  `json:"updated_at"`
	CompletedAt        *time.Time `json:"completed_at,omitempty"`
	EvidenceRefs       []string   `json:"evidence_refs,omitempty"`
	// Staleness tracking
	LastDiscoveryAt *time.Time `json:"last_discovery_at,omitempty"` // When last discovered/refreshed
	DiscoveryTTL    string     `json:"discovery_ttl,omitempty"`     // TTL before re-discovery (e.g. "24h")
	// Budget tracking
	ModelCostUSD float64 `json:"model_cost_usd,omitempty"` // Cumulative model cost for this item
	ModelTokens  int     `json:"model_tokens,omitempty"`   // Cumulative tokens used
}

// WorkerProfile describes a worker's capabilities and current state.
type WorkerProfile struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	HarnessType   string    `json:"harness_type"` // local-process, remote, etc.
	ModelName     string    `json:"model_name,omitempty"`
	Capabilities  []string  `json:"capabilities"` // Verified capabilities
	Skills        []string  `json:"skills"`       // Available skills
	CurrentLoad   int       `json:"current_load"` // Active tasks
	MaxLoad       int       `json:"max_load"`     // Max concurrent tasks
	Status        string    `json:"status"`       // AVAILABLE, BUSY, OFFLINE
	LastHeartbeat time.Time `json:"last_heartbeat"`
}

// Assignment is a worker-task assignment.
type Assignment struct {
	ID            string     `json:"id"`
	WorkerID      string     `json:"worker_id"`
	BacklogItemID string     `json:"backlog_item_id"`
	SubprojectID  string     `json:"subproject_id,omitempty"`
	AssignedAt    time.Time  `json:"assigned_at"`
	Status        string     `json:"status"` // ASSIGNED, STARTED, COMPLETED, FAILED, CANCELLED
	CompletedAt   *time.Time `json:"completed_at,omitempty"`
	EvidenceID    string     `json:"evidence_id,omitempty"`
}

// Valid categories for discovery items.
const (
	CatRequirement   = "requirement"
	CatDefect        = "defect"
	CatImprovement   = "improvement"
	CatIntegration   = "integration"
	CatRisk          = "risk"
	CatTechnicalDebt = "technical_debt"
	CatDocumentation = "documentation"
	CatTesting       = "testing"
	CatSecurity      = "security"
	CatPerformance   = "performance"
)

// Valid impacts.
const (
	ImpactLow      = "LOW"
	ImpactMedium   = "MEDIUM"
	ImpactHigh     = "HIGH"
	ImpactCritical = "CRITICAL"
)

// Valid risks.
const (
	RiskLow    = "LOW"
	RiskMedium = "MEDIUM"
	RiskHigh   = "HIGH"
)

// Valid discovery item statuses.
const (
	DiscStatusProposed   = "PROPOSED"
	DiscStatusValidated  = "VALIDATED"
	DiscStatusAccepted   = "ACCEPTED"
	DiscStatusRejected   = "REJECTED"
	DiscStatusDuplicate  = "DUPLICATE"
	DiscStatusSuperseded = "SUPERSEDED"
)

// Valid backlog item states.
const (
	BacklogStateBacklog    = "BACKLOG"
	BacklogStateReady      = "READY"
	BacklogStateAssigned   = "ASSIGNED"
	BacklogStateInProgress = "IN_PROGRESS"
	BacklogStateBlocked    = "BLOCKED"
	BacklogStateCompleted  = "COMPLETED"
	BacklogStateCancelled  = "CANCELLED"
)

// ValidateDiscoveryItem validates a discovery item structure.
func ValidateDiscoveryItem(item DiscoveryItem) error {
	if strings.TrimSpace(item.Title) == "" {
		return errors.New("title is required")
	}
	if strings.TrimSpace(item.Description) == "" {
		return errors.New("description is required")
	}
	validCategories := map[string]bool{
		CatRequirement: true, CatDefect: true, CatImprovement: true,
		CatIntegration: true, CatRisk: true, CatTechnicalDebt: true,
		CatDocumentation: true, CatTesting: true, CatSecurity: true, CatPerformance: true,
	}
	if !validCategories[item.Category] {
		return fmt.Errorf("invalid category %q", item.Category)
	}
	if item.Confidence < 0 || item.Confidence > 1 {
		return errors.New("confidence must be between 0 and 1")
	}
	validImpacts := map[string]bool{ImpactLow: true, ImpactMedium: true, ImpactHigh: true, ImpactCritical: true}
	if !validImpacts[item.Impact] {
		return fmt.Errorf("invalid impact %q", item.Impact)
	}
	validRisks := map[string]bool{RiskLow: true, RiskMedium: true, RiskHigh: true}
	if !validRisks[item.Risk] {
		return fmt.Errorf("invalid risk %q", item.Risk)
	}
	validStatuses := map[string]bool{
		DiscStatusProposed: true, DiscStatusValidated: true, DiscStatusAccepted: true,
		DiscStatusRejected: true, DiscStatusDuplicate: true, DiscStatusSuperseded: true,
	}
	if !validStatuses[item.Status] {
		return fmt.Errorf("invalid status %q", item.Status)
	}
	return nil
}

// ValidateBacklogItem validates a backlog item.
func ValidateBacklogItem(item BacklogItem) error {
	if strings.TrimSpace(item.Title) == "" {
		return errors.New("title is required")
	}
	if item.Priority < 1 {
		return errors.New("priority must be >= 1")
	}
	validStates := map[string]bool{
		BacklogStateBacklog: true, BacklogStateReady: true, BacklogStateAssigned: true,
		BacklogStateInProgress: true, BacklogStateBlocked: true, BacklogStateCompleted: true, BacklogStateCancelled: true,
	}
	if !validStates[item.State] {
		return fmt.Errorf("invalid state %q", item.State)
	}
	switch item.Risk {
	case "", "R0", "R1", "R2", "R3":
	default:
		return fmt.Errorf("invalid risk %q (expected R0..R3)", item.Risk)
	}
	return nil
}

// RiskClass maps discovery risk levels (LOW/MEDIUM/HIGH) to Praxion risk
// classes R0..R3. Unknown values default to R1 (reversible local).
func RiskClass(risk string) string {
	switch strings.ToUpper(strings.TrimSpace(risk)) {
	case "HIGH", "R3":
		return "R3"
	case "MEDIUM", "R2":
		return "R2"
	case "R0":
		return "R0"
	case "LOW", "R1":
		return "R1"
	}
	return "R1"
}

// ToBacklogItem converts a validated discovery item to a backlog item.
func (d *DiscoveryItem) ToBacklogItem(priority int) BacklogItem {
	now := time.Now().UTC()
	return BacklogItem{
		ID:                 ID("bl"),
		ProjectID:          d.ProjectID,
		DiscoveryItemID:    d.ID,
		Title:              d.Title,
		Description:        d.Description,
		Category:           d.Category,
		Priority:           priority,
		State:              BacklogStateBacklog,
		Dependencies:       d.Dependencies,
		AcceptanceCriteria: d.AcceptanceCriteria,
		EstimatedEffort:    d.EstimatedEffort,
		Risk:               RiskClass(d.Risk),
		CreatedAt:          now,
		UpdatedAt:          now,
		ModelCostUSD:       d.ModelCostUSD,
		ModelTokens:        d.ModelTokens,
	}
}

// DiscoveryStore provides persistence for discovery results and backlog.
// In practice this would use the core Store; here we define the interface.
type DiscoveryStore interface {
	SaveDiscoveryResult(result *DiscoveryResult) error
	GetDiscoveryResult(projectID string) (*DiscoveryResult, error)
	ListDiscoveryItems(projectID string) ([]DiscoveryItem, error)
	UpdateDiscoveryItem(item *DiscoveryItem) error
	SaveBacklogItem(item *BacklogItem) error
	GetBacklogItem(id string) (*BacklogItem, error)
	ListBacklogItems(projectID string, states []string) ([]BacklogItem, error)
	UpdateBacklogItem(item *BacklogItem) error
	SaveAssignment(a *Assignment) error
	GetAssignment(id string) (*Assignment, error)
	ListAssignments(workerID string) ([]Assignment, error)
	SaveWorkerProfile(w *WorkerProfile) error
	GetWorkerProfile(id string) (*WorkerProfile, error)
	ListWorkerProfiles() ([]WorkerProfile, error)
}

// ReconcileResult is the result of reconciling model discoveries with existing state.
type ReconcileResult struct {
	Accepted   []DiscoveryItem `json:"accepted"`
	Rejected   []DiscoveryItem `json:"rejected"`
	Duplicates []DiscoveryItem `json:"duplicates"`
	Updated    []DiscoveryItem `json:"updated"`
	NewBacklog []BacklogItem   `json:"new_backlog"`
	Conflicts  []string        `json:"conflicts"`
}

// Reconcile discovers against existing tasks, requirements, and backlog.
func Reconcile(discovered []DiscoveryItem, existingTasks []SimpleTask, existingBacklog []SimpleBacklogItem) ReconcileResult {
	var result ReconcileResult
	existingTitles := map[string]SimpleTask{}
	for _, t := range existingTasks {
		existingTitles[strings.ToLower(t.Title)] = t
	}
	existingBacklogTitles := map[string]SimpleBacklogItem{}
	for _, b := range existingBacklog {
		existingBacklogTitles[strings.ToLower(b.Title)] = b
	}

	for i := range discovered {
		item := discovered[i]
		// Check for exact title match (case-insensitive)
		lowerTitle := strings.ToLower(strings.TrimSpace(item.Title))
		if existing, ok := existingTitles[lowerTitle]; ok {
			item.Status = DiscStatusDuplicate
			item.ReconciledTask = existing.ID
			discovered[i] = item
			result.Duplicates = append(result.Duplicates, item)
			continue
		}
		if existing, ok := existingBacklogTitles[lowerTitle]; ok {
			item.Status = DiscStatusDuplicate
			item.ReconciledTask = existing.ID
			discovered[i] = item
			result.Duplicates = append(result.Duplicates, item)
			continue
		}
		// Check for similar titles (substring match + word overlap)
		similar := false
		itemWords := tokenizeTitle(lowerTitle)
		for _, t := range existingTasks {
			if isSimilarTitle(lowerTitle, strings.ToLower(t.Title), itemWords) {
				similar = true
				result.Conflicts = append(result.Conflicts, fmt.Sprintf("discovery %q similar to existing task %q", item.Title, t.Title))
				break
			}
		}
		for _, b := range existingBacklog {
			if isSimilarTitle(lowerTitle, strings.ToLower(b.Title), itemWords) {
				similar = true
				result.Conflicts = append(result.Conflicts, fmt.Sprintf("discovery %q similar to backlog item %q", item.Title, b.Title))
				break
			}
		}
		if similar {
			item.Status = DiscStatusRejected
			discovered[i] = item
			result.Rejected = append(result.Rejected, item)
			continue
		}
		// Accept
		item.Status = DiscStatusAccepted
		discovered[i] = item
		result.Accepted = append(result.Accepted, item)
	}
	return result
}

// tokenizeTitle splits a title into meaningful words for similarity comparison.
func tokenizeTitle(title string) []string {
	// Remove common stop words and split
	stopWords := map[string]bool{"the": true, "a": true, "an": true, "and": true, "or": true, "but": true, "in": true, "on": true, "at": true, "to": true, "for": true, "of": true, "with": true, "by": true}
	var words []string
	for _, w := range strings.Fields(title) {
		w = strings.Trim(w, ".,;:!?()[]{}")
		if len(w) > 2 && !stopWords[strings.ToLower(w)] {
			words = append(words, strings.ToLower(w))
		}
	}
	return words
}

// isSimilarTitle checks if two titles are semantically similar using word overlap.
func isSimilarTitle(title1, title2 string, words1 []string) bool {
	// An empty title is not "similar" to everything: strings.Contains(x, "")
	// is always true. Titles without content cannot be duplicates.
	if strings.TrimSpace(title1) == "" || strings.TrimSpace(title2) == "" {
		return false
	}
	// Substring match (original logic)
	if strings.Contains(title1, title2) || strings.Contains(title2, title1) {
		return true
	}
	// Word overlap similarity (Jaccard-like)
	words2 := tokenizeTitle(title2)
	if len(words1) == 0 || len(words2) == 0 {
		return false
	}
	// Count common words
	wordSet1 := make(map[string]bool)
	for _, w := range words1 {
		wordSet1[w] = true
	}
	common := 0
	for _, w := range words2 {
		if wordSet1[w] {
			common++
		}
	}
	// Similar if >50% of smaller set overlaps
	minLen := len(words1)
	if len(words2) < minLen {
		minLen = len(words2)
	}
	if minLen > 0 && float64(common)/float64(minLen) > 0.5 {
		return true
	}
	return false
}

// SortByPriority sorts backlog items by priority (ascending = higher priority first).
func SortByPriority(items []BacklogItem) {
	sort.Slice(items, func(i, j int) bool {
		if items[i].Priority != items[j].Priority {
			return items[i].Priority < items[j].Priority
		}
		return items[i].CreatedAt.Before(items[j].CreatedAt)
	})
}

// FilterByState returns items matching the given states.
func FilterByState(items []BacklogItem, states []string) []BacklogItem {
	if len(states) == 0 {
		return items
	}
	stateSet := map[string]bool{}
	for _, s := range states {
		stateSet[s] = true
	}
	var out []BacklogItem
	for _, item := range items {
		if stateSet[item.State] {
			out = append(out, item)
		}
	}
	return out
}

// JSON helpers for model prompts.
func (d *DiscoveryItem) ToJSON() (string, error) {
	b, err := json.Marshal(d)
	return string(b), err
}

func (r *DiscoveryResult) ToJSON() (string, error) {
	b, err := json.Marshal(r)
	return string(b), err
}

// ValidateWorkerProfile checks worker status and load invariants.
func ValidateWorkerProfile(w WorkerProfile) error {
	switch w.Status {
	case "AVAILABLE", "BUSY", "OFFLINE":
	default:
		return fmt.Errorf("invalid worker status %q", w.Status)
	}
	if w.MaxLoad < 0 {
		return errors.New("max_load must be >= 0")
	}
	if w.CurrentLoad < 0 {
		return errors.New("current_load must be >= 0")
	}
	if w.MaxLoad > 0 && w.CurrentLoad > w.MaxLoad {
		return fmt.Errorf("current_load %d exceeds max_load %d", w.CurrentLoad, w.MaxLoad)
	}
	return nil
}
