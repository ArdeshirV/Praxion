// Package engine implements the Circular execution core: dependency-aware
// planning, conflict-safe parallel dispatch, evidence recording, retries and
// reconciliation. All state mutations go through the journaled store.
package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"praxion/internal/apirouter"
	"praxion/internal/circular"
	"praxion/internal/core"
	"praxion/internal/discovery"
	"praxion/internal/harness"
	"praxion/internal/models"
)

type Config struct {
	Parallelism         int      `json:"parallelism"`
	NoProgressThreshold int      `json:"no_progress_threshold"`
	MaxRetries          int      `json:"max_retries"`
	MaxCostUSD          float64  `json:"max_cost_usd,omitempty"`       // 0 = unbounded
	WorkerAssignment    bool     `json:"worker_assignment,omitempty"`  // enable worker assignment
	WorkerStaleAfter    string   `json:"worker_stale_after,omitempty"` // e.g. "10m"; empty = 10m
	VerifyWorkspace     bool     `json:"verify_workspace,omitempty"`   // run allow-listed verification at cycle start
	FallbackEnabled     bool     `json:"model_fallback,omitempty"`     // fall back to a compatible model/provider on provider failure
	FallbackProviders   []string `json:"fallback_providers,omitempty"` // optional allow-list of providers permitted for fallback
}

func DefaultConfig() Config {
	return Config{Parallelism: 2, NoProgressThreshold: 10, MaxRetries: 2, WorkerAssignment: true}
}

// Validate checks configuration values for obvious invalid settings.
func (c Config) Validate() error {
	if c.Parallelism < 0 {
		return fmt.Errorf("parallelism must be >= 1")
	}
	if c.NoProgressThreshold < 1 {
		return fmt.Errorf("no_progress_threshold must be >= 1")
	}
	if c.MaxRetries < 0 {
		return fmt.Errorf("max_retries must be >= 0")
	}
	if c.MaxCostUSD < 0 {
		return fmt.Errorf("max_cost_usd must be >= 0")
	}
	if c.WorkerStaleAfter != "" {
		d, err := time.ParseDuration(c.WorkerStaleAfter)
		if err != nil || d <= 0 {
			return fmt.Errorf("worker_stale_after must be a positive duration (got %q)", c.WorkerStaleAfter)
		}
	}
	return nil
}

type Engine struct {
	Store           core.Store
	Cfg             Config
	Harness         harness.Harness
	Router          *models.Router
	APIRouter       *apirouter.Router
	APIRouterErr    error
	SkillRoots      []string
	WorkerHarnesses map[string]harness.Harness // workerID -> harness
	// TaskContext optionally wraps the context of each dispatched task so the
	// owner (e.g. the API) can cancel a running task and observe its outcome.
	TaskContext func(ctx context.Context, taskID string) (context.Context, context.CancelFunc)
}

// modeAllowsWork reports whether the operating mode permits mutating
// engineering work (inspection findings, verification, autofix promotion).
func modeAllowsWork(mode string) bool {
	return mode == "AUTONOMOUS_EXECUTION" || mode == "MAINTENANCE" || mode == "ASSISTED_EXECUTION"
}

// adapter returns the configured harness or the local process adapter.
func (e Engine) adapter() harness.Harness {
	if e.Harness != nil {
		return e.Harness
	}
	return harness.Local{}
}

// workerHarness returns the harness for a specific worker, or the default adapter.
func (e Engine) workerHarness(workerID string) harness.Harness {
	if e.WorkerHarnesses != nil {
		if h, ok := e.WorkerHarnesses[workerID]; ok {
			return h
		}
	}
	return e.adapter()
}

// findAvailableWorker finds an available worker for a task based on capabilities and load.
func (e Engine) findAvailableWorker(st core.State, projectID string, task core.Task) string {
	workers, err := e.Store.ListWorkerProfiles()
	if err != nil {
		return ""
	}
	staleAfter := e.workerStaleAfter()
	// Filter available workers: not OFFLINE, heartbeat fresh, load below max,
	// and capability compatible.
	var available []discovery.WorkerProfile
	for _, w := range workers {
		if w.Status != "AVAILABLE" && w.Status != "BUSY" {
			continue
		}
		if w.MaxLoad <= 0 {
			continue
		}
		if w.CurrentLoad >= w.MaxLoad {
			continue
		}
		if !w.LastHeartbeat.IsZero() && time.Since(w.LastHeartbeat) > staleAfter {
			continue
		}
		// Check capability matching
		if e.workerMatchesTask(w, task) {
			available = append(available, w)
		}
	}
	if len(available) == 0 {
		return ""
	}
	// Select worker with lowest load
	sort.Slice(available, func(i, j int) bool {
		if available[i].CurrentLoad != available[j].CurrentLoad {
			return available[i].CurrentLoad < available[j].CurrentLoad
		}
		return available[i].ID < available[j].ID
	})
	return available[0].ID
}

