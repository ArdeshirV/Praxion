// Package api exposes Praxion operations over a local REST+JSON interface.
//
// The API is a thin, authorized surface over the same deterministic core the
// CLI uses: every mutation goes through the journaled store and the same
// governance (state machine, dependency validation, risk policy). The API
// never bypasses UREP rules.
package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"praxion/internal/apirouter"
	"praxion/internal/circular"
	"praxion/internal/core"
	"praxion/internal/decomposition"
	"praxion/internal/discovery"
	"praxion/internal/engine"
	"praxion/internal/integration"
	"praxion/internal/models"
)

type runningTask struct {
	cancel context.CancelFunc
	done   chan struct{}
}

type Server struct {
	Store        core.Store
	Cfg          engine.Config
	Root         string // workspace root, for resolving relative task workspaces
	Router       *models.Router
	APIRouter    *apirouter.Router
	APIRouterErr error

	token   string     // optional bearer token; empty = local unauthenticated
	mu      sync.Mutex // serializes execution cycles per server instance
	mux     *http.ServeMux
	runMu   sync.Mutex
	running map[string]*runningTask // taskID -> live executor in this process
}

// taskContext registers a cancellable context for a dispatched task so
// POST /executions/{id}/cancel can reach the real subprocess. done closes after
// the executor has persisted the final state.
func (s *Server) taskContext(ctx context.Context, taskID string) (context.Context, context.CancelFunc) {
	c, cancel := context.WithCancel(ctx)
	rt := &runningTask{cancel: cancel, done: make(chan struct{})}
	s.runMu.Lock()
	if s.running == nil {
		s.running = map[string]*runningTask{}
	}
	s.running[taskID] = rt
	s.runMu.Unlock()
	return c, func() {
		s.runMu.Lock()
		if s.running[taskID] == rt {
			delete(s.running, taskID)
		}
		s.runMu.Unlock()
		close(rt.done)
		cancel()
	}
}

func (s *Server) engine() engine.Engine {
	return engine.Engine{
		Store: s.Store, Cfg: s.Cfg, Router: s.Router, TaskContext: s.taskContext,
		APIRouter: s.APIRouter, APIRouterErr: s.APIRouterErr,
		SkillRoots: []string{
			filepath.Join(s.Root, "skills"),
			filepath.Join(s.Root, ".praxion", "skills"),
		},
	}
}

func New(store core.Store, cfg engine.Config, root string) *Server {
	s := &Server{Store: store, Cfg: cfg, Root: root, token: os.Getenv("PRAXION_API_TOKEN")}

	// Load model router from workspace config
	modelsPath := filepath.Join(root, ".praxion", "models.json")
	if b, err := os.ReadFile(modelsPath); err == nil {
		var cfg models.Config
		if err := json.Unmarshal(b, &cfg); err == nil {
			if r, err := models.NewRouter(cfg); err == nil {
				r.Secrets = models.SecretsFile{Path: filepath.Join(root, ".praxion", "secrets.json")}
				s.Router = r
			}
		}
	}

	if res, rerr := apirouter.ResolveConfig(root); rerr == nil && res.Scope != "none" {
		sysPath, _ := apirouter.SystemExperiencePath()
		projExp := &apirouter.Experience{Path: apirouter.ProjectExperiencePath(root)}
		sysExp := &apirouter.Experience{Path: sysPath}
		if ar, aerr := apirouter.New(res.Config, res.Scope, projExp, sysExp, projExp); aerr == nil {
			s.APIRouter = ar
		} else {
			s.APIRouterErr = aerr
		}
	} else if rerr != nil {
		s.APIRouterErr = rerr
	}

	m := http.NewServeMux()
	m.HandleFunc("GET /health", s.health)
	m.HandleFunc("GET /capabilities", s.capabilities)
	m.HandleFunc("POST /projects", s.createProject)
	m.HandleFunc("GET /projects", s.listProjects)
	m.HandleFunc("GET /projects/{id}", s.getProject)
	m.HandleFunc("GET /projects/{id}/status", s.projectStatus)
	m.HandleFunc("GET /projects/{id}/health", s.projectHealth)
	m.HandleFunc("GET /projects/{id}/tasks", s.projectTasks)
	m.HandleFunc("GET /projects/{id}/plan", s.projectPlan)
	m.HandleFunc("GET /projects/{id}/evidence", s.projectEvidence)
	m.HandleFunc("GET /projects/{id}/decompose", s.projectDecompose)
	m.HandleFunc("GET /projects/{id}/validate", s.projectValidate)
	m.HandleFunc("POST /projects/{id}/accept", s.projectAccept)
	m.HandleFunc("POST /subprojects/{id}/integrate", s.subprojectIntegrate)
	m.HandleFunc("POST /projects/{id}/inspect", s.projectInspectWorkspace)
	m.HandleFunc("POST /projects/{id}/verify-workspace", s.projectVerifyWorkspace)
	m.HandleFunc("POST /tasks", s.createTask)
	m.HandleFunc("GET /tasks/{id}", s.getTask)
	m.HandleFunc("POST /tasks/{id}/state", s.taskState)
	m.HandleFunc("POST /tasks/{id}/approve", s.approveTask)
	m.HandleFunc("POST /approvals/{id}/decision", s.approveTask)
	m.HandleFunc("POST /executions", s.createExecution)
	m.HandleFunc("GET /evidence/{id}", s.getEvidence)
	m.HandleFunc("POST /projects/{id}/continue", s.projectContinue)
	m.HandleFunc("POST /projects/{id}/reassess", s.projectReassess)
	m.HandleFunc("POST /projects/{id}/cycle", s.projectCycle)
	m.HandleFunc("GET /projects/{id}/journal", s.projectJournal)
	m.HandleFunc("PUT /projects/{id}", s.projectUpdate)
	m.HandleFunc("PUT /projects/{id}/mode", s.projectMode)
	m.HandleFunc("POST /evidence", s.createEvidence)

	// Circular continuity endpoints
	m.HandleFunc("GET /projects/{id}/circular/context", s.projectCircularContext)
	m.HandleFunc("POST /projects/{id}/circular/reconstruct", s.projectCircularReconstruct)
	m.HandleFunc("GET /projects/{id}/circular/validate", s.projectCircularValidate)

	// Discovery endpoints
	m.HandleFunc("POST /projects/{id}/discovery", s.projectDiscover)
	m.HandleFunc("GET /projects/{id}/discovery", s.projectListDiscovery)
	m.HandleFunc("POST /projects/{id}/discovery/prioritize", s.projectPrioritizeDiscovery)
	m.HandleFunc("POST /projects/{id}/discovery/decompose", s.projectDecomposeDiscovery)

	// Backlog endpoints
	m.HandleFunc("GET /projects/{id}/backlog", s.projectListBacklog)
	m.HandleFunc("POST /projects/{id}/backlog", s.projectCreateBacklogItem)
	m.HandleFunc("GET /projects/{id}/backlog/{item_id}", s.projectGetBacklogItem)
	m.HandleFunc("PUT /projects/{id}/backlog/{item_id}", s.projectUpdateBacklogItem)
	m.HandleFunc("POST /projects/{id}/backlog/{item_id}/promote", s.promoteBacklogItem)

	// Worker endpoints
	m.HandleFunc("GET /workers", s.listWorkers)
	m.HandleFunc("POST /workers", s.createWorker)
	m.HandleFunc("GET /workers/{id}", s.getWorker)
	m.HandleFunc("POST /workers/{id}/heartbeat", s.workerHeartbeat)
	m.HandleFunc("GET /workers/{id}/assignments", s.workerAssignments)
	m.HandleFunc("POST /assignments", s.createAssignment)
	m.HandleFunc("POST /assignments/{id}/complete", s.completeAssignment)

	// Decomposition endpoints
	m.HandleFunc("GET /projects/{id}/decomposition", s.projectDecomposition)

	// Execution monitoring
	m.HandleFunc("GET /projects/{id}/executions", s.projectExecutions)
	m.HandleFunc("GET /executions/{id}", s.getExecution)
	m.HandleFunc("GET /providers/health", s.providersHealth)
	m.HandleFunc("POST /providers/{id}/reset", s.providerReset)
	m.HandleFunc("POST /executions/{id}/cancel", s.cancelExecution)

	// Subproject endpoints
	m.HandleFunc("GET /projects/{id}/subprojects", s.listSubprojects)
	m.HandleFunc("POST /projects/{id}/subprojects", s.createSubproject)
	m.HandleFunc("GET /subprojects/{id}", s.getSubproject)

	// Requirement endpoints
	m.HandleFunc("GET /projects/{id}/requirements", s.listRequirements)
	m.HandleFunc("POST /projects/{id}/requirements", s.createRequirement)
	m.HandleFunc("GET /requirements/{id}", s.getRequirement)

	// Checkpoint endpoints
	m.HandleFunc("GET /projects/{id}/checkpoints", s.listCheckpoints)
	m.HandleFunc("POST /projects/{id}/checkpoints", s.createCheckpoint)
	m.HandleFunc("POST /checkpoints/{id}/restore", s.restoreCheckpoint)

	// Recovery endpoints
	m.HandleFunc("POST /projects/{id}/recover", s.projectRecover)

	// Persistent problem / improvement records
	m.HandleFunc("GET /projects/{id}/problems", s.projectProblems)
	m.HandleFunc("POST /projects/{id}/problems", s.createProblem)
	m.HandleFunc("GET /projects/{id}/problems/summary", s.problemSummary)
	m.HandleFunc("GET /problems/{id}", s.getProblem)
	m.HandleFunc("PUT /problems/{id}", s.updateProblem)
	m.HandleFunc("POST /problems/{id}/status", s.problemStatus)
	m.HandleFunc("POST /problems/{id}/promote", s.promoteProblem)
	m.HandleFunc("POST /projects/{id}/inspect/reeval", s.projectInspectReeval)

	// API-centric router observability
	m.HandleFunc("GET /api/config", s.apiConfig)
	m.HandleFunc("GET /api/endpoints", s.apiEndpoints)
	m.HandleFunc("GET /api/experience", s.apiExperience)
	m.HandleFunc("POST /api/route", s.apiRoute)
	m.HandleFunc("POST /api/authorize", s.apiAuthorize)
	m.HandleFunc("GET /api/decisions", s.apiDecisions)
	m.HandleFunc("GET /api/reservations", s.apiReservations)
	m.HandleFunc("GET /api/authorizations", s.apiAuthorizations)

	s.mux = m
	return s
}

