package discovery_test

import (
	"encoding/json"
	"testing"
	"time"

	"praxion/internal/core"
	"praxion/internal/discovery"
)

func TestDiscoveryItemValidation(t *testing.T) {
	item := discovery.DiscoveryItem{
		ID:           "disc_1",
		Title:        "Test item",
		Description:  "Test description",
		Category:     discovery.CatRequirement,
		Observations: []string{"obs1"},
		Confidence:   0.8,
		Impact:       discovery.ImpactHigh,
		Risk:         discovery.RiskMedium,
		Status:       discovery.DiscStatusProposed,
		ProposedAt:   time.Now().UTC(),
		ProposedBy:   "test-model",
	}
	if err := discovery.ValidateDiscoveryItem(item); err != nil {
		t.Fatalf("valid item failed validation: %v", err)
	}

	// Invalid confidence
	item.Confidence = 1.5
	if err := discovery.ValidateDiscoveryItem(item); err == nil {
		t.Fatal("expected validation error for confidence > 1")
	}
	item.Confidence = -0.1
	if err := discovery.ValidateDiscoveryItem(item); err == nil {
		t.Fatal("expected validation error for confidence < 0")
	}

	// Invalid category
	item.Confidence = 0.5
	item.Category = "invalid"
	if err := discovery.ValidateDiscoveryItem(item); err == nil {
		t.Fatal("expected validation error for invalid category")
	}

	// Invalid impact
	item.Category = discovery.CatRequirement
	item.Impact = "INVALID"
	if err := discovery.ValidateDiscoveryItem(item); err == nil {
		t.Fatal("expected validation error for invalid impact")
	}

	// Invalid risk
	item.Impact = discovery.ImpactHigh
	item.Risk = "INVALID"
	if err := discovery.ValidateDiscoveryItem(item); err == nil {
		t.Fatal("expected validation error for invalid risk")
	}

	// Invalid status
	item.Risk = discovery.RiskMedium
	item.Status = "INVALID"
	if err := discovery.ValidateDiscoveryItem(item); err == nil {
		t.Fatal("expected validation error for invalid status")
	}

	// Empty title
	item.Status = discovery.DiscStatusProposed
	item.Title = ""
	if err := discovery.ValidateDiscoveryItem(item); err == nil {
		t.Fatal("expected validation error for empty title")
	}
}

func TestBacklogItemValidation(t *testing.T) {
	item := discovery.BacklogItem{
		ID:          "bl_1",
		ProjectID:   "prj_1",
		Title:       "Test backlog",
		Description: "Test description",
		Category:    discovery.CatImprovement,
		Priority:    1,
		State:       discovery.BacklogStateBacklog,
		Risk:        "R1",
		CreatedAt:   time.Now().UTC(),
		UpdatedAt:   time.Now().UTC(),
	}
	if err := discovery.ValidateBacklogItem(item); err != nil {
		t.Fatalf("valid item failed validation: %v", err)
	}

	// Invalid priority
	item.Priority = 0
	if err := discovery.ValidateBacklogItem(item); err == nil {
		t.Fatal("expected validation error for priority < 1")
	}

	// Invalid state
	item.Priority = 1
	item.State = "INVALID"
	if err := discovery.ValidateBacklogItem(item); err == nil {
		t.Fatal("expected validation error for invalid state")
	}

	// Empty title
	item.State = discovery.BacklogStateBacklog
	item.Title = ""
	if err := discovery.ValidateBacklogItem(item); err == nil {
		t.Fatal("expected validation error for empty title")
	}
}

func TestToBacklogItem(t *testing.T) {
	disc := discovery.DiscoveryItem{
		ID:                 "disc_1",
		Title:              "Test",
		Description:        "Desc",
		Category:           discovery.CatRequirement,
		Dependencies:       []string{"dep1"},
		AcceptanceCriteria: []string{"crit1"},
		EstimatedEffort:    "M",
		Risk:               "R2",
	}
	backlog := disc.ToBacklogItem(5)
	if backlog.DiscoveryItemID != "disc_1" {
		t.Fatal("discovery item ID not copied")
	}
	if backlog.Priority != 5 {
		t.Fatal("priority not set")
	}
	if backlog.State != discovery.BacklogStateBacklog {
		t.Fatal("state not set to BACKLOG")
	}
}