// workerMatchesTask checks if a worker's capabilities match a task's requirements.
func (e Engine) workerMatchesTask(worker discovery.WorkerProfile, task core.Task) bool {
	if task.Mode == "model" || task.Mode == "autofix" {
		if task.Model == "" {
			return true
		}
		// A worker that declares capabilities is only model-compatible when
		// it names the required model or declares no restriction on models.
		return worker.ModelName == "" || worker.ModelName == task.Model
	}
	if len(worker.Capabilities) == 0 {
		return true // no specific capabilities required
	}
	for _, cap := range worker.Capabilities {
		if cap == "local-process" {
			return true
		}
	}
	return false
}

type Plan struct {
	Executable []string          `json:"executable"` // task IDs runnable now, priority order
	Waiting    []string          `json:"waiting"`    // READY but not runnable (no command, etc.)
	Blocked    map[string]string `json:"blocked"`    // every non-executable task -> reason
}

// ComputePlan is deterministic: same state in, same plan out.
func (e Engine) ComputePlan(st core.State, projectID string) (Plan, error) {
	if err := core.Validate(st); err != nil {
		return Plan{}, err
	}
	p := Plan{Executable: []string{}, Waiting: []string{}, Blocked: map[string]string{}}
	var ready []core.Task
	for _, t := range st.Tasks {
		if t.ProjectID != projectID {
			continue
		}
		if reason := core.Ready(st, t); reason != "" {
			if t.State == "READY" {
				p.Waiting = append(p.Waiting, t.ID)
			}
			p.Blocked[t.ID] = reason
			continue
		}
		if t.NextRetryAt != nil && time.Now().Before(*t.NextRetryAt) {
			// Cooldown: classified failure, retry not yet due. Listed as
			// waiting instead of executable so the cycle does not hammer the
			// same provider before its Retry-After/backoff elapses.
			p.Waiting = append(p.Waiting, t.ID)
			continue
		}
		ready = append(ready, t)
	}
	sort.Slice(ready, func(i, j int) bool {
		if ready[i].Priority != ready[j].Priority {
			return ready[i].Priority < ready[j].Priority
		}
		return ready[i].ID < ready[j].ID
	})
	for _, t := range ready {
		p.Executable = append(p.Executable, t.ID)
	}
	sort.Strings(p.Waiting)
	return p, nil
}

// selectBatch picks up to n mutually conflict-free executable tasks.
func selectBatch(st core.State, ids []string, n int) []core.Task {
	if n < 1 {
		n = 1
	}
	var batch []core.Task
	for _, id := range ids {
		if len(batch) >= n {
			break
		}
		t := st.Tasks[id]
		conflict := false
		for _, b := range batch {
			if core.Conflicts(b, t) {
				conflict = true
				break
			}
		}
		if !conflict {
			batch = append(batch, t)
		}
	}
	return batch
}

// ValidTaskMode reports whether m is a supported task execution mode.
func ValidTaskMode(m string) bool {
	return m == "" || m == "process" || m == "model" || m == "autofix"
}

type TaskReport struct {
	TaskID   string `json:"task_id"`
	Outcome  string `json:"outcome"` // COMPLETED / FAILED / PLANNED / ERROR
	Detail   string `json:"detail"`
	Evidence string `json:"evidence"`
}