func (s *Server) Handler() http.Handler {
	return s.authorize(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mux.ServeHTTP(w, r)
	}))
}

func (s *Server) authorize(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.token != "" {
			h := r.Header.Get("Authorization")
			got, ok := strings.CutPrefix(h, "Bearer ")
			// constant-time comparison avoids a token prefix timing oracle
			if !ok || subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) != 1 {
				writeErr(w, http.StatusUnauthorized, errors.New("invalid or missing bearer token"))
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

// maxRequestBody bounds an API JSON request body so a malformed or malicious
// client cannot exhaust server memory.
const maxRequestBody = 4 * 1024 * 1024

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if !decodeBody(w, r, v, false) {
		return false
	}
	return true
}

// decodeOptional allows an empty body but rejects malformed JSON instead of
// silently proceeding with zero-valued fields (e.g. an approval request with
// a broken body must not be treated as "approve").
func decodeOptional(w http.ResponseWriter, r *http.Request, v any) bool {
	return decodeBody(w, r, v, true)
}

func decodeBody(w http.ResponseWriter, r *http.Request, v any, optional bool) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
	dec := json.NewDecoder(r.Body)
	err := dec.Decode(v)
	if err != nil {
		if optional && errors.Is(err, io.EOF) {
			return true
		}
		writeErr(w, http.StatusBadRequest, fmt.Errorf("invalid JSON body: %w", err))
		return false
	}
	// Reject trailing data after the first JSON value (ambiguous request).
	var extra json.RawMessage
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body: unexpected trailing data"))
		return false
	}
	return true
}

// notFound vs unknown: distinguish 404 from validation failures.
func (s *Server) findProject(idOrName string) (core.Project, error) {
	st, _, err := s.Store.Load()
	if err != nil {
		return core.Project{}, err
	}
	if p, ok := st.Projects[idOrName]; ok {
		return p, nil
	}
	for _, p := range st.Projects {
		if p.Name == idOrName {
			return p, nil
		}
	}
	return core.Project{}, fmt.Errorf("project %q not found", idOrName)
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.Doctor(); err != nil {
		writeErr(w, http.StatusServiceUnavailable, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "version": core.Version})
}

func (s *Server) capabilities(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"framework":        "praxion",
		"version":          core.Version,
		"harnesses":        []string{"local-process"},
		"harness_verified": []string{"start", "cancel", "timeout", "bounded-output", "workspace", "argv"},
		"operations": []string{
			"projects", "tasks", "plan", "executions", "evidence",
			"decompose-analysis", "integration", "acceptance", "model-tasks",
			"journal-via-cli", "checkpoints", "workers", "discovery", "backlog",
			"circular", "budgets", "mcp", "skill-provisioning", "problems", "cycle", "workspace-inspection",
			"api-router", "paid-authorizations", "routing-decisions", "paid-reservations",
		},
		"not_implemented": []string{
			"auto-decomposition", "remote-harness", "multi-host-workers",
			"llm-routing-advisor", "advanced-statistics",
		},
	})
}

func (s *Server) createProject(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name      string  `json:"name"`
		Objective string  `json:"objective"`
		Domain    string  `json:"domain"`
		Model     string  `json:"model"`
		BudgetUSD float64 `json:"budget_usd"`
		Workspace string  `json:"workspace"`
	}
	if !decode(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		writeErr(w, http.StatusBadRequest, errors.New("name is required"))
		return
	}
	if req.Domain == "" {
		req.Domain = "software"
	}
	if req.BudgetUSD < 0 {
		writeErr(w, http.StatusBadRequest, errors.New("budget_usd must be >= 0"))
		return
	}
	if req.Workspace != "" {
		abs := req.Workspace
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(s.Root, abs)
		}
		if fi, werr := os.Stat(abs); werr != nil || !fi.IsDir() {
			writeErr(w, http.StatusBadRequest, errors.New("workspace is not a directory"))
			return
		}
		req.Workspace = abs
	}
	var p core.Project
	err := s.Store.Update("ProjectCreated", func(st *core.State) error {
		for _, existing := range st.Projects {
			if existing.Name == req.Name {
				return fmt.Errorf("project %q already exists", req.Name)
			}
		}
		p = core.Project{
			ID: core.ID("prj"), Name: req.Name, Objective: req.Objective, Domain: req.Domain,
			CreatedAt: time.Now().UTC().Format(time.RFC3339),
			Mode:      "AUTONOMOUS_EXECUTION", Mission: "IN_PROGRESS", Development: "ACTIVE",
			Acceptance: "NOT_IMPLEMENTED", Execution: "WAITING",
			Model: req.Model, BudgetUSD: req.BudgetUSD, Workspace: req.Workspace,
		}
		st.Projects[p.ID] = p
		return nil
	})
	if err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusCreated, p)
}

func (s *Server) listProjects(w http.ResponseWriter, r *http.Request) {
	st, _, err := s.Store.Load()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	out := make([]core.Project, 0, len(st.Projects))
	for _, p := range st.Projects {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) getProject(w http.ResponseWriter, r *http.Request) {
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) projectHealth(w http.ResponseWriter, r *http.Request) {
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	h, err := integration.ComputeHealth(s.Store, p.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, h)
}

func (s *Server) projectStatus(w http.ResponseWriter, r *http.Request) {
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	st, _, err := s.Store.Load()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	counts := map[string]int{}
	incomplete := map[string]string{}
	for _, t := range st.Tasks {
		if t.ProjectID != p.ID {
			continue
		}
		counts[t.State]++
		if t.State != "COMPLETED" && t.State != "CANCELLED" {
			incomplete[t.ID] = t.State + ": " + t.Reason
		}
	}
	evidence := map[string]int{}
	for _, ev := range st.Evidence {
		if ev.ProjectID == p.ID {
			evidence[ev.Outcome]++
		}
	}
	problemSummary, _ := s.Store.ProblemsSummary(p.ID)
	writeJSON(w, http.StatusOK, map[string]any{
		"project": p, "task_states": counts, "evidence_outcomes": evidence,
		"incomplete": incomplete, "problems": problemSummary,
		"note": "incomplete is exhaustive for recorded tasks; it is not proof of acceptance for anything unlisted",
	})
}

func (s *Server) projectTasks(w http.ResponseWriter, r *http.Request) {
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	st, _, err := s.Store.Load()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	out := make([]core.Task, 0)
	for _, t := range st.Tasks {
		if t.ProjectID == p.ID {
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) projectPlan(w http.ResponseWriter, r *http.Request) {
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	st, _, err := s.Store.Load()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	plan, err := (engine.Engine{Store: s.Store, Cfg: s.Cfg}).ComputePlan(st, p.ID)
	if err != nil {
		writeErr(w, http.StatusConflict, err) // invalid graph (e.g. cycle)
		return
	}
	writeJSON(w, http.StatusOK, plan)
}

func (s *Server) projectEvidence(w http.ResponseWriter, r *http.Request) {
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	st, _, err := s.Store.Load()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	out := make([]core.Evidence, 0)
	for _, ev := range st.Evidence {
		if ev.ProjectID == p.ID {
			out = append(out, ev)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) projectValidate(w http.ResponseWriter, r *http.Request) {
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	st, _, err := s.Store.Load()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, integration.ValidateProject(st, p.ID))
}

func (s *Server) projectAccept(w http.ResponseWriter, r *http.Request) {
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	ev, err := integration.AcceptProject(s.Store, p.ID)
	if err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"acceptance": "ACCEPTED", "evidence": ev})
}

func (s *Server) subprojectIntegrate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Project string `json:"project"`
	}
	if !decode(w, r, &req) {
		return
	}
	p, err := s.findProject(req.Project)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	ev, err := integration.IntegrateSubproject(s.Store, p.ID, r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"integration": "INTEGRATED", "evidence": ev})
}

