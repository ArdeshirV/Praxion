// Package integration implements the Integration Coordinator and acceptance
// management (roadmap M7, spec §18). Acceptance states remain distinct:
// implemented (tasks complete) != verified (evidence) != integrated (subproject
// validated) != accepted (project-level, human authority recorded).
package integration

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"praxion/internal/core"
	"praxion/internal/engine"
)

// Validation is the project-wide pre-acceptance check result.
type Validation struct {
	ProjectID       string            `json:"project_id"`
	Ready           bool              `json:"ready_for_acceptance"`
	Subprojects     []SubprojectCheck `json:"subprojects"`
	IncompleteTasks []string          `json:"incomplete_tasks"`
	Findings        []string          `json:"findings"`
}

type SubprojectCheck struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Integration  string `json:"integration"`
	Tasks        int    `json:"tasks"`
	Completed    int    `json:"completed"`
	Cancelled    int    `json:"cancelled"`
	WithEvidence int    `json:"with_evidence"`
}

// ValidateProject checks the integration and acceptance prerequisites against
// actual task and evidence records.
func ValidateProject(st core.State, projectID string) Validation {
	v := Validation{ProjectID: projectID, IncompleteTasks: []string{}}
	subIDs := []string{}
	for id, sp := range st.Subprojects {
		if sp.ProjectID == projectID {
			subIDs = append(subIDs, id)
		}
	}
	sort.Strings(subIDs)

	hasEvidence := map[string]bool{}
	integratedEvidence := map[string]bool{}
	for _, ev := range st.Evidence {
		if ev.ProjectID == projectID && ev.Outcome == "PASS" {
			hasEvidence[ev.TaskID] = true
			if ev.SubprojectID != "" {
				integratedEvidence[ev.SubprojectID] = true
			}
		}
	}

	ready := true
	for _, id := range subIDs {
		sp := st.Subprojects[id]
		check := SubprojectCheck{ID: id, Name: sp.Name, Integration: sp.Integration}
		for _, t := range st.Tasks {
			if t.ProjectID != projectID || t.SubprojectID != id {
				continue
			}
			check.Tasks++
			switch t.State {
			case "COMPLETED":
				check.Completed++
				if hasEvidence[t.ID] {
					check.WithEvidence++
				} else {
					v.Findings = append(v.Findings, fmt.Sprintf("task %s completed without PASS evidence", t.ID))
				}
			case "CANCELLED":
				// cancelled tasks are excluded from completion requirements
				check.Cancelled++
			default:
				v.IncompleteTasks = append(v.IncompleteTasks, t.ID+": "+t.State)
			}
		}
		if check.Integration != "INTEGRATED" {
			ready = false
			v.Findings = append(v.Findings, fmt.Sprintf("subproject %s (%s) is %s: not integrated", id, sp.Name, sp.Integration))
		} else if !integratedEvidence[id] {
			ready = false
			v.Findings = append(v.Findings, fmt.Sprintf("subproject %s (%s) is INTEGRATED without integration evidence", id, sp.Name))
		} else {
			for _, depID := range sp.Dependencies {
				dep, ok := st.Subprojects[depID]
				if !ok || dep.ProjectID != projectID || dep.Integration != "INTEGRATED" {
					ready = false
					v.Findings = append(v.Findings, fmt.Sprintf("subproject %s is integrated before its dependency %s", id, depID))
				}
			}
		}
		if check.Tasks == 0 {
			ready = false
			v.Findings = append(v.Findings, fmt.Sprintf("subproject %s (%s) has no tasks", id, sp.Name))
		}
		if check.Completed+check.Cancelled < check.Tasks {
			ready = false
		}
		v.Subprojects = append(v.Subprojects, check)
	}
	if len(v.IncompleteTasks) > 0 {
		ready = false
	}
	for _, t := range st.Tasks {
		if t.ProjectID != projectID || t.SubprojectID != "" {
			continue
		}
		switch t.State {
		case "COMPLETED":
			if !hasEvidence[t.ID] {
				ready = false
				v.Findings = append(v.Findings, fmt.Sprintf("task %s completed without PASS evidence", t.ID))
			}
		case "CANCELLED":
		default:
			v.IncompleteTasks = append(v.IncompleteTasks, t.ID+": "+t.State+" (no subproject)")
			ready = false
		}
	}
	// A project with no recorded work cannot be accepted: an empty project is
	// not evidence of completed, integrated work.
	hasAnyTask := false
	for _, t := range st.Tasks {
		if t.ProjectID == projectID {
			hasAnyTask = true
			break
		}
	}
	if !hasAnyTask {
		ready = false
		v.Findings = append(v.Findings, "project has no recorded tasks; acceptance requires completed, evidenced work")
	}
	// Open CRITICAL problems block acceptance readiness: an acceptance claim
	// with an unresolved critical defect would be dishonest.
	for _, pb := range st.Problems {
		if pb.ProjectID != projectID {
			continue
		}
		if strings.EqualFold(pb.Severity, "CRITICAL") &&
			pb.Status != core.ProblemResolved && pb.Status != core.ProblemVerified &&
			pb.Status != core.ProblemRejected && pb.Status != core.ProblemWontFix {
			ready = false
			v.Findings = append(v.Findings, fmt.Sprintf("open critical problem %s: %s (%s)", pb.ID, pb.Title, pb.Status))
		}
	}
	sort.Strings(v.IncompleteTasks)
	sort.Strings(v.Findings)
	v.Ready = ready
	return v
}