// RunOnce executes one Circular cycle for the project: plan, dispatch
// conflict-free batches in parallel, record evidence, transition states,
// and repeat until no executable work remains. A blocked task never stops
// independent tasks: only conflict-free executable work is dispatched.
// When worker assignment is enabled, tasks are dispatched to their assigned workers.
func (e Engine) RunOnce(ctx context.Context, projectID string, dryRun bool) ([]TaskReport, error) {
	var reports []TaskReport
	// Workers whose heartbeat is stale are marked OFFLINE and their slots
	// released before dispatch so cycles do not route work to disappeared
	// workers; assignments to them are released for reassignment.
	if !dryRun {
		_, _ = e.Store.MarkStaleWorkers(e.workerStaleAfter())
	}
	// Deterministic workspace inspection at the start of a cycle: when the
	// project has a workspace, inspect it and persist new findings as problems
	// (deduplicated). This makes problem discovery work without a model.
	if !dryRun {
		if st, _, err := e.Store.Load(); err == nil {
			if p, ok := st.Projects[projectID]; ok && strings.TrimSpace(p.Workspace) != "" && modeAllowsWork(core.EffectiveMode(p)) {
				_, _, _ = e.InspectWorkspace(projectID)
				if e.Cfg.VerifyWorkspace {
					_, _, _ = e.VerifyWorkspace(ctx, projectID)
				}
			}
		}
		// Every executed cycle refreshes the portable circular continuity
		// context from the resulting persisted state.
		defer func() { e.updateCircularContext(projectID, reports) }()
	}
	// Reconcile stuck ASSIGNED tasks: ASSIGNED is transient inside executeTask;
	// a task left ASSIGNED (crash between transitions, or dead worker) must be
	// released to READY so the next dispatch reassigns it instead of hanging.
	if !dryRun {
		st0, _, lerr := e.Store.Load()
		if lerr == nil {
			host, _ := os.Hostname()
			for id, tk := range st0.Tasks {
				if tk.ProjectID != projectID || tk.State != "ASSIGNED" {
					continue
				}
				// Foreign-host ownership is always respected before any
				// worker-profile heuristic: a worker marked stale/offline
				// globally may still be actively executing on that host.
				if tk.Host != "" && tk.Host != host {
					continue // foreign host: leave for its owner
				}
				if tk.Host == host && tk.Pid > 0 && alive(tk.Pid) {
					continue // live executor elsewhere is mid-dispatch; never steal it
				}
				if tk.Worker != "" {
					w, werr := e.Store.GetWorkerProfile(tk.Worker)
					if werr != nil || w.Status == "OFFLINE" || w.Status == "" {
						_ = e.Store.Update("StuckAssignedReleased", func(st *core.State) error {
							task, ok := st.Tasks[id]
							if !ok || task.State != "ASSIGNED" {
								return nil
							}
							task.Worker = ""
							task.Pid = 0
							task.Host = ""
							task.Reason = "stuck ASSIGNED on unavailable worker: released for reassignment"
							if err := core.Transition(&task, "BLOCKED"); err != nil {
								return err
							}
							if err := core.Transition(&task, "READY"); err != nil {
								return err
							}
							st.Tasks[id] = task
							return nil
						})
						continue
					}
				}
				_ = e.Store.Update("StuckAssignedReleased", func(st *core.State) error {
					task, ok := st.Tasks[id]
					if !ok || task.State != "ASSIGNED" {
						return nil
					}
					task.Worker = ""
					task.Pid = 0
					task.Host = ""
					task.Reason = "stuck ASSIGNED after interrupted dispatch: released for reassignment"
					if err := core.Transition(&task, "BLOCKED"); err != nil {
						return err
					}
					if err := core.Transition(&task, "READY"); err != nil {
						return err
					}
					st.Tasks[id] = task
					return nil
				})
			}
		}
	}
	for {
		st, _, err := e.Store.Load()
		if err != nil {
			return reports, err
		}
		plan, err := e.ComputePlan(st, projectID)
		if err != nil {
			return reports, err
		}
		batch := selectBatch(st, plan.Executable, e.Cfg.Parallelism)
		if len(batch) == 0 {
			return reports, nil
		}
		if dryRun {
			for _, t := range batch {
				reports = append(reports, TaskReport{TaskID: t.ID, Outcome: "PLANNED", Detail: strings.Join(t.Command, " ")})
			}
			return reports, nil
		}

		// Build worker->tasks mapping for this batch
		workerTasks := make(map[string][]core.Task)
		for _, t := range batch {
			workerID := t.Worker
			if workerID == "" && e.Cfg.WorkerAssignment {
				// Try to find an available worker for this task
				workerID = e.findAvailableWorker(st, projectID, t)
			}
			if workerID == "" {
				workerID = "local-harness" // fallback
			}
			workerTasks[workerID] = append(workerTasks[workerID], t)
		}

		var wg sync.WaitGroup
		var mu sync.Mutex
		for workerID, tasks := range workerTasks {
			for _, t := range tasks {
				wg.Add(1)
				go func(workerID string, t core.Task) {
					defer wg.Done()
					h := e.workerHarness(workerID)
					taskCtx := ctx
					if e.TaskContext != nil {
						var cancel context.CancelFunc
						taskCtx, cancel = e.TaskContext(ctx, t.ID)
						defer cancel()
					}
					// Registered workers have bounded concurrency: claim a slot
					// before running and release it afterwards. An unregistered
					// worker id (the local fallback) has no load accounting.
					claimed := false
					if _, wErr := e.Store.GetWorkerProfile(workerID); wErr == nil {
						if cErr := e.Store.ClaimWorkerSlot(workerID, e.workerStaleAfter()); cErr != nil {
							// Worker disappeared or is overloaded: release the
							// logical Task back to READY so the next cycle
							// reassigns it to a compatible worker instead of
							// leaving it stuck ASSIGNED on a dead worker.
							mu.Lock()
							reports = append(reports, TaskReport{TaskID: t.ID, Outcome: "ERROR", Detail: "worker unavailable: " + cErr.Error()})
							mu.Unlock()
							if uerr := e.Store.Update("WorkerUnavailableRelease", func(st *core.State) error {
								task, ok := st.Tasks[t.ID]
								if !ok || task.State != "ASSIGNED" {
									return nil
								}
								task.Worker = ""
								task.Reason = "worker unavailable: released for reassignment"
								if err := core.Transition(&task, "BLOCKED"); err != nil {
									return err
								}
								if err := core.Transition(&task, "READY"); err != nil {
									return err
								}
								st.Tasks[t.ID] = task
								return nil
							}); uerr != nil {
								mu.Lock()
								reports = append(reports, TaskReport{TaskID: t.ID, Outcome: "ERROR", Detail: "release: " + uerr.Error()})
								mu.Unlock()
							}
							return
						}
						claimed = true
					}
					rep := e.executeTask(taskCtx, h, projectID, t)
					if claimed {
						_ = e.Store.ReleaseWorkerSlot(workerID)
					}
					mu.Lock()
					reports = append(reports, rep)
					mu.Unlock()
				}(workerID, t)
			}
		}
		wg.Wait()
	}
}