// projectDecompose is the deterministic PDP structural analysis endpoint.
func (s *Server) projectDecompose(w http.ResponseWriter, r *http.Request) {
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	st, _, err := s.Store.Load()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	report, err := decomposition.Analyze(st, p.ID)
	if err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusOK, report)
}

// projectInspectWorkspace runs the bounded deterministic workspace inspection
// and persists new findings as persistent problems.
func (s *Server) projectInspectWorkspace(w http.ResponseWriter, r *http.Request) {
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	// Inspection persists findings as problems and runs workspace code paths;
	// it is engineering work, so operating mode gates it.
	if st, _, lerr := s.Store.Load(); lerr == nil {
		if cur, ok := st.Projects[p.ID]; ok && !modeAllowsWork(core.EffectiveMode(cur)) {
			writeErr(w, http.StatusConflict, fmt.Errorf("project mode %s does not permit workspace inspection", core.EffectiveMode(cur)))
			return
		}
	}
	eng := s.engine()
	rep, created, ierr := eng.InspectWorkspace(p.ID)
	if ierr != nil {
		writeErr(w, http.StatusBadRequest, ierr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"project_id": p.ID, "report": rep, "created_problems": created,
	})
}

func (s *Server) projectVerifyWorkspace(w http.ResponseWriter, r *http.Request) {
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if st, _, lerr := s.Store.Load(); lerr == nil {
		if cur, ok := st.Projects[p.ID]; ok && !modeAllowsWork(core.EffectiveMode(cur)) {
			writeErr(w, http.StatusConflict, fmt.Errorf("project mode %s does not permit workspace verification", core.EffectiveMode(cur)))
			return
		}
	}
	eng := s.engine()
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	results, created, verr := eng.VerifyWorkspace(ctx, p.ID)
	if verr != nil {
		writeErr(w, http.StatusBadRequest, verr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"project_id": p.ID, "results": results, "created_problems": created,
	})
}

func (s *Server) createTask(w http.ResponseWriter, r *http.Request) {
	var req core.Task
	if !decode(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Title) == "" {
		writeErr(w, http.StatusBadRequest, errors.New("title is required"))
		return
	}
	if req.ProjectID == "" {
		writeErr(w, http.StatusBadRequest, errors.New("project_id is required"))
		return
	}
	p, err := s.findProject(req.ProjectID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if req.State != "" && !strings.EqualFold(req.State, "DRAFT") && !strings.EqualFold(req.State, "READY") {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("invalid initial state %q (expected DRAFT or READY)", req.State))
		return
	}
	ready := strings.EqualFold(req.State, "READY")
	req.State = "DRAFT"
	if req.MaxRetries < 0 {
		writeErr(w, http.StatusBadRequest, errors.New("max_retries must be >= 0"))
		return
	}
	if req.TimeoutSeconds < 0 {
		writeErr(w, http.StatusBadRequest, errors.New("timeout_seconds must be >= 0"))
		return
	}
	if req.Risk == "" {
		req.Risk = "R1"
	}
	if !core.ValidRisk(req.Risk) {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("invalid risk %q", req.Risk))
		return
	}
	if req.MaxRetries == 0 {
		req.MaxRetries = s.Cfg.MaxRetries
	}
	if req.Mode != "" && !engine.ValidTaskMode(req.Mode) {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("invalid task mode %q (expected process, model or autofix)", req.Mode))
		return
	}
	var created core.Task
	err = s.Store.Update("TaskCreated", func(st *core.State) error {
		t := req
		t.ID = core.ID("task")
		t.ProjectID = p.ID
		t.Worker = ""
		t.Reason = ""
		t.ApprovedDigest = ""
		if t.Workspace == "" {
			t.Workspace = filepath.Join(s.Root, ".praxion", "workspaces", t.ID)
		} else if !filepath.IsAbs(t.Workspace) {
			t.Workspace = filepath.Join(s.Root, t.Workspace)
		}
		for _, d := range t.Dependencies {
			dt, ok := st.Tasks[d]
			if !ok || dt.ProjectID != p.ID {
				return fmt.Errorf("unknown dependency task %s", d)
			}
		}
		for _, d := range t.EvidenceDependencies {
			dt, ok := st.Tasks[d]
			if !ok || dt.ProjectID != p.ID {
				return fmt.Errorf("unknown evidence dependency task %s", d)
			}
		}
		if t.SubprojectID != "" {
			sp, ok := st.Subprojects[t.SubprojectID]
			if !ok || sp.ProjectID != p.ID {
				return fmt.Errorf("unknown subproject %s", t.SubprojectID)
			}
		}
		if ready {
			if err := core.Transition(&t, "READY"); err != nil {
				return err
			}
		} else {
			t.State = "DRAFT"
		}
		st.Tasks[t.ID] = t
		created = t
		return core.Validate(*st)
	})
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) getTask(w http.ResponseWriter, r *http.Request) {
	st, _, err := s.Store.Load()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	t, ok := st.Tasks[r.PathValue("id")]
	if !ok {
		writeErr(w, http.StatusNotFound, fmt.Errorf("task %s not found", r.PathValue("id")))
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (s *Server) taskState(w http.ResponseWriter, r *http.Request) {
	var req struct {
		To     string `json:"to"`
		Reason string `json:"reason"`
	}
	if !decode(w, r, &req) || req.To == "" {
		writeErr(w, http.StatusBadRequest, errors.New("to is required"))
		return
	}
	err := s.Store.Update("TaskStateChanged", func(st *core.State) error {
		t, ok := st.Tasks[r.PathValue("id")]
		if !ok {
			return fmt.Errorf("task %s not found", r.PathValue("id"))
		}
		to := strings.ToUpper(req.To)
		if to == "COMPLETED" {
			// Completion requires a verified PASS evidence record for the task;
			// no client (API) may mark a task COMPLETED without it.
			hasPass := false
			for _, ev := range st.Evidence {
				if ev.TaskID == t.ID && ev.Outcome == "PASS" && (ev.Classification == "VERIFIED" || ev.Source == "verification") {
					hasPass = true
					break
				}
			}
			if !hasPass {
				return fmt.Errorf("task %s cannot be marked COMPLETED without verified PASS evidence", t.ID)
			}
		}
		if err := core.Transition(&t, to); err != nil {
			return err
		}
		t.Reason = req.Reason
		st.Tasks[t.ID] = t
		return nil
	})
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"result": "transition applied"})
}

// approveTask is the R2/R3 human authorization path: it records the approval
// digest over the exact task package.
func (s *Server) approveTask(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Decision string `json:"decision"` // "approve" (default) or "reject"
	}
	if !decodeOptional(w, r, &req) {
		return
	}
	decision := strings.ToLower(strings.TrimSpace(req.Decision))
	if decision == "" {
		decision = "approve"
	}
	if decision != "approve" && decision != "reject" {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("invalid decision %q (expected approve or reject)", req.Decision))
		return
	}
	reject := decision == "reject"
	var approved bool
	err := s.Store.Update("ApprovalGranted", func(st *core.State) error {
		t, ok := st.Tasks[r.PathValue("id")]
		if !ok {
			return fmt.Errorf("task %s not found", r.PathValue("id"))
		}
		if !core.ApprovalRequired(*st, t) {
			return fmt.Errorf("task %s is %s: approval not required", t.ID, t.Risk)
		}
		if reject {
			t.ApprovedDigest = ""
			approved = false
			st.Tasks[t.ID] = t
			return nil
		}
		t.ApprovedDigest = core.Digest(t)
		approved = true
		st.Tasks[t.ID] = t
		return nil
	})
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"approved": approved})
}

func (s *Server) createExecution(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ProjectID string `json:"project_id"`
		DryRun    bool   `json:"dry_run"`
		Parallel  int    `json:"parallel"`
	}
	if !decode(w, r, &req) {
		return
	}
	p, err := s.findProject(req.ProjectID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	eng := s.engine()
	if req.Parallel < 0 {
		writeErr(w, http.StatusBadRequest, errors.New("parallel must be >= 1"))
		return
	}
	if req.Parallel > 0 {
		eng.Cfg.Parallelism = req.Parallel
	}
	// One execution cycle at a time per server: concurrent cycles are safe
	// (journal CAS) but serializing keeps report semantics clear.
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	reports, err := eng.RunOnce(ctx, p.ID, req.DryRun)
	if err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"project_id": p.ID, "dry_run": req.DryRun, "reports": reports,
	})
}