func TestReconcile(t *testing.T) {
	existingTasks := []discovery.SimpleTask{
		{ID: "task_1", Title: "Existing Task"},
		{ID: "task_2", Title: "Another Task"},
	}
	existingBacklog := []discovery.SimpleBacklogItem{
		{ID: "bl_1", Title: "Backlog Item"},
	}

	discovered := []discovery.DiscoveryItem{
		{ID: "disc_1", Title: "Existing Task", Description: "dup", Category: discovery.CatRequirement, Observations: []string{}, Confidence: 0.9, Impact: discovery.ImpactHigh, Risk: discovery.RiskMedium, Status: discovery.DiscStatusProposed},
		{ID: "disc_2", Title: "Existing Task duplicate", Description: "sim", Category: discovery.CatRequirement, Observations: []string{}, Confidence: 0.9, Impact: discovery.ImpactHigh, Risk: discovery.RiskMedium, Status: discovery.DiscStatusProposed},
		{ID: "disc_3", Title: "New Item", Description: "new", Category: discovery.CatRequirement, Observations: []string{}, Confidence: 0.9, Impact: discovery.ImpactHigh, Risk: discovery.RiskMedium, Status: discovery.DiscStatusProposed},
	}

	result := discovery.Reconcile(discovered, existingTasks, existingBacklog)

	if len(result.Accepted) != 1 || result.Accepted[0].Title != "New Item" {
		t.Fatalf("expected 1 accepted, got %d: %v", len(result.Accepted), result.Accepted)
	}
	if len(result.Duplicates) != 1 || result.Duplicates[0].Title != "Existing Task" {
		t.Fatalf("expected 1 duplicate, got %d: %v", len(result.Duplicates), result.Duplicates)
	}
	if len(result.Rejected) != 1 || result.Rejected[0].Title != "Existing Task duplicate" {
		t.Fatalf("expected 1 rejected, got %d: %v", len(result.Rejected), result.Rejected)
	}
	if len(result.Conflicts) != 1 {
		t.Fatalf("expected 1 conflict, got %d: %v", len(result.Conflicts), result.Conflicts)
	}
}

func TestSortByPriority(t *testing.T) {
	items := []discovery.BacklogItem{
		{ID: "bl_1", Priority: 3, CreatedAt: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)},
		{ID: "bl_2", Priority: 1, CreatedAt: time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)},
		{ID: "bl_3", Priority: 2, CreatedAt: time.Date(2024, 1, 3, 0, 0, 0, 0, time.UTC)},
		{ID: "bl_4", Priority: 1, CreatedAt: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)},
	}
	discovery.SortByPriority(items)
	if items[0].ID != "bl_4" || items[1].ID != "bl_2" || items[2].ID != "bl_3" || items[3].ID != "bl_1" {
		t.Fatalf("sort order wrong: %v", items)
	}
}

func TestFilterByState(t *testing.T) {
	items := []discovery.BacklogItem{
		{ID: "bl_1", State: discovery.BacklogStateBacklog},
		{ID: "bl_2", State: discovery.BacklogStateReady},
		{ID: "bl_3", State: discovery.BacklogStateCompleted},
	}
	filtered := discovery.FilterByState(items, []string{discovery.BacklogStateBacklog, discovery.BacklogStateReady})
	if len(filtered) != 2 {
		t.Fatalf("expected 2 filtered, got %d", len(filtered))
	}
	filtered = discovery.FilterByState(items, []string{})
	if len(filtered) != 3 {
		t.Fatalf("expected 3 with empty filter, got %d", len(filtered))
	}
}

func TestCoreStateIncludesDiscovery(t *testing.T) {
	st := core.NewState()
	if st.DiscoveryItems == nil {
		t.Fatal("DiscoveryItems map not initialized")
	}
	if st.BacklogItems == nil {
		t.Fatal("BacklogItems map not initialized")
	}
	if st.WorkerProfiles == nil {
		t.Fatal("WorkerProfiles map not initialized")
	}
	if st.Assignments == nil {
		t.Fatal("Assignments map not initialized")
	}
}

func TestDiscoveryItemJSON(t *testing.T) {
	item := discovery.DiscoveryItem{
		ID:           "disc_1",
		Title:        "Test",
		Description:  "Desc",
		Category:     discovery.CatRequirement,
		Observations: []string{"obs1"},
		Confidence:   0.8,
		Impact:       discovery.ImpactHigh,
		Risk:         discovery.RiskMedium,
		Status:       discovery.DiscStatusProposed,
		ProposedAt:   time.Now().UTC(),
		ProposedBy:   "model",
	}
	jsonStr, err := item.ToJSON()
	if err != nil {
		t.Fatalf("to json failed: %v", err)
	}
	if jsonStr == "" {
		t.Fatal("empty json")
	}
	var parsed discovery.DiscoveryItem
	if err := json.Unmarshal([]byte(jsonStr), &parsed); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	if parsed.Title != "Test" {
		t.Fatalf("unmarshal title mismatch: %s", parsed.Title)
	}
}