// RunModelDrivenCycle executes one model-driven Circular cycle:
// 1. Reconstruct project state and check for new work
// 2. Run discovery if backlog is empty or stale
// 3. Prioritize backlog items
// 4. Execute normal RunOnce cycle
// 5. Update circular continuity context
func (e Engine) RunModelDrivenCycle(ctx context.Context, projectID string, dryRun bool) ([]TaskReport, error) {
	// Load project to check configuration
	st, _, err := e.Store.Load()
	if err != nil {
		return nil, err
	}
	p, ok := st.Projects[projectID]
	if !ok {
		return nil, fmt.Errorf("project %s not found", projectID)
	}

	// Operating modes gate all execution and model spend: only autonomous
	// modes permit discovery/prioritization/model calls. Other modes fall back
	// to the deterministic RunOnce, whose Ready() gate refuses execution.
	mode := core.EffectiveMode(p)
	if mode != "AUTONOMOUS_EXECUTION" && mode != "MAINTENANCE" && p.Mode != "MODEL_DRIVEN" {
		return e.RunOnce(ctx, projectID, dryRun)
	}

	// No model configured for the project: model-driven discovery is not
	// possible, so the cycle is an ordinary execution cycle.
	if p.Model == "" {
		return e.RunOnce(ctx, projectID, dryRun)
	}

	// A model is configured, so a router is required for the model-driven path.
	if e.Router == nil {
		return nil, fmt.Errorf("model-driven cycle requires a configured model router (project model %q)", p.Model)
	}

	// Dry run is a read-only preview: no model calls (no spend, no discovery
	// persistence) and no state mutations. It reports the currently executable
	// tasks that a real cycle would start with.
	if dryRun {
		return e.RunOnce(ctx, projectID, true)
	}

	// 1. Check if backlog needs refresh (including staleness detection)
	backlogItems, err := e.Store.GetBacklogItems(projectID, []string{
		discovery.BacklogStateBacklog,
		discovery.BacklogStateReady,
		discovery.BacklogStateAssigned,
		discovery.BacklogStateInProgress,
	})
	if err != nil {
		return nil, fmt.Errorf("load backlog: %w", err)
	}

	// 2. Run discovery if backlog is empty, only has COMPLETED items, or has stale items
	needsDiscovery := len(backlogItems) == 0
	if !needsDiscovery {
		hasActive := false
		hasStale := false
		for _, b := range backlogItems {
			if b.State != discovery.BacklogStateCompleted && b.State != discovery.BacklogStateCancelled {
				hasActive = true
				// Check staleness
				if b.LastDiscoveryAt != nil && b.DiscoveryTTL != "" {
					ttl, err := time.ParseDuration(b.DiscoveryTTL)
					if err == nil && time.Since(*b.LastDiscoveryAt) > ttl {
						hasStale = true
					}
				}
			}
		}
		needsDiscovery = !hasActive || hasStale
		if hasStale {
			fmt.Fprintf(os.Stderr, "info: backlog has stale items, triggering re-discovery\n")
		}
	}

	if needsDiscovery {
		// Budget check before discovery: honour the project budget when set,
		// otherwise the global ceiling.
		if err := e.checkModelBudget(projectID); err != nil {
			return nil, err
		}

		// Run discovery. DiscoverAndPersist reconciles against existing tasks
		// and backlog, persists accepted items as backlog (with staleness TTL
		// and model cost) and mirrors them to persistent problems; it must not
		// be reconciled/converted a second time here or duplicates are created.
		// A model/provider failure must not terminate the cycle while
		// deterministic inspection and authorized work can continue.
		if _, _, err := e.DiscoverAndPersist(ctx, projectID, p.Model); err != nil {
			fmt.Fprintf(os.Stderr, "warning: model discovery failed (continuing with deterministic work): %v\n", err)
		}
	}

	// 3. Prioritize backlog
	backlogItems, err = e.Store.GetBacklogItems(projectID, []string{
		discovery.BacklogStateBacklog,
		discovery.BacklogStateReady,
	})
	if err != nil {
		return nil, fmt.Errorf("load backlog for prioritization: %w", err)
	}

	if len(backlogItems) > 0 {
		constraints := e.collectConstraints(st, projectID)
		_, _, err := e.PrioritizeBacklog(ctx, projectID, p.Model)
		if err != nil {
			// Log but don't fail - prioritization is advisory
			fmt.Fprintf(os.Stderr, "warning: prioritization failed: %v\n", err)
		}
		_ = constraints // avoid unused warning
	}

	// 3b. Autonomous problem → task generation: when the project has a
	// workspace and model, run deterministic inspection + allow-listed
	// verification, persist findings, and promote unresolved inspection
	// problems into READY autofix tasks (no manual seeding required).
	if strings.TrimSpace(p.Workspace) != "" {
		_, _, _ = e.InspectWorkspace(projectID)
		_, _, _ = e.VerifyWorkspace(ctx, projectID)
		_, _ = e.AutoPromoteProblems(projectID)
	}

	// 4. Run normal execution cycle. RunOnce refreshes the circular continuity
	// context from the resulting state.
	reports, err := e.RunOnce(ctx, projectID, dryRun)
	return reports, err
}