func (s *Server) getEvidence(w http.ResponseWriter, r *http.Request) {
	st, _, err := s.Store.Load()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	ev, ok := st.Evidence[r.PathValue("id")]
	if !ok {
		writeErr(w, http.StatusNotFound, fmt.Errorf("evidence %s not found", r.PathValue("id")))
		return
	}
	writeJSON(w, http.StatusOK, ev)
}

// projectContinue advances one cycle with Circular no-progress bookkeeping.
func (s *Server) projectContinue(w http.ResponseWriter, r *http.Request) {
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	eng := s.engine()
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := eng.Continue(p.ID, func() error {
		_, err := eng.RunOnce(r.Context(), p.ID, false)
		return err
	})
	if err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// projectCycle runs one model-driven Circular cycle (same as `praxion cycle run`):
// discovery when the backlog is empty/stale, prioritization, execution, and
// circular context update. Budget is enforced before any model call.
func (s *Server) projectCycle(w http.ResponseWriter, r *http.Request) {
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	var req struct {
		DryRun bool `json:"dry_run"`
	}
	if !decodeOptional(w, r, &req) {
		return
	}
	eng := s.engine()
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	reports, err := eng.RunModelDrivenCycle(ctx, p.ID, req.DryRun)
	if err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"project_id": p.ID, "dry_run": req.DryRun, "reports": reports,
	})
}

func (s *Server) projectJournal(w http.ResponseWriter, r *http.Request) {
	if _, err := s.findProject(r.PathValue("id")); err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("invalid limit %q", v))
			return
		}
		if n > 500 {
			n = 500
		}
		limit = n
	}
	b, err := s.Store.Journal()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	var out []json.RawMessage
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line != "" {
			out = append(out, json.RawMessage(line))
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) projectUpdate(w http.ResponseWriter, r *http.Request) {
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	var req struct {
		Objective *string  `json:"objective"`
		Model     *string  `json:"model"`
		BudgetUSD *float64 `json:"budget_usd"`
		Workspace *string  `json:"workspace"`
	}
	if !decode(w, r, &req) {
		return
	}
	if req.BudgetUSD != nil && *req.BudgetUSD < 0 {
		writeErr(w, http.StatusBadRequest, errors.New("budget_usd must be >= 0"))
		return
	}
	var resolvedWorkspace string
	if req.Workspace != nil && *req.Workspace != "" {
		abs := *req.Workspace
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(s.Root, abs)
		}
		if fi, werr := os.Stat(abs); werr != nil || !fi.IsDir() {
			writeErr(w, http.StatusBadRequest, errors.New("workspace is not a directory"))
			return
		}
		resolvedWorkspace = abs
	}
	err = s.Store.Update("ProjectUpdated", func(st *core.State) error {
		cur, ok := st.Projects[p.ID]
		if !ok {
			return errors.New("project not found")
		}
		if req.Objective != nil {
			cur.Objective = *req.Objective
		}
		if req.Model != nil {
			cur.Model = *req.Model
		}
		if req.BudgetUSD != nil {
			cur.BudgetUSD = *req.BudgetUSD
		}
		if req.Workspace != nil {
			cur.Workspace = resolvedWorkspace
		}
		st.Projects[p.ID] = cur
		return nil
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	updated, _ := s.findProject(p.ID)
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) projectMode(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Mode string `json:"mode"`
	}
	if !decode(w, r, &req) {
		return
	}
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	mode := strings.ToUpper(strings.TrimSpace(req.Mode))
	if !core.ValidMode(mode) {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("invalid mode %q", req.Mode))
		return
	}
	err = s.Store.Update("OperatingModeChanged", func(st *core.State) error {
		pj := st.Projects[p.ID]
		pj.Mode = mode
		st.Projects[p.ID] = pj
		return nil
	})
	if err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"mode": mode})
}

func modeAllowsWork(mode string) bool {
	return mode == "AUTONOMOUS_EXECUTION" || mode == "MAINTENANCE" || mode == "ASSISTED_EXECUTION"
}

func validEvidenceLevel(level string) bool {
	switch strings.ToUpper(level) {
	case "E1", "E2", "E3", "E4", "E5", "E6":
		return true
	}
	return false
}

func validEvidenceClassification(c string) bool {
	switch strings.ToUpper(c) {
	case "VERIFIED", "INFERRED", "ASSUMED", "UNKNOWN", "NOT_TESTED", "BLOCKED":
		return true
	}
	return false
}

func validEvidenceOutcome(outcome string) bool {
	switch strings.ToUpper(outcome) {
	case "PASS", "FAIL", "NOT_RUN", "NOT_APPLICABLE":
		return true
	}
	return false
}

func (s *Server) createEvidence(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ProjectID      string `json:"project_id"`
		TaskID         string `json:"task_id"`
		Claim          string `json:"claim"`
		Source         string `json:"source"`
		Level          string `json:"level"`
		Classification string `json:"classification"`
		Outcome        string `json:"outcome"`
		Output         string `json:"output"`
		Limitations    string `json:"limitations"`
	}
	if !decode(w, r, &req) {
		return
	}
	p, err := s.findProject(req.ProjectID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if req.TaskID != "" {
		st, _, lerr := s.Store.Load()
		if lerr != nil {
			writeErr(w, http.StatusInternalServerError, lerr)
			return
		}
		t, ok := st.Tasks[req.TaskID]
		if !ok || t.ProjectID != p.ID {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("task %s not found in project %s", req.TaskID, p.ID))
			return
		}
	}
	if strings.TrimSpace(req.Claim) == "" {
		writeErr(w, http.StatusBadRequest, errors.New("claim is required"))
		return
	}
	if req.Level == "" {
		req.Level = "E4"
	}
	if req.Classification == "" {
		req.Classification = "UNKNOWN"
	}
	if req.Outcome == "" {
		req.Outcome = "NOT_APPLICABLE"
	}
	if !validEvidenceLevel(req.Level) {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("invalid evidence level %q (expected E1..E6)", req.Level))
		return
	}
	if !validEvidenceOutcome(req.Outcome) {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("invalid outcome %q (expected PASS, FAIL, NOT_RUN, NOT_APPLICABLE)", req.Outcome))
		return
	}
	if !validEvidenceClassification(req.Classification) {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("invalid classification %q (expected VERIFIED, INFERRED, ASSUMED, UNKNOWN, NOT_TESTED, BLOCKED)", req.Classification))
		return
	}
	// A client cannot self-assert VERIFIED PASS evidence for a task; that
	// classification is produced by the execution/verification engine.
	if req.TaskID != "" && strings.EqualFold(req.Classification, "VERIFIED") && strings.EqualFold(req.Outcome, "PASS") {
		writeErr(w, http.StatusBadRequest, errors.New("manual evidence cannot claim VERIFIED for a task; run a verification command or record a weaker classification"))
		return
	}
	var ev core.Evidence
	err = s.Store.Update("EvidenceRecorded", func(st *core.State) error {
		ev = core.Evidence{
			ID: core.ID("ev"), ProjectID: p.ID, TaskID: req.TaskID, Claim: req.Claim,
			Source: req.Source, Level: strings.ToUpper(req.Level),
			Classification: strings.ToUpper(req.Classification), Outcome: strings.ToUpper(req.Outcome),
			Output: req.Output, Limitations: req.Limitations, Environment: "api", At: time.Now().UTC(),
		}
		ev.Digest = engine.EvidenceDigest(ev)
		st.Evidence[ev.ID] = ev
		return nil
	})
	if err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusCreated, ev)
}

// Circular Continuity Endpoints

func (s *Server) projectCircularContext(w http.ResponseWriter, r *http.Request) {
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	ctx, err := circular.LoadContext(s.Root)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if ctx == nil {
		writeJSON(w, http.StatusOK, map[string]string{"message": "no circular context found"})
		return
	}
	// Update context from current state
	st, _, err := s.Store.Load()
	if err == nil {
		ctx.UpdateFromState(st, p.ID)
	}
	writeJSON(w, http.StatusOK, ctx)
}

func (s *Server) projectCircularReconstruct(w http.ResponseWriter, r *http.Request) {
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	var req struct {
		Save bool `json:"save"`
	}
	if !decodeOptional(w, r, &req) {
		return
	}

	rec, err := circular.ReconstructContext(s.Root, p.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}

	response := map[string]any{
		"context":         rec.Context,
		"revision":        rec.Revision,
		"journal_tail":    rec.JournalTail,
		"checkpoints":     rec.Checkpoints,
		"workspace":       rec.WorkspaceState,
		"inconsistencies": rec.Inconsistencies,
		"next_action":     rec.NextAction,
	}

	if req.Save {
		if err := circular.SaveReconstruction(s.Root, rec); err != nil {
			response["save_error"] = err.Error()
		} else {
			response["saved"] = true
		}
	}

	writeJSON(w, http.StatusOK, response)
}