func TestDiscoveryResultJSON(t *testing.T) {
	result := discovery.DiscoveryResult{
		ProjectID:   "prj_1",
		ModelUsed:   "test-model",
		TokensUsed:  100,
		CostUSD:     0.01,
		CompletedAt: time.Now().UTC(),
		Items: []discovery.DiscoveryItem{
			{ID: "disc_1", Title: "Test", Description: "Desc", Category: discovery.CatRequirement, Observations: []string{}, Confidence: 0.8, Impact: discovery.ImpactHigh, Risk: discovery.RiskMedium, Status: discovery.DiscStatusProposed, ProposedAt: time.Now().UTC(), ProposedBy: "model"},
		},
	}
	jsonStr, err := result.ToJSON()
	if err != nil {
		t.Fatalf("to json failed: %v", err)
	}
	if jsonStr == "" {
		t.Fatal("empty json")
	}
	var parsed discovery.DiscoveryResult
	if err := json.Unmarshal([]byte(jsonStr), &parsed); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	if parsed.ProjectID != "prj_1" {
		t.Fatalf("unmarshal project ID mismatch: %s", parsed.ProjectID)
	}
}

func TestConstants(t *testing.T) {
	if discovery.CatRequirement == "" || discovery.CatDefect == "" || discovery.CatImprovement == "" || discovery.CatIntegration == "" || discovery.CatRisk == "" || discovery.CatTechnicalDebt == "" || discovery.CatDocumentation == "" || discovery.CatTesting == "" || discovery.CatSecurity == "" || discovery.CatPerformance == "" {
		t.Fatal("category constants not all defined")
	}
	if discovery.ImpactLow == "" || discovery.ImpactMedium == "" || discovery.ImpactHigh == "" || discovery.ImpactCritical == "" {
		t.Fatal("impact constants not all defined")
	}
	if discovery.RiskLow == "" || discovery.RiskMedium == "" || discovery.RiskHigh == "" {
		t.Fatal("risk constants not all defined")
	}
	if discovery.DiscStatusProposed == "" || discovery.DiscStatusValidated == "" || discovery.DiscStatusAccepted == "" || discovery.DiscStatusRejected == "" || discovery.DiscStatusDuplicate == "" || discovery.DiscStatusSuperseded == "" {
		t.Fatal("discovery status constants not all defined")
	}
	if discovery.BacklogStateBacklog == "" || discovery.BacklogStateReady == "" || discovery.BacklogStateAssigned == "" || discovery.BacklogStateInProgress == "" || discovery.BacklogStateBlocked == "" || discovery.BacklogStateCompleted == "" || discovery.BacklogStateCancelled == "" {
		t.Fatal("backlog state constants not all defined")
	}
}

func TestReconcileEmptyExistingTitleDoesNotMatchEverything(t *testing.T) {
	existing := []discovery.SimpleTask{{ID: "task_empty", Title: ""}}
	items := []discovery.DiscoveryItem{
		{ID: "d1", Title: "Adding new validation", Description: "d", Category: discovery.CatRequirement, Observations: []string{}, Confidence: 0.8, Impact: discovery.ImpactHigh, Risk: discovery.RiskMedium, Status: discovery.DiscStatusProposed},
	}
	r := discovery.Reconcile(items, existing, nil)
	if len(r.Accepted) != 1 {
		t.Fatalf("empty existing title must not reject real items: accepted=%d rejected=%d", len(r.Accepted), len(r.Rejected))
	}
}

func TestRiskClassMapping(t *testing.T) {
	cases := map[string]string{"LOW": "R1", "MEDIUM": "R2", "HIGH": "R3", "R0": "R0", "R2": "R2", "": "R1"}
	for in, want := range cases {
		if got := discovery.RiskClass(in); got != want {
			t.Fatalf("RiskClass(%q)=%q want %q", in, got, want)
		}
	}
	// Backlog items must carry R-classes; discovery words are rejected.
	item := discovery.BacklogItem{ID: "b", ProjectID: "p", Title: "t", Priority: 1, State: discovery.BacklogStateBacklog, Risk: "HIGH"}
	if err := discovery.ValidateBacklogItem(item); err == nil {
		t.Fatal("HIGH must not be accepted as a backlog risk class")
	}
	item.Risk = "R3"
	if err := discovery.ValidateBacklogItem(item); err != nil {
		t.Fatalf("R3 must be valid: %v", err)
	}
}

func TestReconcileUpdatesInputStatuses(t *testing.T) {
	items := []discovery.DiscoveryItem{
		{ID: "d1", Title: "Existing Task", Description: "d", Category: discovery.CatRequirement, Observations: []string{}, Confidence: 0.9, Impact: discovery.ImpactHigh, Risk: discovery.RiskLow, Status: discovery.DiscStatusProposed},
		{ID: "d2", Title: "Fresh Work", Description: "d", Category: discovery.CatRequirement, Observations: []string{}, Confidence: 0.9, Impact: discovery.ImpactHigh, Risk: discovery.RiskLow, Status: discovery.DiscStatusProposed},
	}
	discovery.Reconcile(items, []discovery.SimpleTask{{ID: "t1", Title: "Existing Task"}}, nil)
	if items[0].Status != discovery.DiscStatusDuplicate || items[1].Status != discovery.DiscStatusAccepted {
		t.Fatalf("reconcile must persist statuses on the input slice: %+v", items)
	}
}