func (e Engine) executeTask(ctx context.Context, h harness.Harness, projectID string, t core.Task) TaskReport {
	// READY -> ASSIGNED
	workerID := t.Worker
	if workerID == "" {
		workerID = "local-harness"
	}
	if err := e.Store.Update("TaskAssigned", func(st *core.State) error {
		task, ok := st.Tasks[t.ID]
		if !ok || task.State != "READY" {
			return fmt.Errorf("task %s is not READY", t.ID)
		}
		task.Worker = workerID
		host, _ := os.Hostname()
		task.Host = host
		task.Pid = os.Getpid()
		if err := core.Transition(&task, "ASSIGNED"); err != nil {
			return err
		}
		st.Tasks[t.ID] = task
		return nil
	}); err != nil {
		return TaskReport{TaskID: t.ID, Outcome: "ERROR", Detail: err.Error()}
	}

	// ASSIGNED -> RUNNING (record executor identity for recovery)
	execID := core.ID("exec")
	execStarted := time.Now().UTC()
	if err := e.Store.Update("ExecutionStarted", func(st *core.State) error {
		task, ok := st.Tasks[t.ID]
		if !ok || task.State != "ASSIGNED" {
			return fmt.Errorf("task %s is not ASSIGNED", t.ID)
		}
		host, _ := os.Hostname()
		task.Host = host
		task.Pid = os.Getpid()
		task.Heartbeat = time.Now().UTC().Format(time.RFC3339)
		if err := core.Transition(&task, "RUNNING"); err != nil {
			return err
		}
		st.Tasks[t.ID] = task
		return nil
	}); err != nil {
		return TaskReport{TaskID: t.ID, Outcome: "ERROR", Detail: err.Error()}
	}

	// Persist execution start record
	if err := e.Store.SaveExecution(&core.Execution{
		ID:        execID,
		ProjectID: projectID,
		TaskID:    t.ID,
		WorkerID:  workerID,
		HarnessID: "local",
		Status:    "RUNNING",
		StartedAt: execStarted,
		Command:   t.Command,
	}); err != nil {
		e.releaseInfrastructureFailure(t.ID, "execution record: "+err.Error())
		return TaskReport{TaskID: t.ID, Outcome: "ERROR", Detail: fmt.Sprintf("execution record: %v", err)}
	}

	timeout := t.TimeoutSeconds
	if timeout <= 0 {
		timeout = 300
	}
	// Workspace containment at the execution boundary: a task may only run in
	// its authorized workspace, never in the filesystem root or outside an
	// explicitly configured project workspace directory.
	projectWS := ""
	if st, _, lerr := e.Store.Load(); lerr == nil {
		projectWS = st.Projects[projectID].Workspace
	}
	if err := validateTaskWorkspace(e.CircularRoot(), projectWS, t.Workspace); err != nil {
		e.releaseInfrastructureFailure(t.ID, "workspace rejected: "+err.Error())
		return TaskReport{TaskID: t.ID, Outcome: "ERROR", Detail: err.Error()}
	}
	// The executor owns workspace provisioning: an isolated directory per task.
	if err := os.MkdirAll(t.Workspace, 0o755); err != nil {
		e.releaseInfrastructureFailure(t.ID, "workspace provisioning failed: "+err.Error())
		return TaskReport{TaskID: t.ID, Outcome: "ERROR", Detail: err.Error()}
	}

	var ev core.Evidence
	autoFixed := false
	var failKind string
	var retryAfter int
	var partial string
	if t.Mode == "autofix" {
		var err error
		ev, err = e.runAutoFixTask(ctx, t, projectID)
		if err != nil {
			if f := models.AsFailure(err); f != nil {
				failKind = string(f.Kind)
				retryAfter = f.RetryAfter
				partial = f.Partial
			}
			ev = core.Evidence{
				ID: core.ID("ev"), ProjectID: projectID, TaskID: t.ID,
				Claim: "Autofix task applied a verified source fix", Source: "autofix:" + t.Model,
				Level: "E2", Outcome: "FAIL",
				Environment: runtime.GOOS + "/" + runtime.GOARCH,
				Limitations: err.Error(), ExitCode: -1, At: time.Now().UTC(),
			}
		} else {
			autoFixed = true
		}
	} else if t.Mode == "model" {
		var err error
		ev, err = e.runModelTask(ctx, t, projectID, execID)
		if err != nil {
			if f := models.AsFailure(err); f != nil {
				failKind = string(f.Kind)
				retryAfter = f.RetryAfter
				partial = f.Partial
			}
			ev = core.Evidence{
				ID: core.ID("ev"), ProjectID: projectID, TaskID: t.ID,
				Claim: "Model task produced a response", Source: "model:" + t.Model,
				Level: "E5", Outcome: "FAIL",
				Environment: runtime.GOOS + "/" + runtime.GOARCH,
				Limitations: err.Error(), ExitCode: -1, At: time.Now().UTC(),
			}
		}
	} else {
		res := h.Run(ctx, harness.Package{
			ID: t.ID, Command: t.Command, Workspace: t.Workspace, TimeoutSeconds: timeout,
		})
		if res.Error != "" && res.ExitCode == -1 {
			// The process did not exit normally: classify before evidence so
			// recovery can reconcile rather than blind-retry. Timeouts are
			// retryable with backoff; other harness failures (spawn/crash)
			// require workspace reconciliation first.
			low := strings.ToLower(res.Error)
			if strings.Contains(low, "timeout") || strings.Contains(low, "signal: killed") || strings.Contains(low, "context deadline") {
				failKind = string(models.KindTimeout)
			} else {
				failKind = "HARNESS_CRASH"
			}
		}
		claim := fmt.Sprintf("Task command exited with status %d", res.ExitCode)
		if res.ExitCode == 0 {
			claim = "Task command exited with status 0"
		} else if res.Error != "" {
			claim = "Task command did not complete cleanly: " + res.Error
		}
		ev = core.Evidence{
			ID:          core.ID("ev"),
			ProjectID:   projectID,
			TaskID:      t.ID,
			Claim:       claim,
			Source:      strings.Join(t.Command, " "),
			Level:       "E2",
			Outcome:     "FAIL",
			Output:      res.Output,
			ExitCode:    res.ExitCode,
			Environment: fmt.Sprintf("%s/%s", runtime.GOOS, runtime.GOARCH),
			Limitations: limitations(res),
			At:          time.Now().UTC(),
		}
		if res.ExitCode == 0 {
			ev.Outcome = "PASS"
			ev.Classification = "INFERRED"
		} else {
			ev.Classification = "UNKNOWN"
		}
		if res.Truncated {
			ev.Limitations += "; output truncated at 64KiB"
		}
	}
	ev.Digest = EvidenceDigest(ev)

	// A cancelled context is a cancellation request that reached the executor:
	// record CANCELLED (not FAILED) and do not schedule a retry. A command that
	// already exited 0 is not relabelled cancelled.
	cancelled := ctx.Err() == context.Canceled && ev.Outcome != "PASS"

	// Execution result, evidence, and retry decision in one journal step.
	if err := e.Store.Update("ExecutionRecorded", func(st *core.State) error {
		st.Evidence[ev.ID] = ev
		task, ok := st.Tasks[t.ID]
		if !ok || task.State != "RUNNING" {
			return fmt.Errorf("task %s is not RUNNING", t.ID)
		}
		var terr error
		if cancelled {
			task.Reason = "cancelled by user"
			task.FailureKind = ""
			task.RetryAfterSecs = 0
			task.NextRetryAt = nil
			terr = core.Transition(&task, "CANCELLED")
		} else if ev.Outcome == "PASS" {
			task.FailureKind = ""
			task.RetryAfterSecs = 0
			task.NextRetryAt = nil
			terr = core.Transition(&task, "REVIEW_REQUIRED")
		} else {
			// Agent Failure != Task Failure: a failed execution attempt moves
			// the logical Task to WAITING, never directly to terminal FAILED.
			// The Task's identity, progress and history are preserved for
			// recovery, retry, or reassignment by Praxion.
			task.Reason = strings.TrimSpace(fmt.Sprintf("attempt failed: exit=%d %s", ev.ExitCode, ev.Limitations))
			task.Retries++
			task.NextRetryAt = nil
			if failKind != "" {
				task.FailureKind = failKind
				task.RetryAfterSecs = retryAfter
			}
			terr = core.Transition(&task, "WAITING")
		}
		if terr != nil {
			return terr
		}
		st.Tasks[t.ID] = task
		return nil
	}); err != nil {
		return TaskReport{TaskID: t.ID, Outcome: "ERROR", Detail: err.Error()}
	}

	if cancelled {
		endedAt := time.Now().UTC()
		if err := e.Store.SaveExecution(&core.Execution{
			ID:         execID,
			ProjectID:  projectID,
			TaskID:     t.ID,
			Status:     "CANCELLED",
			EndedAt:    &endedAt,
			Error:      "cancelled by user",
			EvidenceID: ev.ID,
			ExitCode:   ev.ExitCode,
		}); err != nil {
			return TaskReport{TaskID: t.ID, Outcome: "ERROR", Detail: fmt.Sprintf("execution record: %v", err)}
		}
		_ = e.Store.SyncBacklogForTask(t.ID, "CANCELLED")
		return TaskReport{TaskID: t.ID, Outcome: "CANCELLED", Detail: "cancelled by user", Evidence: ev.ID}
	}

	if ev.Outcome != "PASS" {
		return e.recoverFailedAttempt(projectID, t.ID, ev, failKind, retryAfter, partial, execID)
	}

	// REVIEW_REQUIRED -> INTEGRATION_REQUIRED.
	if err := e.Store.Update("ReviewCompleted", func(st *core.State) error {
		task, ok := st.Tasks[t.ID]
		if !ok || task.State != "REVIEW_REQUIRED" {
			return fmt.Errorf("task %s is not REVIEW_REQUIRED", t.ID)
		}
		if err := core.Transition(&task, "INTEGRATION_REQUIRED"); err != nil {
			return err
		}
		st.Tasks[t.ID] = task
		return nil
	}); err != nil {
		return TaskReport{TaskID: t.ID, Outcome: "ERROR", Detail: err.Error()}
	}

	// Independent verification: a verify command re-executes the acceptance
	// check. Without one, the completion claim stays INFERRED, never VERIFIED.
	classification := "INFERRED"
	if autoFixed {
		// runAutoFixTask already applied the model edits and verified them in
		// the workspace; the evidence is E2 PASS.
		classification = "VERIFIED"
	} else if len(t.Verify) > 0 {
		vres := h.Run(ctx, harness.Package{
			ID: t.ID + "-verify", Command: t.Verify, Workspace: t.Workspace, TimeoutSeconds: timeout,
		})
		verifyEv := core.Evidence{
			ID:          core.ID("ev"),
			ProjectID:   projectID,
			TaskID:      t.ID,
			Claim:       "Independent verification command exited with status 0",
			Source:      strings.Join(t.Verify, " "),
			Level:       "E2",
			Outcome:     "FAIL",
			Output:      vres.Output,
			ExitCode:    vres.ExitCode,
			Environment: fmt.Sprintf("%s/%s", runtime.GOOS, runtime.GOARCH),
			Limitations: limitations(vres),
			At:          time.Now().UTC(),
		}
		if vres.ExitCode == 0 {
			verifyEv.Outcome = "PASS"
			verifyEv.Classification = "VERIFIED"
		} else {
			verifyEv.Classification = "UNKNOWN"
		}
		if vres.Truncated {
			verifyEv.Limitations += "; output truncated at 64KiB"
		}
		verifyEv.Digest = EvidenceDigest(verifyEv)

		if err := e.Store.Update("VerificationRecorded", func(st *core.State) error {
			st.Evidence[verifyEv.ID] = verifyEv
			task, ok := st.Tasks[t.ID]
			if !ok || task.State != "INTEGRATION_REQUIRED" {
				return fmt.Errorf("task %s is not INTEGRATION_REQUIRED", t.ID)
			}
			var terr error
			if vres.ExitCode == 0 {
				terr = nil
			} else {
				// Verification is Task-level evidence that the produced work
				// does not satisfy acceptance criteria. It is not proof that
				// the objective is impossible: the attempt moves the Task to
				// WAITING for bounded recovery, not terminal FAILED.
				task.Reason = "verification failed: " + verifyEv.Source
				task.Retries++
				task.FailureKind = ""
				task.NextRetryAt = nil
				terr = core.Transition(&task, "WAITING")
			}
			if terr != nil {
				return terr
			}
			st.Tasks[t.ID] = task
			return nil
		}); err != nil {
			return TaskReport{TaskID: t.ID, Outcome: "ERROR", Detail: err.Error()}
		}
		if vres.ExitCode != 0 {
			return e.recoverFailedAttempt(projectID, t.ID, verifyEv, "", 0, "", execID)
		}
		classification = "VERIFIED"
	}

	// INTEGRATION_REQUIRED -> COMPLETED.
	if err := e.Store.Update("TaskCompleted", func(st *core.State) error {
		task, ok := st.Tasks[t.ID]
		if !ok || task.State != "INTEGRATION_REQUIRED" {
			return fmt.Errorf("task %s is not INTEGRATION_REQUIRED", t.ID)
		}
		if err := core.Transition(&task, "COMPLETED"); err != nil {
			return err
		}
		task.Reason = ""
		st.Tasks[t.ID] = task
		p := st.Projects[projectID]
		p.Progress++
		st.Projects[projectID] = p
		return nil
	}); err != nil {
		endedAt := time.Now().UTC()
		if err := e.Store.SaveExecution(&core.Execution{
			ID:         execID,
			ProjectID:  projectID,
			TaskID:     t.ID,
			Status:     "FAILED",
			EndedAt:    &endedAt,
			Error:      err.Error(),
			EvidenceID: ev.ID,
		}); err != nil {
			return TaskReport{TaskID: t.ID, Outcome: "ERROR", Detail: fmt.Sprintf("execution record: %v", err)}
		}
		return TaskReport{TaskID: t.ID, Outcome: "ERROR", Detail: err.Error()}
	}
	endedAt := time.Now().UTC()
	if err := e.Store.SaveExecution(&core.Execution{
		ID:         execID,
		ProjectID:  projectID,
		TaskID:     t.ID,
		Status:     "COMPLETED",
		EndedAt:    &endedAt,
		Result:     classification,
		EvidenceID: ev.ID,
	}); err != nil {
		return TaskReport{TaskID: t.ID, Outcome: "ERROR", Detail: fmt.Sprintf("execution record: %v", err)}
	}
	_ = e.Store.SyncBacklogForTask(t.ID, "COMPLETED")
	_ = e.Store.SyncProblemForTask(t.ID, classification, ev.ID)
	if e.APIRouter != nil {
		quality := 0.6
		if classification == "VERIFIED" {
			quality = 1.0
		}
		e.APIRouter.RecordOutcome(execID, true, classification == "VERIFIED", quality, "task-outcome")
	}
	return TaskReport{TaskID: t.ID, Outcome: "COMPLETED", Detail: classification, Evidence: ev.ID}
}