func (s *Server) projectCircularValidate(w http.ResponseWriter, r *http.Request) {
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	rec, err := circular.ReconstructContext(s.Root, p.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if len(rec.Inconsistencies) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"valid": true, "message": "no inconsistencies detected"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"valid":           false,
		"inconsistencies": rec.Inconsistencies,
		"message":         fmt.Sprintf("%d inconsistency(ies) detected", len(rec.Inconsistencies)),
	})
}

// Discovery Endpoints

func (s *Server) projectDiscover(w http.ResponseWriter, r *http.Request) {
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	var req struct {
		Model string `json:"model"`
	}
	if !decode(w, r, &req) {
		return
	}
	if req.Model == "" {
		writeErr(w, http.StatusBadRequest, errors.New("model is required"))
		return
	}
	if s.Router == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("model router not configured"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	eng := s.engine()
	items, chatRes, err := eng.DiscoverAndPersist(ctx, p.ID, req.Model)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"project_id":    p.ID,
		"items":         items,
		"model_cost":    chatRes.Cost,
		"tokens_used":   chatRes.PromptTokens + chatRes.CompletionTokens,
		"model_latency": chatRes.LatencyMillis,
	})
}

func (s *Server) projectListDiscovery(w http.ResponseWriter, r *http.Request) {
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	items, err := s.Store.GetDiscoveryItems(p.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"project_id": p.ID, "items": items})
}

func (s *Server) projectPrioritizeDiscovery(w http.ResponseWriter, r *http.Request) {
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	var req struct {
		Model string `json:"model"`
	}
	if !decode(w, r, &req) {
		return
	}
	if req.Model == "" {
		writeErr(w, http.StatusBadRequest, errors.New("model is required"))
		return
	}
	if s.Router == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("model router not configured"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	eng := s.engine()
	results, chatRes, err := eng.PrioritizeBacklog(ctx, p.ID, req.Model)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"project_id": p.ID,
		"results":    results,
		"model_cost": chatRes.Cost,
	})
}

func (s *Server) projectDecomposeDiscovery(w http.ResponseWriter, r *http.Request) {
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	var req struct {
		Model         string `json:"model"`
		BacklogItemID string `json:"backlog_item_id"`
	}
	if !decode(w, r, &req) {
		return
	}
	if req.Model == "" || req.BacklogItemID == "" {
		writeErr(w, http.StatusBadRequest, errors.New("model and backlog_item_id are required"))
		return
	}
	if s.Router == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("model router not configured"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	eng := s.engine()
	rec, chatRes, err := eng.DecomposeBacklogItem(ctx, p.ID, req.Model, req.BacklogItemID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"project_id":      p.ID,
		"subprojects":     rec.Subprojects,
		"dependencies":    rec.Dependencies,
		"parallel_groups": rec.ParallelGroups,
		"rationale":       rec.Rationale,
		"model_cost":      chatRes.Cost,
	})
}

// Backlog Endpoints

func (s *Server) projectListBacklog(w http.ResponseWriter, r *http.Request) {
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	stateFilter := r.URL.Query().Get("state")
	var states []string
	if stateFilter != "" {
		states = strings.Split(stateFilter, ",")
	}
	items, err := s.Store.GetBacklogItems(p.ID, states)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	discovery.SortByPriority(items)
	writeJSON(w, http.StatusOK, map[string]any{"project_id": p.ID, "items": items})
}

func (s *Server) projectCreateBacklogItem(w http.ResponseWriter, r *http.Request) {
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	var req discovery.BacklogItem
	if !decode(w, r, &req) {
		return
	}
	req.ID = core.ID("bl")
	req.ProjectID = p.ID
	req.CreatedAt = time.Now().UTC()
	req.UpdatedAt = time.Now().UTC()
	// Internal linkage and accounting are owned by Praxion (promotion,
	// discovery), never asserted by a client creating a backlog item.
	req.TaskID = ""
	req.ProblemID = ""
	req.DiscoveryItemID = ""
	req.EvidenceRefs = nil
	req.CompletedAt = nil
	req.ModelCostUSD = 0
	req.ModelTokens = 0
	if req.State == "" {
		req.State = discovery.BacklogStateBacklog
	}
	if req.Priority == 0 {
		req.Priority = 100
	}
	if err := discovery.ValidateBacklogItem(req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := s.Store.SaveBacklogItems([]discovery.BacklogItem{req}); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusCreated, req)
}

func (s *Server) projectGetBacklogItem(w http.ResponseWriter, r *http.Request) {
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	itemID := r.PathValue("item_id")
	item, err := s.Store.GetBacklogItem(itemID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if item.ProjectID != p.ID {
		writeErr(w, http.StatusNotFound, errors.New("backlog item not in project"))
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (s *Server) projectUpdateBacklogItem(w http.ResponseWriter, r *http.Request) {
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	itemID := r.PathValue("item_id")
	item, err := s.Store.GetBacklogItem(itemID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if item.ProjectID != p.ID {
		writeErr(w, http.StatusNotFound, errors.New("backlog item not in project"))
		return
	}
	var updates struct {
		Title              *string  `json:"title"`
		Description        *string  `json:"description"`
		Category           *string  `json:"category"`
		Priority           *int     `json:"priority"`
		State              *string  `json:"state"`
		Risk               *string  `json:"risk"`
		Dependencies       []string `json:"dependencies"`
		AcceptanceCriteria []string `json:"acceptance_criteria"`
		AssignedWorker     *string  `json:"assigned_worker"`
		AssignedSubproject *string  `json:"assigned_subproject"`
		DiscoveryTTL       *string  `json:"discovery_ttl"`
	}
	if !decode(w, r, &updates) {
		return
	}
	// Merge provided fields onto the existing record so a partial update
	// cannot erase links (task/problem/discovery), evidence or timestamps.
	merged := *item
	if updates.Title != nil {
		merged.Title = *updates.Title
	}
	if updates.Description != nil {
		merged.Description = *updates.Description
	}
	if updates.Category != nil {
		merged.Category = *updates.Category
	}
	if updates.Priority != nil {
		merged.Priority = *updates.Priority
	}
	if updates.State != nil {
		merged.State = *updates.State
	}
	if updates.Risk != nil {
		merged.Risk = *updates.Risk
	}
	if updates.Dependencies != nil {
		merged.Dependencies = updates.Dependencies
	}
	if updates.AcceptanceCriteria != nil {
		merged.AcceptanceCriteria = updates.AcceptanceCriteria
	}
	if updates.AssignedWorker != nil {
		merged.AssignedWorker = *updates.AssignedWorker
	}
	if updates.AssignedSubproject != nil {
		merged.AssignedSubproject = *updates.AssignedSubproject
	}
	if updates.DiscoveryTTL != nil {
		merged.DiscoveryTTL = *updates.DiscoveryTTL
	}
	merged.UpdatedAt = time.Now().UTC()
	if err := discovery.ValidateBacklogItem(merged); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := s.Store.UpdateBacklogItem(&merged); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, merged)
}

func (s *Server) promoteBacklogItem(w http.ResponseWriter, r *http.Request) {
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	itemID := r.PathValue("item_id")
	item, err := s.Store.GetBacklogItem(itemID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if item.ProjectID != p.ID {
		writeErr(w, http.StatusNotFound, errors.New("backlog item not in project"))
		return
	}
	var req struct {
		Command      []string `json:"command"`
		Verify       []string `json:"verify"`
		SubprojectID string   `json:"subproject_id"`
		Ready        bool     `json:"ready"`
	}
	if !decodeOptional(w, r, &req) {
		return
	}
	task, err := s.Store.PromoteBacklogItem(itemID, core.Task{
		Command: req.Command, Verify: req.Verify, SubprojectID: req.SubprojectID, TimeoutSeconds: 300,
	}, s.Root, req.Ready)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusCreated, task)
}

// Worker Endpoints

func (s *Server) listWorkers(w http.ResponseWriter, r *http.Request) {
	workers, err := s.Store.ListWorkerProfiles()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, workers)
}

func (s *Server) createWorker(w http.ResponseWriter, r *http.Request) {
	var req discovery.WorkerProfile
	if !decode(w, r, &req) {
		return
	}
	req.ID = core.ID("wkr")
	req.LastHeartbeat = time.Now().UTC()
	// Load and assignment history are managed by slot claims and assignment
	// completion, never asserted by a client at registration.
	req.CurrentLoad = 0
	if req.Status == "" {
		req.Status = "AVAILABLE"
	}
	switch req.Status {
	case "AVAILABLE", "BUSY", "OFFLINE":
	default:
		writeErr(w, http.StatusBadRequest, fmt.Errorf("invalid worker status %q", req.Status))
		return
	}
	if req.MaxLoad < 0 {
		writeErr(w, http.StatusBadRequest, errors.New("max_load must be >= 0"))
		return
	}
	if req.MaxLoad == 0 {
		req.MaxLoad = 2
	}
	if err := s.Store.SaveWorkerProfile(&req); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusCreated, req)
}

func (s *Server) getWorker(w http.ResponseWriter, r *http.Request) {
	worker, err := s.Store.GetWorkerProfile(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	writeJSON(w, http.StatusOK, worker)
}

func (s *Server) workerHeartbeat(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.TouchWorkerHeartbeat(r.PathValue("id")); err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) workerAssignments(w http.ResponseWriter, r *http.Request) {
	workerID := r.PathValue("id")
	assignments, err := s.Store.ListAssignments(workerID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, assignments)
}

func (s *Server) createAssignment(w http.ResponseWriter, r *http.Request) {
	var req struct {
		WorkerID      string `json:"worker_id"`
		BacklogItemID string `json:"backlog_item_id"`
		SubprojectID  string `json:"subproject_id,omitempty"`
	}
	if !decode(w, r, &req) {
		return
	}
	if req.WorkerID == "" || req.BacklogItemID == "" {
		writeErr(w, http.StatusBadRequest, errors.New("worker_id and backlog_item_id are required"))
		return
	}
	eng := s.engine()
	assignment, err := eng.AssignBacklogItem(req.WorkerID, req.BacklogItemID, req.SubprojectID)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusCreated, assignment)
}

func (s *Server) completeAssignment(w http.ResponseWriter, r *http.Request) {
	var req struct {
		EvidenceID string `json:"evidence_id"`
	}
	if !decodeOptional(w, r, &req) {
		return
	}
	eng := s.engine()
	if err := eng.CompleteAssignment(r.PathValue("id"), req.EvidenceID); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "completed"})
}

