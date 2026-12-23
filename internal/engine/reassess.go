package engine

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"praxion/internal/core"
)

// Reassessment is the deterministic result of reconciling requirements,
// problems, tasks and eligibility for one project.
type Reassessment struct {
	ProjectID      string            `json:"project_id"`
	At             time.Time         `json:"at"`
	Materialized   []string          `json:"materialized_tasks"`
	Executable     []string          `json:"executable_tasks"`
	Waiting        []string          `json:"waiting_tasks"`
	Blocked        map[string]string `json:"blocked_reasons"`
	UnlinkedReq    []string          `json:"unlinked_requirements"`
	OpenProblems   int               `json:"open_problems"`
	Actionable     bool              `json:"actionable"`
	Complete       bool              `json:"complete"`
	Recommendation string            `json:"recommendation"`
}

// ReassessProject reconciles a project's backlog and reports whether useful
// work is actionable. Requirements that declare an execution command are
// materialized into linked READY Tasks exactly once; already linked or
// unlinked requirements without a command are reported, never invented.
func (e Engine) ReassessProject(projectID, reason string) (Reassessment, error) {
	res := Reassessment{ProjectID: projectID, At: time.Now().UTC(), Blocked: map[string]string{}}
	st, _, err := e.Store.Load()
	if err != nil {
		return res, err
	}
	p, ok := st.Projects[projectID]
	if !ok {
		return res, fmt.Errorf("project %s not found", projectID)
	}
	// Operating modes gate mutations: OBSERVE/PLAN/REVIEW/RECOVERY do not
	// materialize tasks (reassessment still reports state read-only).
	allowWork := modeAllowsWork(core.EffectiveMode(p))
	// Materialize actionable requirements (explicit command, no linked task).
	type pending struct {
		reqID, title string
		cmd, verify  []string
	}
	var todo []pending
	if allowWork {
		for _, r := range st.Requirements {
			if r.ProjectID != projectID || r.TaskID != "" || len(r.Command) == 0 {
				continue
			}
			todo = append(todo, pending{r.ID, r.Description, r.Command, r.Verify})
		}
	}
	sort.Slice(todo, func(i, j int) bool { return todo[i].reqID < todo[j].reqID })
	for _, pn := range todo {
		var taskID string
		uerr := e.Store.Update("RequirementMaterialized", func(s *core.State) error {
			req, ok := s.Requirements[pn.reqID]
			if !ok || req.TaskID != "" || len(req.Command) == 0 {
				return nil
			}
			now := time.Now().UTC()
			tid := core.ID("task")
			t := core.Task{
				ID: tid, ProjectID: projectID, Title: pn.title,
				State: "DRAFT", Risk: "R1", Mode: "process", Command: pn.cmd, Verify: pn.verify,
				TimeoutSeconds: 600, MaxRetries: e.Cfg.MaxRetries, Priority: 2,
				Workspace: materializedWorkspace(p.Workspace, e.CircularRoot(), tid),
				Reason:    "materialized from requirement " + req.ID,
			}
			if err := core.Transition(&t, "READY"); err != nil {
				return err
			}
			s.Tasks[t.ID] = t
			req.TaskID = t.ID
			s.Requirements[req.ID] = req
			taskID = t.ID
			_ = now
			return core.Validate(*s)
		})
		if uerr != nil {
			return res, fmt.Errorf("materialize requirement %s: %w", pn.reqID, uerr)
		}
		if taskID != "" {
			res.Materialized = append(res.Materialized, taskID)
		}
	}
	// Materialize declared-actionable problems (explicit command, no linked
	// task) into linked READY tasks exactly once. Problems without a command
	// remain reported, never invented into work.
	st, _, err = e.Store.Load()
	if err != nil {
		return res, err
	}
	type pwork struct {
		id, title   string
		cmd, verify []string
		risk        string
		priority    int
	}
	var ptodo []pwork
	for _, pr := range st.Problems {
		if !allowWork || pr.ProjectID != projectID || pr.TaskID != "" || len(pr.Command) == 0 {
			continue
		}
		switch pr.Status {
		case core.ProblemDiscovered, core.ProblemAssessed, core.ProblemReady:
		default:
			continue
		}
		ptodo = append(ptodo, pwork{pr.ID, pr.Title, pr.Command, pr.Verify, pr.Risk, pr.Priority})
	}
	sort.Slice(ptodo, func(i, j int) bool { return ptodo[i].id < ptodo[j].id })
	for _, pw := range ptodo {
		var taskID string
		uerr := e.Store.Update("ProblemMaterialized", func(s *core.State) error {
			pr, ok := s.Problems[pw.id]
			if !ok || pr.TaskID != "" || len(pr.Command) == 0 {
				return nil
			}
			risk := pw.risk
			if risk == "" {
				risk = "R1"
			}
			priority := pw.priority
			if priority == 0 {
				priority = 2
			}
			tid := core.ID("task")
			t := core.Task{
				ID: tid, ProjectID: projectID, Title: pw.title,
				State: "DRAFT", Risk: risk, Mode: "process", Command: pw.cmd, Verify: pw.verify,
				TimeoutSeconds: 600, MaxRetries: e.Cfg.MaxRetries, Priority: priority,
				Workspace: materializedWorkspace(p.Workspace, e.CircularRoot(), tid),
				Reason:    "materialized from problem " + pr.ID,
			}
			if err := core.Transition(&t, "READY"); err != nil {
				return err
			}
			if err := core.TransitionProblem(&pr, core.ProblemReady); err != nil {
				return err
			}
			s.Tasks[t.ID] = t
			pr.TaskID = t.ID
			s.Problems[pr.ID] = pr
			taskID = t.ID
			return core.Validate(*s)
		})
		if uerr != nil {
			return res, fmt.Errorf("materialize problem %s: %w", pw.id, uerr)
		}
		if taskID != "" {
			res.Materialized = append(res.Materialized, taskID)
		}
	}
	st, _, err = e.Store.Load()
	if err != nil {
		return res, err
	}
	// Eligibility is evaluated as if resumption were granted: no-progress
	// termination must not itself hide executable work during reassessment.
	planState := st
	if cur, ok := st.Projects[projectID]; ok && cur.Development == "STOPPED" {
		planState = st
		cur.Development = "ACTIVE"
		cur.Execution = "WAITING"
		if planState.Projects == nil {
			planState.Projects = map[string]core.Project{}
		}
		planState.Projects = map[string]core.Project{}
		for k, v := range st.Projects {
			planState.Projects[k] = v
		}
		planState.Projects[projectID] = cur
	}
	plan, perr := e.ComputePlan(planState, projectID)
	if perr != nil {
		return res, perr
	}
	res.Executable = plan.Executable
	res.Waiting = plan.Waiting
	res.Blocked = plan.Blocked
	for _, r := range st.Requirements {
		if r.ProjectID == projectID && r.TaskID == "" {
			res.UnlinkedReq = append(res.UnlinkedReq, r.ID)
		}
	}
	sort.Strings(res.UnlinkedReq)
	for _, pr := range st.Problems {
		if pr.ProjectID == projectID && (pr.Status == core.ProblemDiscovered || pr.Status == core.ProblemReady || pr.Status == core.ProblemAssessed) {
			res.OpenProblems++
		}
	}
	res.Actionable = len(res.Executable) > 0
	// Completion is based on explicit acceptance, never on lack of work.
	res.Complete = p.Acceptance == "ACCEPTED"
	switch {
	case res.Complete:
		res.Recommendation = "project is ACCEPTED; no further execution required"
	case len(res.Executable) > 0:
		res.Recommendation = fmt.Sprintf("%d executable task(s) ready for scheduling", len(res.Executable))
	case len(res.Waiting) > 0:
		res.Recommendation = fmt.Sprintf("%d task(s) waiting on cooldown, dependencies or approval; no task is executable now", len(res.Waiting))
	case len(res.Blocked) > 0:
		reasons := map[string]int{}
		for _, r := range res.Blocked {
			reasons[r]++
		}
		keys := make([]string, 0, len(reasons))
		for k := range reasons {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s (x%d)", k, reasons[k]))
		}
		res.Recommendation = "no executable task; blockers: " + strings.Join(parts, "; ")
	case len(res.UnlinkedReq) > 0:
		res.Recommendation = fmt.Sprintf("no executable task; %d requirement(s) have no linked task or execution command", len(res.UnlinkedReq))
	default:
		res.Recommendation = "no actionable work found after reconciling requirements, problems and tasks"
	}
	// Persist the reassessment result on the project for diagnostics.
	_ = e.Store.Update("ProjectReassessed", func(s *core.State) error {
		pj := s.Projects[projectID]
		at := res.At
		pj.LastReassessAt = &at
		pj.ReassessResult = res.Recommendation
		s.Projects[projectID] = pj
		return nil
	})
	_ = reason
	return res, nil
}

// materializedWorkspace picks the project workspace when configured, else a
// durable per-task workspace under the Praxion root.
func materializedWorkspace(projectWorkspace, root, taskID string) string {
	if projectWorkspace != "" {
		return projectWorkspace
	}
	return filepath.Join(root, ".praxion", "workspaces", taskID)
}