// releaseInfrastructureFailure preserves the logical Task when the executor
// cannot even start it (workspace/record failure): the Task moves from RUNNING
// to WAITING with the reason instead of being left stuck as RUNNING.
func (e Engine) releaseInfrastructureFailure(taskID, reason string) {
	_ = e.Store.Update("TaskInfrastructureFailure", func(st *core.State) error {
		task, ok := st.Tasks[taskID]
		if !ok || task.State != "RUNNING" {
			return nil
		}
		task.Reason = "executor infrastructure failure: " + reason
		task.Retries++
		task.FailureKind = "HARNESS_CRASH"
		task.Pid = 0
		task.Host = ""
		if err := core.Transition(&task, "WAITING"); err != nil {
			return err
		}
		st.Tasks[taskID] = task
		return nil
	})
}

func limitations(r harness.Result) string {
	if r.ExitCode == 0 {
		return "exit-status only; does not by itself prove full task acceptance"
	}
	if r.Error != "" {
		return r.Error
	}
	return fmt.Sprintf("nonzero exit %d", r.ExitCode)
}

// EvidenceDigest fingerprints an evidence record for integrity checks.
func EvidenceDigest(e core.Evidence) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%s|%s|%d|%s", e.Claim, e.Source, e.Outcome, e.Output, e.ExitCode, e.At.Format(time.RFC3339Nano))
	return hex.EncodeToString(h.Sum(nil))
}