// Decomposition endpoint
func (s *Server) projectDecomposition(w http.ResponseWriter, r *http.Request) {
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	st, _, err := s.Store.Load()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	report, err := decomposition.Analyze(st, p.ID)
	if err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusOK, report)
}

// Execution monitoring endpoints
func (s *Server) projectExecutions(w http.ResponseWriter, r *http.Request) {
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	status := r.URL.Query().Get("status")
	execs, err := s.Store.ListExecutions(p.ID, status)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"project_id": p.ID, "executions": execs})
}

func (s *Server) providersHealth(w http.ResponseWriter, r *http.Request) {
	st, _, err := s.Store.Load()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"providers": st.Providers})
}

func (s *Server) providerReset(w http.ResponseWriter, r *http.Request) {
	provider := r.PathValue("id")
	if err := (engine.Engine{Store: s.Store}).ResetProviderHealth(provider); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"provider": provider, "state": "CLOSED"})
}

func (s *Server) getExecution(w http.ResponseWriter, r *http.Request) {
	exec, err := s.Store.GetExecution(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	writeJSON(w, http.StatusOK, exec)
}

func (s *Server) cancelExecution(w http.ResponseWriter, r *http.Request) {
	execID := r.PathValue("id")
	exec, err := s.Store.GetExecution(execID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if exec.Status == "COMPLETED" || exec.Status == "FAILED" || exec.Status == "CANCELLED" || exec.Status == "INTERRUPTED" {
		writeErr(w, http.StatusBadRequest, errors.New("execution already terminal"))
		return
	}

	// Is this task executing in this process? Only then can we cancel the
	// real execution. Lookup is by task id (execution records are per run).
	s.runMu.Lock()
	rt := s.running[exec.TaskID]
	s.runMu.Unlock()

	if rt == nil {
		// Not executing here: honest answer. We cannot reach an execution owned
		// by another process; record the request but do not claim cancellation.
		writeJSON(w, http.StatusConflict, map[string]any{
			"status":       "cannot_cancel",
			"execution_id": execID,
			"error":        "execution is not running in this Praxion process; cancellation was not performed",
			"execution":    exec,
		})
		return
	}

	// Request cancellation and wait for the executor to persist its outcome.
	rt.cancel()
	select {
	case <-rt.done:
	case <-time.After(10 * time.Second):
		writeJSON(w, http.StatusAccepted, map[string]any{
			"status":       "cancel_requested",
			"execution_id": execID,
			"detail":       "cancellation requested; executor did not stop within 10s",
		})
		return
	}

	// The executor has completed; report the actual persisted outcome.
	after, getErr := s.Store.GetExecution(execID)
	if getErr != nil {
		writeErr(w, http.StatusInternalServerError, getErr)
		return
	}
	if after.Status != "CANCELLED" {
		writeJSON(w, http.StatusAccepted, map[string]any{
			"status":       "cancel_requested",
			"execution_id": execID,
			"execution":    after,
			"detail":       "execution ended as " + after.Status + " before cancellation took effect",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":       "cancelled",
		"execution_id": execID,
		"execution":    after,
	})
}

// Subproject endpoints
func (s *Server) listSubprojects(w http.ResponseWriter, r *http.Request) {
	p, findErr := s.findProject(r.PathValue("id"))
	if findErr != nil {
		writeErr(w, http.StatusNotFound, findErr)
		return
	}
	st, _, loadErr := s.Store.Load()
	if loadErr != nil {
		writeErr(w, http.StatusInternalServerError, loadErr)
		return
	}
	var subs []core.Subproject
	for _, sp := range st.Subprojects {
		if sp.ProjectID == p.ID {
			subs = append(subs, sp)
		}
	}
	sort.Slice(subs, func(i, j int) bool { return subs[i].ID < subs[j].ID })
	writeJSON(w, http.StatusOK, subs)
}

func (s *Server) createSubproject(w http.ResponseWriter, r *http.Request) {
	p, findErr := s.findProject(r.PathValue("id"))
	if findErr != nil {
		writeErr(w, http.StatusNotFound, findErr)
		return
	}
	var req core.Subproject
	if !decode(w, r, &req) {
		return
	}
	if req.Name == "" {
		writeErr(w, http.StatusBadRequest, errors.New("name is required"))
		return
	}
	req.ID = core.ID("sp")
	req.ProjectID = p.ID
	// Integration is recorded only through IntegrateSubproject with evidence;
	// a client cannot assert it on creation.
	req.Integration = "NOT_INTEGRATED"
	updateErr := s.Store.Update("SubprojectCreated", func(st *core.State) error {
		for _, dep := range req.Dependencies {
			d, ok := st.Subprojects[dep]
			if !ok || d.ProjectID != p.ID {
				return fmt.Errorf("unknown subproject dependency %s", dep)
			}
		}
		st.Subprojects[req.ID] = req
		return core.Validate(*st)
	})
	if updateErr != nil {
		writeErr(w, http.StatusInternalServerError, updateErr)
		return
	}
	writeJSON(w, http.StatusCreated, req)
}

func (s *Server) getSubproject(w http.ResponseWriter, r *http.Request) {
	st, _, loadErr := s.Store.Load()
	if loadErr != nil {
		writeErr(w, http.StatusInternalServerError, loadErr)
		return
	}
	sp, ok := st.Subprojects[r.PathValue("id")]
	if !ok {
		writeErr(w, http.StatusNotFound, errors.New("subproject not found"))
		return
	}
	writeJSON(w, http.StatusOK, sp)
}

// Requirement endpoints
func (s *Server) listRequirements(w http.ResponseWriter, r *http.Request) {
	p, findErr := s.findProject(r.PathValue("id"))
	if findErr != nil {
		writeErr(w, http.StatusNotFound, findErr)
		return
	}
	st, _, loadErr := s.Store.Load()
	if loadErr != nil {
		writeErr(w, http.StatusInternalServerError, loadErr)
		return
	}
	var reqs []core.Requirement
	for _, r := range st.Requirements {
		if r.ProjectID == p.ID {
			reqs = append(reqs, r)
		}
	}
	sort.Slice(reqs, func(i, j int) bool { return reqs[i].ID < reqs[j].ID })
	writeJSON(w, http.StatusOK, reqs)
}

func (s *Server) createRequirement(w http.ResponseWriter, r *http.Request) {
	p, findErr := s.findProject(r.PathValue("id"))
	if findErr != nil {
		writeErr(w, http.StatusNotFound, findErr)
		return
	}
	var req core.Requirement
	if !decode(w, r, &req) {
		return
	}
	if req.Description == "" {
		writeErr(w, http.StatusBadRequest, errors.New("description is required"))
		return
	}
	req.ID = core.ID("req")
	req.ProjectID = p.ID
	// Task linkage is owned by Praxion materialization, never asserted by a client.
	req.TaskID = ""
	updateErr := s.Store.Update("RequirementCreated", func(st *core.State) error {
		st.Requirements[req.ID] = req
		return nil
	})
	if updateErr != nil {
		writeErr(w, http.StatusInternalServerError, updateErr)
		return
	}
	writeJSON(w, http.StatusCreated, req)
}

func (s *Server) getRequirement(w http.ResponseWriter, r *http.Request) {
	st, _, loadErr := s.Store.Load()
	if loadErr != nil {
		writeErr(w, http.StatusInternalServerError, loadErr)
		return
	}
	rq, ok := st.Requirements[r.PathValue("id")]
	if !ok {
		writeErr(w, http.StatusNotFound, errors.New("requirement not found"))
		return
	}
	writeJSON(w, http.StatusOK, rq)
}

// Checkpoint endpoints
func (s *Server) listCheckpoints(w http.ResponseWriter, r *http.Request) {
	p, findErr := s.findProject(r.PathValue("id"))
	if findErr != nil {
		writeErr(w, http.StatusNotFound, findErr)
		return
	}
	checkpoints, listErr := s.Store.ListCheckpoints(p.ID)
	if listErr != nil {
		writeErr(w, http.StatusInternalServerError, listErr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"project_id": p.ID, "checkpoints": checkpoints})
}

func (s *Server) createCheckpoint(w http.ResponseWriter, r *http.Request) {
	p, findErr := s.findProject(r.PathValue("id"))
	if findErr != nil {
		writeErr(w, http.StatusNotFound, findErr)
		return
	}
	if cpErr := s.Store.CreateCheckpoint(p.ID); cpErr != nil {
		writeErr(w, http.StatusInternalServerError, cpErr)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"status": "checkpoint created", "project_id": p.ID})
}

func (s *Server) restoreCheckpoint(w http.ResponseWriter, r *http.Request) {
	checkpointID := r.PathValue("id")
	projectID := r.URL.Query().Get("project")
	if projectID != "" {
		p, findErr := s.findProject(projectID)
		if findErr != nil {
			writeErr(w, http.StatusNotFound, findErr)
			return
		}
		projectID = p.ID
	}
	// Validate ownership, digest, JSON and task graph before changing state;
	// the replacement and its journal event commit in one transaction.
	preRestore, restoreErr := s.Store.RestoreCheckpoint(checkpointID, projectID)
	if restoreErr != nil {
		status := http.StatusInternalServerError
		if strings.Contains(restoreErr.Error(), "not found") ||
			strings.Contains(restoreErr.Error(), "another project") ||
			strings.Contains(restoreErr.Error(), "integrity") ||
			strings.Contains(restoreErr.Error(), "invalid") ||
			strings.Contains(restoreErr.Error(), "does not contain") {
			status = http.StatusBadRequest
		}
		writeErr(w, status, restoreErr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "restored", "checkpoint_id": checkpointID, "pre_restore": preRestore})
}

// --- persistent problems ---

func (s *Server) projectProblems(w http.ResponseWriter, r *http.Request) {
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	status := r.URL.Query().Get("status")
	category := r.URL.Query().Get("category")
	items, err := s.Store.ListProblems(p.ID, status, category)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"project_id": p.ID, "problems": items})
}