// IntegrateSubproject records evidence-backed integration of a subproject.
// Requirements: the subproject exists in the project, has at least one task,
// every task in it is COMPLETED (or CANCELLED), and every COMPLETED task has
// PASS evidence. It records E2 evidence and the journal event.
func IntegrateSubproject(store core.Store, projectID, subprojectID string) (string, error) {
	var evidenceID string
	err := store.Update("SubprojectIntegrated", func(st *core.State) error {
		sp, ok := st.Subprojects[subprojectID]
		if !ok || sp.ProjectID != projectID {
			return fmt.Errorf("subproject %s not in project %s", subprojectID, projectID)
		}
		project, okp := st.Projects[projectID]
		if !okp {
			return fmt.Errorf("project %s not found", projectID)
		}
		if project.Acceptance == "ACCEPTED" {
			return fmt.Errorf("project %s is already ACCEPTED; integration is frozen", projectID)
		}
		if sp.Integration == "INTEGRATED" {
			return fmt.Errorf("subproject %s is already INTEGRATED", subprojectID)
		}
		hasEvidence := map[string]bool{}
		for _, ev := range st.Evidence {
			if ev.ProjectID == projectID && ev.Outcome == "PASS" {
				hasEvidence[ev.TaskID] = true
			}
		}
		total, completed := 0, 0
		var unfinished []string
		for _, t := range st.Tasks {
			if t.ProjectID != projectID || t.SubprojectID != subprojectID {
				continue
			}
			total++
			switch t.State {
			case "COMPLETED":
				completed++
				if !hasEvidence[t.ID] {
					unfinished = append(unfinished, t.ID+" (no PASS evidence)")
				}
			case "CANCELLED":
			default:
				unfinished = append(unfinished, t.ID+" ("+t.State+")")
			}
		}
		for _, depID := range sp.Dependencies {
			dep, ok := st.Subprojects[depID]
			if !ok || dep.ProjectID != projectID {
				return fmt.Errorf("subproject %s depends on unknown subproject %s", subprojectID, depID)
			}
			if dep.Integration != "INTEGRATED" {
				return fmt.Errorf("subproject %s depends on %s which is %s: integrate the dependency first", subprojectID, depID, dep.Integration)
			}
		}
		if total == 0 {
			return fmt.Errorf("subproject %s has no tasks: nothing to integrate", subprojectID)
		}
		if len(unfinished) > 0 {
			return fmt.Errorf("subproject %s cannot integrate; unfinished: %v", subprojectID, unfinished)
		}
		ev := core.Evidence{
			ID: core.ID("ev"), ProjectID: projectID, SubprojectID: subprojectID,
			Claim:  fmt.Sprintf("All %d task(s) of subproject %s completed with passing evidence", completed, sp.Name),
			Source: "integration coordinator: subproject " + subprojectID, Level: "E2",
			Outcome: "PASS", Classification: "VERIFIED",
			Environment: "praxion-integration", Limitations: "task-level evidence checked; interface compatibility verified only by task verify commands",
			At: time.Now().UTC(),
		}
		ev.Digest = engine.EvidenceDigest(ev)
		st.Evidence[ev.ID] = ev
		evidenceID = ev.ID
		sp.Integration = "INTEGRATED"
		st.Subprojects[subprojectID] = sp
		return nil
	})
	return evidenceID, err
}

