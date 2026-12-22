// Package decomposition implements the deterministic core of PDP — Project
// Decomposition & Parallelization: structural analysis of subprojects,
// independence classification, integration ordering, and parallel execution
// grouping. It analyzes what exists; it does not invent subprojects (the
// generative path awaits the model router and is not claimed).
package decomposition

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"praxion/internal/core"
)

// SubprojectAnalysis is the derived, evidence-based view of one subproject.
type SubprojectAnalysis struct {
	ID             string              `json:"id"`
	Name           string              `json:"name"`
	DerivedStatus  string              `json:"derived_status"` // PLANNED / IN_PROGRESS / BLOCKED / COMPLETED
	Tasks          int                 `json:"tasks"`
	CompletedTasks int                 `json:"completed_tasks"`
	Couplings      map[string][]string `json:"couplings"` // other subproject ID -> classifications
	Contract       string              `json:"contract"`
	Acceptance     string              `json:"acceptance"`
}

// DecompositionReport is the full PDP analysis of a project's structure.
type DecompositionReport struct {
	ProjectID        string               `json:"project_id"`
	Subprojects      []SubprojectAnalysis `json:"subprojects"`
	IntegrationOrder []string             `json:"integration_order"` // dependency-respecting
	ParallelGroups   [][]string           `json:"parallel_groups"`   // concurrently startable groups
	Findings         []string             `json:"findings"`          // honest issues discovered
}

// classifications between a pair of subprojects.
const (
	Dependent          = "dependent"           // one requires the other
	ResourceCoupled    = "resource-coupled"    // share declared resources
	WorkspaceCoupled   = "workspace-coupled"   // task workspaces overlap
	IntegrationCoupled = "integration-coupled" // cross-subproject task dependencies
	Independent        = "independent"
)

// Analyze derives the decomposition report from actual task and subproject
// state. Derived statuses are computed, never stored, so they can never be
// stale relative to the tasks they summarize.
func Analyze(st core.State, projectID string) (DecompositionReport, error) {
	if _, ok := st.Projects[projectID]; !ok {
		return DecompositionReport{}, fmt.Errorf("project %s not found", projectID)
	}
	report := DecompositionReport{ProjectID: projectID, IntegrationOrder: []string{}}

	// Collect subprojects and their tasks.
	subIDs := []string{}
	subs := map[string]core.Subproject{}
	tasksOf := map[string][]core.Task{}
	for id, sp := range st.Subprojects {
		if sp.ProjectID != projectID {
			continue
		}
		subs[id] = sp
		subIDs = append(subIDs, id)
		tasksOf[id] = []core.Task{}
	}
	sort.Strings(subIDs)

	// Task-level cross-subproject dependencies (edges for integration order).
	crossDeps := map[string]string{} // taskID -> subprojectID of dependency
	var unassigned []core.Task
	for _, t := range st.Tasks {
		if t.ProjectID != projectID {
			continue
		}
		if t.SubprojectID == "" || !contains(subIDs, t.SubprojectID) {
			unassigned = append(unassigned, t)
			continue
		}
		tasksOf[t.SubprojectID] = append(tasksOf[t.SubprojectID], t)
	}
	if len(unassigned) > 0 {
		report.Findings = append(report.Findings,
			fmt.Sprintf("%d task(s) belong to no subproject — assign them before parallel planning", len(unassigned)))
	}

	// Coupling classification per ordered pair.
	edges := map[string]map[string]bool{} // A -> set of B it depends on
	for _, a := range subIDs {
		edges[a] = map[string]bool{}
		for _, d := range subs[a].Dependencies {
			if contains(subIDs, d) {
				edges[a][d] = true
			} else {
				report.Findings = append(report.Findings,
					fmt.Sprintf("subproject %s depends on unknown subproject %s", a, d))
			}
		}
	}
	for _, t := range st.Tasks {
		if t.ProjectID != projectID || t.SubprojectID == "" || !contains(subIDs, t.SubprojectID) {
			continue
		}
		for _, dep := range t.Dependencies {
			dt, ok := st.Tasks[dep]
			if !ok || dt.ProjectID != projectID || dt.SubprojectID == "" {
				continue
			}
			if dt.SubprojectID != t.SubprojectID {
				edges[t.SubprojectID][dt.SubprojectID] = true
				crossDeps[t.ID] = dt.SubprojectID
			}
		}
	}

	analyses := make([]SubprojectAnalysis, 0, len(subIDs))
	for _, id := range subIDs {
		a := SubprojectAnalysis{
			ID: id, Name: subs[id].Name, Couplings: map[string][]string{},
			Contract: subs[id].Contract, Acceptance: subs[id].Acceptance,
			Tasks: len(tasksOf[id]),
		}
		a.DerivedStatus = deriveStatus(tasksOf[id])
		for _, t := range tasksOf[id] {
			if t.State == "COMPLETED" || t.State == "CANCELLED" {
				a.CompletedTasks++
			}
		}
		analyses = append(analyses, a)
	}

	// Pairwise coupling.
	for i, ai := range subIDs {
		for j, aj := range subIDs {
			if i == j {
				continue
			}
			classes := pairCouplings(tasksOf[ai], tasksOf[aj], edges[ai][aj], edges[aj][ai])
			if len(classes) > 0 {
				aiIdx := index(analyses, ai)
				analyses[aiIdx].Couplings[aj] = classes
			}
		}
	}

	// Integration order: topological over subproject edges, stable by name.
	order, cyclic := topoSort(subIDs, edges)
	if cyclic {
		report.Findings = append(report.Findings, "subproject dependency cycle detected — integration order undefined")
	}
	report.IntegrationOrder = order

	// Parallel groups: Kahn levels over the same edges.
	report.ParallelGroups = kahnLevels(subIDs, edges)

	// Honest findings.
	for _, id := range subIDs {
		if len(tasksOf[id]) == 0 {
			report.Findings = append(report.Findings,
				fmt.Sprintf("subproject %s has no tasks — decomposition is structural, not executable", id))
		}
		if subs[id].Contract == "" {
			for _, other := range subIDs {
				if other == id {
					continue
				}
				if edges[id][other] || edges[other][id] {
					report.Findings = append(report.Findings,
						fmt.Sprintf("dependent subprojects %s and %s have no recorded contract on %s — define the interface before parallel work", id, other, id))
					break
				}
			}
		}
		if subs[id].Acceptance == "" && len(tasksOf[id]) > 0 {
			report.Findings = append(report.Findings,
				fmt.Sprintf("subproject %s has tasks but no acceptance criteria", id))
		}
	}
	sort.Strings(report.Findings)
	report.Subprojects = analyses
	return report, nil
}