func (s *Server) createProblem(w http.ResponseWriter, r *http.Request) {
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	var req core.Problem
	if !decode(w, r, &req) {
		return
	}
	req.ProjectID = p.ID
	// Task linkage and lifecycle status are Praxion-owned; a client cannot
	// assert a forged task link or skip the discovery lifecycle on create.
	req.TaskID = ""
	req.Status = ""
	req.ResolvedAt = nil
	if req.Category == "" {
		req.Category = "defect"
	}
	if req.Origin == "" {
		req.Origin = "manual"
	}
	if req.Severity == "" {
		req.Severity = "MEDIUM"
	}
	created, err := s.Store.CreateProblem(req)
	if err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) problemSummary(w http.ResponseWriter, r *http.Request) {
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	sum, err := s.Store.ProblemsSummary(p.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, sum)
}

func (s *Server) getProblem(w http.ResponseWriter, r *http.Request) {
	pr, err := s.Store.GetProblem(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	writeJSON(w, http.StatusOK, pr)
}

func (s *Server) updateProblem(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.Store.GetProblem(id); err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	var req struct {
		Description  string   `json:"description"`
		Category     string   `json:"category"`
		Component    string   `json:"component"`
		Severity     string   `json:"severity"`
		Priority     *int     `json:"priority"`
		Risk         string   `json:"risk"`
		RootCause    string   `json:"root_cause"`
		Resolution   string   `json:"resolution"`
		Acceptance   string   `json:"acceptance"`
		TaskID       string   `json:"task_id"`
		Worker       string   `json:"assigned_worker"`
		EvidenceRefs []string `json:"evidence_refs"`
	}
	if !decode(w, r, &req) {
		return
	}
	if req.TaskID != "" {
		pr, perr := s.Store.GetProblem(id)
		if perr != nil {
			writeErr(w, http.StatusNotFound, perr)
			return
		}
		st, _, lerr := s.Store.Load()
		if lerr != nil {
			writeErr(w, http.StatusInternalServerError, lerr)
			return
		}
		t, ok := st.Tasks[req.TaskID]
		if !ok || t.ProjectID != pr.ProjectID {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("task %s not found in problem project", req.TaskID))
			return
		}
	}
	err := s.Store.UpdateProblem(id, "ProblemUpdated", func(p *core.Problem) error {
		if req.Description != "" {
			p.Description = req.Description
		}
		if req.Category != "" {
			p.Category = req.Category
		}
		if req.Component != "" {
			p.Component = req.Component
		}
		if req.Severity != "" {
			p.Severity = req.Severity
		}
		if req.Risk != "" {
			p.Risk = req.Risk
		}
		if verr := core.ValidateProblem(p); verr != nil {
			return verr
		}
		if req.Priority != nil {
			p.Priority = *req.Priority
		}
		if req.RootCause != "" {
			p.RootCause = req.RootCause
		}
		if req.Resolution != "" {
			p.Resolution = req.Resolution
		}
		if req.Acceptance != "" {
			p.Acceptance = req.Acceptance
		}
		if req.TaskID != "" {
			p.TaskID = req.TaskID
		}
		if req.Worker != "" {
			p.AssignedWorker = req.Worker
		}
		p.EvidenceRefs = append(p.EvidenceRefs, req.EvidenceRefs...)
		return nil
	})
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	pr, _ := s.Store.GetProblem(id)
	writeJSON(w, http.StatusOK, pr)
}

func (s *Server) problemStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Status     string   `json:"status"`
		Resolution string   `json:"resolution"`
		Evidence   []string `json:"evidence"`
	}
	if !decode(w, r, &req) {
		return
	}
	if req.Status == "" {
		writeErr(w, http.StatusBadRequest, errors.New("status is required"))
		return
	}
	pr, err := s.Store.TransitionProblemStatus(id, strings.ToUpper(req.Status), req.Resolution, req.Evidence)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, pr)
}

func (s *Server) promoteProblem(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.Store.GetProblem(id); err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	prob, err := s.Store.GetProblem(id)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	var req struct {
		Command []string `json:"command"`
		Verify  []string `json:"verify"`
		Ready   bool     `json:"ready"`
		Autofix bool     `json:"autofix"`
		Model   string   `json:"model"`
		Prompt  string   `json:"prompt"`
	}
	if !decodeOptional(w, r, &req) {
		return
	}
	t := core.Task{Command: req.Command, Verify: req.Verify, TimeoutSeconds: 300}
	if req.Autofix {
		proj, perr := s.findProject(prob.ProjectID)
		if perr != nil {
			writeErr(w, http.StatusNotFound, perr)
			return
		}
		if proj.Workspace == "" {
			writeErr(w, http.StatusBadRequest, errors.New("project has no workspace directory configured"))
			return
		}
		t.Mode = "autofix"
		t.Model = req.Model
		if t.Model == "" {
			t.Model = proj.Model
		}
		if t.Model == "" {
			writeErr(w, http.StatusBadRequest, errors.New("model is required for autofix"))
			return
		}
		t.Workspace = proj.Workspace
		t.Prompt = fmt.Sprintf("Fix this problem:\nTitle: %s\nDescription: %s\nRoot cause: %s\nAcceptance: %s\n%s",
			prob.Title, prob.Description, prob.RootCause, prob.Acceptance, req.Prompt)
		t.Verify = req.Verify
		if len(t.Verify) == 0 {
			t.Verify = []string{"sh", "-c", "go test ./..."}
		}
		t.Risk = prob.Risk
		if t.Risk == "" {
			t.Risk = "R1"
		}
	}
	task, err := s.Store.PromoteProblem(id, t, s.Root, req.Ready)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusCreated, task)
}