// AcceptProject records project-level acceptance. It is only possible when
// ValidateProject is fully satisfied; the acceptance itself is a human
// authority decision recorded with evidence, not inferred from activity.
func AcceptProject(store core.Store, projectID string) (string, error) {
	var evidenceID string
	err := store.Update("ProjectAccepted", func(st *core.State) error {
		p, ok := st.Projects[projectID]
		if !ok {
			return fmt.Errorf("project %s not found", projectID)
		}
		if p.Acceptance == "ACCEPTED" {
			return fmt.Errorf("project %s is already ACCEPTED", projectID)
		}
		v := ValidateProject(*st, projectID)
		if !v.Ready {
			return fmt.Errorf("project cannot be accepted: %d incomplete task(s), findings: %v", len(v.IncompleteTasks), v.Findings)
		}
		ev := core.Evidence{
			ID: core.ID("ev"), ProjectID: projectID,
			Claim:  "Project acceptance criteria satisfied for all integrated subprojects at this revision",
			Source: "acceptance manager: project " + p.Name, Level: "E2",
			Outcome: "PASS", Classification: "VERIFIED",
			Environment: "praxion-acceptance",
			Limitations: "acceptance recorded on the basis of recorded task evidence; domain/real-world acceptance remains human authority",
			At:          time.Now().UTC(),
		}
		ev.Digest = engine.EvidenceDigest(ev)
		st.Evidence[ev.ID] = ev
		evidenceID = ev.ID
		p.Acceptance = "ACCEPTED"
		st.Projects[projectID] = p
		return nil
	})
	return evidenceID, err
}

// Health is a single project health summary combining tasks, evidence,
// problems and budget state. It is derived from persisted state only.
type Health struct {
	ProjectID      string              `json:"project_id"`
	Name           string              `json:"name"`
	Development    string              `json:"development"`
	Acceptance     string              `json:"acceptance"`
	Execution      string              `json:"execution"`
	ReadyForAccept bool                `json:"ready_for_acceptance"`
	TaskStates     map[string]int      `json:"task_states"`
	Incomplete     []string            `json:"incomplete_tasks"`
	Evidence       map[string]int      `json:"evidence_outcomes"`
	Problems       core.ProblemSummary `json:"problems"`
	Budget         BudgetHealth        `json:"budget"`
	Progress       int                 `json:"progress"`
	NoProgress     int                 `json:"no_progress"`
	StopReason     string              `json:"stop_reason,omitempty"`
	ResumeReason   string              `json:"resume_reason,omitempty"`
	ReassessResult string              `json:"reassess_result,omitempty"`
	Blocked        []string            `json:"blocked"`
	Findings       []string            `json:"findings"`
}

// BudgetHealth describes the project budget posture.
type BudgetHealth struct {
	BudgetUSD    float64 `json:"budget_usd"`
	SpentUSD     float64 `json:"spent_usd"`
	ReservedUSD  float64 `json:"reserved_usd"`
	RemainingUSD float64 `json:"remaining_usd"`
	Exhausted    bool    `json:"exhausted"`
}

// ComputeHealth builds the project health summary.
func ComputeHealth(store core.Store, projectID string) (Health, error) {
	st, _, err := store.Load()
	if err != nil {
		return Health{}, err
	}
	p, ok := st.Projects[projectID]
	if !ok {
		return Health{}, fmt.Errorf("project %s not found", projectID)
	}
	h := Health{
		ProjectID: projectID, Name: p.Name,
		Development: p.Development, Acceptance: p.Acceptance, Execution: p.Execution,
		TaskStates: map[string]int{}, Evidence: map[string]int{},
		Progress: p.Progress, NoProgress: p.NoProgress,
		StopReason: p.StopReason, ResumeReason: p.ResumeReason, ReassessResult: p.ReassessResult,
		Incomplete: []string{}, Blocked: []string{}, Findings: []string{},
	}
	for _, t := range st.Tasks {
		if t.ProjectID != projectID {
			continue
		}
		h.TaskStates[t.State]++
		if t.State != "COMPLETED" && t.State != "CANCELLED" {
			h.Incomplete = append(h.Incomplete, t.ID+": "+t.State)
		}
		if t.State == "BLOCKED" || t.State == "FAILED" {
			h.Blocked = append(h.Blocked, t.ID+": "+t.Reason)
		}
	}
	for _, ev := range st.Evidence {
		if ev.ProjectID == projectID {
			h.Evidence[ev.Outcome]++
		}
	}
	sort.Strings(h.Incomplete)
	sort.Strings(h.Blocked)
	v := ValidateProject(st, projectID)
	h.ReadyForAccept = v.Ready
	h.Findings = v.Findings
	sum, err := store.ProblemsSummary(projectID)
	if err != nil {
		return Health{}, err
	}
	h.Problems = sum
	b := BudgetHealth{BudgetUSD: p.BudgetUSD, SpentUSD: p.SpentUSD, ReservedUSD: p.ReservedUSD}
	if p.BudgetUSD > 0 {
		b.RemainingUSD = p.BudgetUSD - p.SpentUSD - p.ReservedUSD
		b.Exhausted = p.SpentUSD+p.ReservedUSD >= p.BudgetUSD
	}
	h.Budget = b
	return h, nil
}