// updateCircularContext updates the circular continuity context with execution results.
func (e Engine) updateCircularContext(projectID string, reports []TaskReport) {
	st, _, err := e.Store.Load()
	if err != nil {
		return
	}
	ctx, err := circular.LoadContext(e.CircularRoot())
	if err != nil || ctx == nil {
		ctx = &circular.Context{Version: "1.0"}
	}
	ctx.UpdateFromState(st, projectID)

	// Update current milestone based on execution
	completed := 0
	failed := 0
	for _, r := range reports {
		if r.Outcome == "COMPLETED" {
			completed++
		} else if r.Outcome == "FAILED" || r.Outcome == "ERROR" {
			failed++
		}
	}
	if completed > 0 {
		ctx.CurrentMilestone = fmt.Sprintf("Executed %d task(s)", completed)
		if failed > 0 {
			ctx.CurrentMilestone += fmt.Sprintf(", %d failed", failed)
		}
	}

	// Update next steps
	var nextSteps []string
	st, _, _ = e.Store.Load()
	for _, t := range st.Tasks {
		if t.ProjectID == projectID && t.State == "READY" {
			nextSteps = append(nextSteps, fmt.Sprintf("Execute: %s (%s)", t.Title, t.ID))
			if len(nextSteps) >= 5 {
				break
			}
		}
	}
	ctx.SetNextSteps(nextSteps)

	_ = circular.SaveContext(e.CircularRoot(), ctx)
}