// deriveStatus computes a subproject status from its actual tasks.
func deriveStatus(tasks []core.Task) string {
	if len(tasks) == 0 {
		return "PLANNED"
	}
	completed, active, stuck := 0, 0, 0
	for _, t := range tasks {
		switch t.State {
		case "COMPLETED", "CANCELLED":
			completed++
		case "ASSIGNED", "RUNNING", "REVIEW_REQUIRED", "INTEGRATION_REQUIRED":
			active++
		case "FAILED", "BLOCKED", "WAITING":
			stuck++
		}
	}
	switch {
	case completed == len(tasks):
		return "COMPLETED"
	case stuck > 0:
		return "BLOCKED"
	case active > 0 || completed > 0:
		// started but not currently executing: some work done, more pending
		return "IN_PROGRESS"
	default:
		return "PLANNED"
	}
}

func pairCouplings(ta, tb []core.Task, aDependsB, bDependsA bool) []string {
	var classes []string
	if aDependsB || bDependsA {
		classes = append(classes, Dependent)
	}
	for _, x := range ta {
		for _, y := range tb {
			if len(x.Resources) > 0 && shares(x.Resources, y.Resources) {
				classes = append(classes, ResourceCoupled)
			}
			if workspaceOverlap(x.Workspace, y.Workspace) {
				classes = append(classes, WorkspaceCoupled)
			}
			for _, d := range x.Dependencies {
				if d == y.ID {
					classes = append(classes, IntegrationCoupled)
				}
			}
			for _, d := range y.Dependencies {
				if d == x.ID {
					classes = append(classes, IntegrationCoupled)
				}
			}
		}
	}
	return dedupe(classes)
}

func workspaceOverlap(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return a == b || strings.HasPrefix(a, b+string(filepath.Separator)) || strings.HasPrefix(b, a+string(filepath.Separator))
}

func topoSort(ids []string, edges map[string]map[string]bool) ([]string, bool) {
	indeg := map[string]int{}
	for _, id := range ids {
		indeg[id] = 0
	}
	for _, id := range ids {
		indeg[id] = len(edges[id])
	}
	var order []string
	queue := []string{}
	for _, id := range ids {
		if indeg[id] == 0 {
			queue = append(queue, id)
		}
	}
	for len(queue) > 0 {
		sort.Strings(queue)
		n := queue[0]
		queue = queue[1:]
		order = append(order, n)
		for _, m := range ids {
			if edges[m][n] {
				indeg[m]--
				if indeg[m] == 0 {
					queue = append(queue, m)
				}
			}
		}
	}
	if len(order) != len(ids) {
		// cyclic: append remaining sorted for a deterministic, honest partial order
		var rest []string
		for _, id := range ids {
			if !contains(order, id) {
				rest = append(rest, id)
			}
		}
		sort.Strings(rest)
		return append(order, rest...), true
	}
	return order, false
}

func kahnLevels(ids []string, edges map[string]map[string]bool) [][]string {
	remaining := map[string]bool{}
	for _, id := range ids {
		remaining[id] = true
	}
	var groups [][]string
	for len(remaining) > 0 {
		var level []string
		for _, id := range ids {
			if !remaining[id] {
				continue
			}
			blocked := false
			for dep := range edges[id] {
				if remaining[dep] {
					blocked = true
					break
				}
			}
			if !blocked {
				level = append(level, id)
			}
		}
		if len(level) == 0 {
			// cycle: everything left is mutually blocked — report as one group
			var rest []string
			for _, id := range ids {
				if remaining[id] {
					rest = append(rest, id)
				}
			}
			sort.Strings(rest)
			groups = append(groups, rest)
			return groups
		}
		sort.Strings(level)
		groups = append(groups, level)
		for _, id := range level {
			delete(remaining, id)
		}
	}
	return groups
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func index(a []SubprojectAnalysis, id string) int {
	for i := range a {
		if a[i].ID == id {
			return i
		}
	}
	return -1
}

func shares(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if x == y {
				return true
			}
		}
	}
	return false
}

func dedupe(s []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, v := range s {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}