// Recovery endpoint
func (s *Server) projectRecover(w http.ResponseWriter, r *http.Request) {
	p, findErr := s.findProject(r.PathValue("id"))
	if findErr != nil {
		writeErr(w, http.StatusNotFound, findErr)
		return
	}
	eng := s.engine()
	requeued, preserved, recErr := eng.Recover(p.ID)
	if recErr != nil {
		writeErr(w, http.StatusInternalServerError, recErr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"project_id": p.ID,
		"requeued":   requeued,
		"preserved":  preserved,
	})
}

func (s *Server) apiConfig(w http.ResponseWriter, r *http.Request) {
	res, err := apirouter.ResolveConfig(s.Root)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) apiEndpoints(w http.ResponseWriter, r *http.Request) {
	if s.APIRouter != nil && s.APIRouterErr == nil {
		writeJSON(w, http.StatusOK, s.APIRouter.Cfg.Endpoints)
		return
	}
	res, err := apirouter.ResolveConfig(s.Root)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, res.Config.Endpoints)
}

func (s *Server) apiExperience(w http.ResponseWriter, r *http.Request) {
	scope := strings.ToLower(r.URL.Query().Get("scope"))
	endpoint := r.URL.Query().Get("endpoint")
	category := r.URL.Query().Get("category")
	if s.APIRouter == nil {
		writeErr(w, http.StatusBadRequest, errors.New("api router not configured"))
		return
	}
	type resp struct {
		Scope string            `json:"scope"`
		Stats []apirouter.Stats `json:"stats"`
	}
	out := map[string]any{}
	build := func(exp *apirouter.Experience, name string) (resp, error) {
		if exp == nil || exp.Path == "" {
			return resp{Scope: name}, nil
		}
		obs, lerr := exp.List(name, endpoint, category, "")
		if lerr != nil {
			return resp{}, lerr
		}
		by := map[string][]apirouter.Observation{}
		for _, o := range obs {
			by[o.EndpointID] = append(by[o.EndpointID], o)
		}
		ids := make([]string, 0, len(by))
		for id := range by {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		var stats []apirouter.Stats
		for _, id := range ids {
			st := apirouter.Aggregate(by[id])
			st.EndpointID = id
			stats = append(stats, st)
		}
		return resp{Scope: name, Stats: stats}, nil
	}
	if scope == "" || scope == "project" {
		pe, err := build(s.APIRouter.ProjectExp, "project")
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		out["project"] = pe
	}
	if scope == "" || scope == "system" {
		se, err := build(s.APIRouter.SystemExp, "system")
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		out["system"] = se
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) apiRoute(w http.ResponseWriter, r *http.Request) {
	if s.APIRouter == nil {
		writeErr(w, http.StatusBadRequest, errors.New("api router not configured"))
		return
	}
	var req struct {
		ProjectID      string   `json:"project_id"`
		TaskID         string   `json:"task_id"`
		Capabilities   []string `json:"capabilities"`
		Category       string   `json:"category"`
		MinContext     int      `json:"min_context"`
		MaxCostUSD     float64  `json:"max_cost_usd"`
		EstimateTokens int      `json:"estimate_tokens"`
	}
	if !decode(w, r, &req) {
		return
	}
	if req.ProjectID == "" && req.TaskID != "" {
		st, _, err := s.Store.Load()
		if err == nil {
			if t, ok := st.Tasks[req.TaskID]; ok {
				req.ProjectID = t.ProjectID
			}
		}
	}
	if req.ProjectID != "" {
		if _, err := s.findProject(req.ProjectID); err != nil {
			writeErr(w, http.StatusNotFound, err)
			return
		}
	}
	dec, _, err := s.APIRouter.Select(req.ProjectID, apirouter.TaskRequirement{
		TaskID: req.TaskID, Capabilities: req.Capabilities, Category: req.Category,
		MinContext: req.MinContext, MaxCostUSD: req.MaxCostUSD, EstimateTokens: req.EstimateTokens,
	})
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, dec)
}

func (s *Server) apiAuthorize(w http.ResponseWriter, r *http.Request) {
	if s.APIRouter == nil {
		writeErr(w, http.StatusBadRequest, errors.New("api router not configured"))
		return
	}
	var req struct {
		ProjectID  string  `json:"project_id"`
		TaskID     string  `json:"task_id"`
		EndpointID string  `json:"endpoint_id"`
		MaxCostUSD float64 `json:"max_cost_usd"`
		MaxTokens  int     `json:"max_tokens"`
	}
	if !decode(w, r, &req) {
		return
	}
	if req.ProjectID == "" || req.TaskID == "" || req.EndpointID == "" || req.MaxCostUSD <= 0 || req.MaxTokens <= 0 {
		writeErr(w, http.StatusBadRequest, errors.New("project_id, task_id, endpoint_id, max_cost_usd and max_tokens are required"))
		return
	}
	st, _, err := s.Store.Load()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	t, ok := st.Tasks[req.TaskID]
	if !ok || t.ProjectID != req.ProjectID {
		writeErr(w, http.StatusBadRequest, errors.New("task not found in project"))
		return
	}
	if _, ok := s.APIRouter.Cfg.EndpointByID(req.EndpointID); !ok {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("endpoint %q not configured", req.EndpointID))
		return
	}
	auth, err := s.APIRouter.PaidAuth.AuthorizePaid(apirouter.PaidAuthorization{
		ProjectID: req.ProjectID, TaskID: req.TaskID, EndpointID: req.EndpointID,
		MaxCostUSD: req.MaxCostUSD, MaxTokens: req.MaxTokens,
	})
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, auth)
}

func (s *Server) apiDecisions(w http.ResponseWriter, r *http.Request) {
	if s.APIRouter == nil {
		writeErr(w, http.StatusBadRequest, errors.New("api router not configured"))
		return
	}
	exp := s.APIRouter.ProjectExp
	if exp == nil || exp.Path == "" {
		exp = s.APIRouter.PaidAuth
	}
	if exp == nil || exp.Path == "" {
		writeJSON(w, http.StatusOK, []apirouter.RoutingDecision{})
		return
	}
	limit := apirouter.DecisionsDefaultLimit
	if v := r.URL.Query().Get("limit"); v != "" {
		n, lerr := strconv.Atoi(v)
		if lerr != nil || n < 1 {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("invalid limit %q", v))
			return
		}
		limit = n
	}
	decs, err := exp.ListDecisionsLimited(r.URL.Query().Get("project_id"), r.URL.Query().Get("task_id"), limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if decs == nil {
		decs = []apirouter.RoutingDecision{}
	}
	writeJSON(w, http.StatusOK, decs)
}

func (s *Server) apiReservations(w http.ResponseWriter, r *http.Request) {
	if s.APIRouter == nil {
		writeErr(w, http.StatusBadRequest, errors.New("api router not configured"))
		return
	}
	exp := s.APIRouter.ProjectExp
	if exp == nil || exp.Path == "" {
		exp = s.APIRouter.PaidAuth
	}
	if exp == nil || exp.Path == "" {
		writeJSON(w, http.StatusOK, []apirouter.Reservation{})
		return
	}
	res, err := exp.ListReservations(r.URL.Query().Get("project_id"), r.URL.Query().Get("task_id"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if res == nil {
		res = []apirouter.Reservation{}
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) apiAuthorizations(w http.ResponseWriter, r *http.Request) {
	if s.APIRouter == nil {
		writeErr(w, http.StatusBadRequest, errors.New("api router not configured"))
		return
	}
	exp := s.APIRouter.PaidAuth
	if exp == nil || exp.Path == "" {
		writeJSON(w, http.StatusOK, []apirouter.PaidAuthorization{})
		return
	}
	auths, err := exp.ListAuthorizations(r.URL.Query().Get("project_id"), r.URL.Query().Get("task_id"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if auths == nil {
		auths = []apirouter.PaidAuthorization{}
	}
	writeJSON(w, http.StatusOK, auths)
}

func (s *Server) projectInspectReeval(w http.ResponseWriter, r *http.Request) {
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	st, _, lerr := s.Store.Load()
	if lerr == nil {
		if cur, ok := st.Projects[p.ID]; ok && !modeAllowsWork(core.EffectiveMode(cur)) {
			writeErr(w, http.StatusConflict, fmt.Errorf("project mode %s does not permit inspection re-evaluation", core.EffectiveMode(cur)))
			return
		}
	}
	eng := s.engine()
	res, rerr := eng.ReevaluateInspectionFindings(p.ID)
	if rerr != nil {
		writeErr(w, http.StatusBadRequest, rerr)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) projectReassess(w http.ResponseWriter, r *http.Request) {
	p, err := s.findProject(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	eng := s.engine()
	ra, rerr := eng.ReassessProject(p.ID, "api reassessment")
	if rerr != nil {
		writeErr(w, http.StatusBadRequest, rerr)
		return
	}
	writeJSON(w, http.StatusOK, ra)
}