// CircularRoot returns the workspace root for circular context files.
func (e Engine) CircularRoot() string {
	// Derive the workspace root from the store path. When the store lives at
	// <root>/.praxion/praxion.db the root is <root>; when a caller supplies an
	// arbitrary db path (e.g. tests or embedded use) use the directory that
	// contains the store, never the filesystem root. Tests storing the db
	// directly in a temp dir therefore write their context inside that temp
	// dir rather than a shared directory such as /tmp.
	dir := filepath.Dir(e.Store.Path)
	if filepath.Base(dir) == ".praxion" {
		return filepath.Dir(dir)
	}
	return dir
}

// getTotalModelCost returns the cumulative model cost for a project. The
// project's SpentUSD is the single authoritative ledger (model tasks reconcile
// through ReconcileBudget; discovery/prioritize/decompose record through
// RecordProjectSpend). Per-item ModelCostUSD is attribution, not an additional
// spend, so it is not summed here.
func (e Engine) getTotalModelCost(projectID string) (float64, error) {
	st, _, err := e.Store.Load()
	if err != nil {
		return 0, err
	}
	if p, ok := st.Projects[projectID]; ok {
		return p.SpentUSD, nil
	}
	return 0, nil
}

// workerStaleAfter returns the configured worker heartbeat staleness limit
// (default 10 minutes).
func (e Engine) workerStaleAfter() time.Duration {
	if e.Cfg.WorkerStaleAfter != "" {
		if d, err := time.ParseDuration(e.Cfg.WorkerStaleAfter); err == nil && d > 0 {
			return d
		}
	}
	return 10 * time.Minute
}
