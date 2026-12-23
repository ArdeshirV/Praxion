// Package cli implements the Praxion command-line interface.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"net/http"

	"praxion/internal/api"
	"praxion/internal/apirouter"
	"praxion/internal/circular"
	"praxion/internal/core"
	"praxion/internal/decomposition"
	"praxion/internal/discovery"
	"praxion/internal/engine"
	"praxion/internal/harness"
	"praxion/internal/integration"
	"praxion/internal/mcp"
	"praxion/internal/models"
	"praxion/internal/skills"
)

const workspaceDir = ".praxion"

// App resolves the workspace and holds shared services.
type App struct {
	root  string
	store core.Store
	cfg   engine.Config
}

func workspaceRoot() (string, error) {
	if v := os.Getenv("PRAXION_DIR"); v != "" {
		return v, nil
	}
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if fi, err := os.Stat(filepath.Join(dir, workspaceDir)); err == nil && fi.IsDir() {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("no Praxion workspace found; run 'praxion init' or set PRAXION_DIR")
		}
		dir = parent
	}
}

func Open() (*App, error) {
	root, err := workspaceRoot()
	if err != nil {
		return nil, err
	}
	a := &App{root: root, store: core.Store{Path: filepath.Join(root, workspaceDir, "praxion.db")}}
	cfgPath := filepath.Join(root, workspaceDir, "config.json")
	b, err := os.ReadFile(cfgPath)
	if err == nil {
		if err := json.Unmarshal(b, &a.cfg); err != nil {
			return nil, fmt.Errorf("invalid config %s: %w", cfgPath, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	} else {
		a.cfg = engine.DefaultConfig()
	}
	if a.cfg.NoProgressThreshold == 0 {
		a.cfg.NoProgressThreshold = 10
	}
	if err := a.cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid config %s: %w", cfgPath, err)
	}
	if a.cfg.Parallelism == 0 {
		a.cfg.Parallelism = 1
	}
	return a, nil
}

func (a *App) Project(idOrName string) (core.Project, error) {
	st, _, err := a.store.Load()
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

// newEngine builds an Engine with the workspace model router when configured.
func (a *App) newEngine() engine.Engine {
	eng := engine.Engine{Store: a.store, Cfg: a.cfg, SkillRoots: a.skillRoots()}
	if r, err := a.modelRouter(); err == nil {
		eng.Router = r
	}
	ar, scope, aerr := a.apiRouter()
	if aerr != nil {
		eng.APIRouterErr = aerr
	} else if ar != nil && len(ar.Cfg.Endpoints) > 0 {
		_ = scope
		eng.APIRouter = ar
	}
	return eng
}

// apiRouter resolves dual-scope API configuration and experience stores. An
// invalid project-local apis.json is a hard error (never a silent fallback).
func (a *App) apiRouter() (*apirouter.Router, apirouter.Resolved, error) {
	res, err := apirouter.ResolveConfig(a.root)
	if err != nil {
		return nil, apirouter.Resolved{}, err
	}
	if res.Scope == "none" {
		return nil, res, nil
	}
	sysPath, _ := apirouter.SystemExperiencePath()
	projExp := &apirouter.Experience{Path: apirouter.ProjectExperiencePath(a.root)}
	sysExp := &apirouter.Experience{Path: sysPath}
	r, err := apirouter.New(res.Config, res.Scope, projExp, sysExp, projExp)
	if err != nil {
		return nil, res, err
	}
	return r, res, nil
}

func (a *App) ResetNoProgress(p core.Project) {
	if err := (engine.Engine{Store: a.store, Cfg: a.cfg}).UserCommand(p.ID); err != nil {
		fmt.Fprintf(os.Stderr, "warning: %v\n", err)
	}
}

// ResetAllNoProgress clears the no-progress counter of every project with a
// nonzero counter (any non-continuation command resets it).
func (a *App) ResetAllNoProgress() {
	st, _, err := a.store.Load()
	if err != nil {
		return
	}
	for id, p := range st.Projects {
		if p.NoProgress != 0 {
			a.ResetNoProgress(st.Projects[id])
		}
	}
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func exitErr(err error) {
	fmt.Fprintln(os.Stderr, "praxion: "+err.Error())
	os.Exit(1)
}

// Run executes the CLI. It returns the process exit code.
func Run(args []string) int {
	if len(args) == 0 {
		usage()
		return 2
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "help", "-h", "--help":
		usage()
		return 0
	case "version", "--version":
		fmt.Printf("praxion %s (%s/%s, go toolchain)\n", core.Version, runtime.GOOS, runtime.GOARCH)
		return 0
	case "init":
		return cmdInit(rest)
	}
	app, err := Open()
	if err != nil {
		exitErr(err)
	}
	// Circular no-progress policy: any command other than the continuation
	// command itself resets the consecutive no-progress counter.
	if cmd != "continue" {
		app.ResetAllNoProgress()
	}
	switch cmd {
	case "project":
		return app.cmdProject(rest)
	case "requirement":
		return app.cmdRequirement(rest)
	case "subproject":
		return app.cmdSubproject(rest)
	case "task":
		return app.cmdTask(rest)
	case "dep":
		return app.cmdDep(rest)
	case "plan":
		return app.cmdPlan(rest)
	case "run":
		return app.cmdRun(rest, false)
	case "continue":
		return app.cmdRun(rest, true)
	case "pause", "stop", "activate":
		return app.cmdLifecycle(cmd, rest)
	case "recover":
		return app.cmdRecover(rest)
	case "checkpoint":
		return app.cmdCheckpoint(rest)
	case "journal":
		return app.cmdJournal(rest)
	case "evidence":
		return app.cmdEvidence(rest)
	case "report":
		return app.cmdReport(rest)
	case "doctor":
		return app.cmdDoctor(rest)
	case "backup":
		return app.cmdBackup(rest)
	case "restore":
		return app.cmdRestore(rest)
	case "config":
		return app.cmdConfig(rest)
	case "serve":
		return app.cmdServe(rest)
	case "skill":
		return app.cmdSkill(rest)
	case "model":
		return app.cmdModel(rest)
	case "api":
		return app.cmdAPI(rest)
	case "mcp":
		return app.cmdMCP(rest)
	case "harness":
		return app.cmdHarness(rest)
	case "circular":
		return app.cmdCircular(rest)
	case "discovery":
		return app.cmdDiscovery(rest)
	case "backlog":
		return app.cmdBacklog(rest)
	case "workers":
		return app.cmdWorkers(rest)
	case "cycle":
		return app.cmdCycle(rest)
	case "problem":
		return app.cmdProblem(rest)
	case "inspect":
		return app.cmdInspect(rest)
	default:
		fmt.Fprintf(os.Stderr, "praxion: unknown command %q\n\n", cmd)
		usage()
		return 2
	}
}

func usage() {
	fmt.Print(`praxion — autonomous project engineering framework

Usage:
  praxion init [dir]                     create a workspace
  praxion project create|list|inspect|inspect-workspace|verify-workspace|status|health|decompose|validate|accept|model|budget|mode
  praxion requirement add|list
  praxion subproject create|list|inspect|integrate
  praxion task create|list|inspect|state|approve
  praxion dep add <task> --on <task>
  praxion plan [--project ID]
  praxion run [--project ID] [--dry-run] [--parallel N] [--verify]
  praxion continue                       run one cycle; tracks no-progress
  praxion pause|stop|activate            control continuous development
  praxion recover                        reconcile interrupted executions
  praxion checkpoint create|list|restore [--project P] [--id ID]
  praxion journal                        append-only event history
  praxion evidence add|list|inspect
  praxion report [--project ID] [--json]
  praxion doctor                         validate storage and integrity
  praxion backup <file>                  validated sqlite backup of state
  praxion restore <file>                 restore a validated backup (keeps pre-restore copy)
  praxion config validate
  praxion skill list|inspect
  praxion model list|inspect|route
  praxion api config inspect|validate | endpoints | experience | route | authorize paid | authorizations | decisions | reservations
  praxion mcp serve
  praxion harness list|inspect|test
  praxion circular context|reconstruct|validate|update
  praxion discovery run|list|prioritize|decompose --project P --model MODEL
  praxion backlog list|create|get|update|refresh|promote --project P [--budget] [--staleness] [--ttl TTL]
  praxion workers list|create|get|heartbeat|assignments
  praxion cycle run --project P [--dry-run]
  praxion problem add|list|get|status|update|promote|summary --project P
  praxion version
`)
}

func cmdInit(args []string) int {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	dir := fs.String("dir", "", "workspace directory (default: current)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	root := *dir
	if root == "" && fs.NArg() == 1 {
		root = fs.Arg(0)
	}
	if root == "" {
		var err error
		root, err = os.Getwd()
		if err != nil {
			exitErr(err)
		}
	}
	ws := filepath.Join(root, workspaceDir)
	if err := os.MkdirAll(ws, 0o700); err != nil {
		exitErr(err)
	}
	cfgPath := filepath.Join(ws, "config.json")
	if _, statErr := os.Stat(cfgPath); os.IsNotExist(statErr) {
		cfg, _ := json.MarshalIndent(engine.DefaultConfig(), "", "  ")
		if err := os.WriteFile(cfgPath, cfg, 0o600); err != nil {
			exitErr(err)
		}
	}
	if err := (core.Store{Path: filepath.Join(ws, "praxion.db")}).Init(); err != nil {
		exitErr(err)
	}
	fmt.Printf("initialized workspace at %s\n", ws)
	return 0
}

func (a *App) cmdProject(args []string) int {
	if len(args) == 0 {
		usage()
		return 2
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "create":
		fs := flag.NewFlagSet("project create", flag.ContinueOnError)
		name := fs.String("name", "", "project name (required)")
		objective := fs.String("objective", "", "project objective")
		domain := fs.String("domain", "software", "project domain")
		model := fs.String("model", "", "default model for model-driven operations")
		budget := fs.Float64("budget", 0, "project model-cost budget in USD (0 = unbounded)")
		workspace := fs.String("workspace", "", "source directory to inspect for this project")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if *name == "" {
			exitErr(errors.New("--name is required"))
		}
		if *budget < 0 {
			exitErr(errors.New("--budget must be >= 0"))
		}
		ws := strings.TrimSpace(*workspace)
		if ws != "" {
			ws = filepath.Clean(ws)
			if !filepath.IsAbs(ws) {
				ws = filepath.Join(a.root, ws)
			}
			if fi, werr := os.Stat(ws); werr != nil || !fi.IsDir() {
				exitErr(fmt.Errorf("--workspace %s is not a directory", *workspace))
			}
		}
		var createdID string
		err := a.store.Update("ProjectCreated", func(st *core.State) error {
			for _, p := range st.Projects {
				if p.Name == *name {
					return fmt.Errorf("project %q already exists", *name)
				}
			}
			p := core.Project{
				ID: core.ID("prj"), Name: *name, Objective: *objective, Domain: *domain,
				CreatedAt: time.Now().UTC().Format(time.RFC3339),
				Mode:      "AUTONOMOUS_EXECUTION", Mission: "IN_PROGRESS", Development: "ACTIVE",
				Acceptance: "NOT_IMPLEMENTED", Execution: "WAITING",
				Model: *model, BudgetUSD: *budget, Workspace: ws,
			}
			st.Projects[p.ID] = p
			createdID = p.ID
			return nil
		})
		if err != nil {
			exitErr(err)
		}
		fmt.Println(createdID)
		return 0
	case "inspect-workspace":
		fs := flag.NewFlagSet("project inspect-workspace", flag.ContinueOnError)
		proj := fs.String("project", "", "project id or name (required)")
		jsonOut := fs.Bool("json", false, "JSON inspection report")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if *proj == "" {
			exitErr(errors.New("--project is required"))
		}
		p, err := a.Project(*proj)
		if err != nil {
			exitErr(err)
		}
		eng := a.newEngine()
		rep, created, ierr := eng.InspectWorkspace(p.ID)
		if ierr != nil {
			exitErr(ierr)
		}
		if *jsonOut {
			printJSON(rep)
			return 0
		}
		fmt.Print(rep.Observations())
		fmt.Printf("New problems recorded: %d\n", len(created))
		for _, pr := range created {
			fmt.Printf("  %s [%s] %s\n", pr.ID, pr.Severity, pr.Title)
		}
		return 0
	case "verify-workspace":
		fs := flag.NewFlagSet("project verify-workspace", flag.ContinueOnError)
		proj := fs.String("project", "", "project id or name (required)")
		jsonOut := fs.Bool("json", false, "JSON output")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if *proj == "" {
			exitErr(errors.New("--project is required"))
		}
		p, err := a.Project(*proj)
		if err != nil {
			exitErr(err)
		}
		if !modeAllowsWork(core.EffectiveMode(p)) {
			exitErr(fmt.Errorf("project mode %s does not permit workspace verification", core.EffectiveMode(p)))
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		eng := a.newEngine()
		results, created, verr := eng.VerifyWorkspace(ctx, p.ID)
		if verr != nil {
			exitErr(verr)
		}
		if *jsonOut {
			printJSON(map[string]any{"results": results, "created_problems": created})
			return 0
		}
		for _, r := range results {
			status := "PASS"
			if !r.Passed {
				status = "FAIL"
			}
			fmt.Printf("%s  %s (exit=%d %dms)\n", status, r.Command, r.ExitCode, r.DurationMS)
			if !r.Passed && r.Output != "" {
				fmt.Println("  " + strings.ReplaceAll(r.Output, "\n", "\n  "))
			}
		}
		fmt.Printf("New problems recorded: %d\n", len(created))
		return 0
	case "list":
		st, _, err := a.store.Load()
		if err != nil {
			exitErr(err)
		}
		ids := make([]string, 0, len(st.Projects))
		for id := range st.Projects {
			ids = append(ids, id)
		}
		sortStrings(ids)
		for _, id := range ids {
			p := st.Projects[id]
			fmt.Printf("%s  %-24s %-10s dev=%s progress=%d\n", id, p.Name, p.Domain, p.Development, p.Progress)
		}
		return 0
	case "inspect":
		if len(rest) != 1 {
			exitErr(errors.New("usage: praxion project inspect <id>"))
		}
		p, err := a.Project(rest[0])
		if err != nil {
			exitErr(err)
		}
		printJSON(p)
		return 0
	case "status":
		if len(rest) != 1 {
			exitErr(errors.New("usage: praxion project status <id>"))
		}
		p, err := a.Project(rest[0])
		if err != nil {
			exitErr(err)
		}
		return a.printStatus(p)
	case "reassess":
		fs := flag.NewFlagSet("project reassess", flag.ContinueOnError)
		proj := fs.String("project", "", "project id or name (required)")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if *proj == "" {
			exitErr(errors.New("--project is required"))
		}
		p, err := a.Project(*proj)
		if err != nil {
			exitErr(err)
		}
		eng := engine.Engine{Store: a.store, Cfg: a.cfg}
		ra, err := eng.ReassessProject(p.ID, "explicit reassessment")
		if err != nil {
			exitErr(err)
		}
		printJSON(ra)
		return 0
	case "health":
		fs := flag.NewFlagSet("project health", flag.ContinueOnError)
		proj := fs.String("project", "", "project id or name (required)")
		jsonOut := fs.Bool("json", false, "JSON output")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if *proj == "" {
			exitErr(errors.New("--project is required"))
		}
		p, err := a.Project(*proj)
		if err != nil {
			exitErr(err)
		}
		h, err := integration.ComputeHealth(a.store, p.ID)
		if err != nil {
			exitErr(err)
		}
		if *jsonOut {
			printJSON(h)
			return 0
		}
		fmt.Printf("health: %s (%s)\n", h.Name, h.ProjectID)
		fmt.Printf("  development=%s acceptance=%s execution=%s ready_for_acceptance=%v\n",
			h.Development, h.Acceptance, h.Execution, h.ReadyForAccept)
		fmt.Printf("  task states: %v\n", h.TaskStates)
		fmt.Printf("  evidence outcomes: %v\n", h.Evidence)
		fmt.Printf("  problems: total=%d open=%d critical_open=%d\n", h.Problems.Total, h.Problems.Open, h.Problems.CriticalOpen)
		fmt.Printf("  budget: $%.4f spent $%.4f reserved $%.4f remaining $%.4f exhausted=%v\n",
			h.Budget.BudgetUSD, h.Budget.SpentUSD, h.Budget.ReservedUSD, h.Budget.RemainingUSD, h.Budget.Exhausted)
		if len(h.Incomplete) > 0 {
			fmt.Printf("  incomplete tasks: %d\n", len(h.Incomplete))
		}
		if len(h.Blocked) > 0 {
			fmt.Println("  blocked/failed:")
			for _, b := range h.Blocked {
				fmt.Println("    " + b)
			}
		}
		return 0
	case "validate":
		p, jf := a.resolveProjectFlag(rest)
		st, _, err := a.store.Load()
		if err != nil {
			exitErr(err)
		}
		v := integration.ValidateProject(st, p.ID)
		if jf {
			printJSON(v)
			return 0
		}
		fmt.Printf("validation for %s: ready_for_acceptance=%v\n", p.Name, v.Ready)
		for _, sp := range v.Subprojects {
			fmt.Printf("  %s %-20s integration=%s tasks=%d completed=%d evidence=%d\n", sp.ID, sp.Name, sp.Integration, sp.Tasks, sp.Completed, sp.WithEvidence)
		}
		for _, t := range v.IncompleteTasks {
			fmt.Println("  incomplete task: " + t)
		}
		for _, f := range v.Findings {
			fmt.Println("  finding: " + f)
		}
		return 0
	case "model":
		fs := flag.NewFlagSet("project model", flag.ContinueOnError)
		proj := fs.String("project", "", "project id or name (required)")
		model := fs.String("model", "", "model name (required)")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if *proj == "" || *model == "" {
			exitErr(errors.New("--project and --model are required"))
		}
		p, err := a.Project(*proj)
		if err != nil {
			exitErr(err)
		}
		err = a.store.Update("ProjectModelSet", func(st *core.State) error {
			project, ok := st.Projects[p.ID]
			if !ok {
				return fmt.Errorf("project %s not found", p.ID)
			}
			project.Model = *model
			st.Projects[p.ID] = project
			return nil
		})
		if err != nil {
			exitErr(err)
		}
		fmt.Printf("project %s model set to %s\n", p.ID, *model)
		return 0
	case "budget":
		fs := flag.NewFlagSet("project budget", flag.ContinueOnError)
		proj := fs.String("project", "", "project id or name (required)")
		budget := fs.Float64("set", -1, "set the project model-cost budget in USD (0 = unbounded)")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if *proj == "" {
			exitErr(errors.New("--project is required"))
		}
		p, err := a.Project(*proj)
		if err != nil {
			exitErr(err)
		}
		if *budget >= 0 {
			err = a.store.Update("ProjectBudgetSet", func(st *core.State) error {
				project, ok := st.Projects[p.ID]
				if !ok {
					return fmt.Errorf("project %s not found", p.ID)
				}
				project.BudgetUSD = *budget
				st.Projects[p.ID] = project
				return nil
			})
			if err != nil {
				exitErr(err)
			}
		}
		b, spent, reserved, berr := a.store.ProjectBudget(p.ID)
		if berr != nil {
			exitErr(berr)
		}
		fmt.Printf("project %s budget=$%.4f spent=$%.4f reserved=$%.4f\n", p.ID, b, spent, reserved)
		return 0
	case "accept":
		p, _ := a.resolveProjectFlag(rest)
		if p.Acceptance == "ACCEPTED" {
			exitErr(errors.New("project is already ACCEPTED"))
		}
		ev, err := integration.AcceptProject(a.store, p.ID)
		if err != nil {
			exitErr(err)
		}
		fmt.Printf("project %s ACCEPTED (evidence %s)\n", p.Name, ev)
		a.ResetNoProgress(p)
		return 0
	case "mode":
		pos, projVal := scanProjectPair(rest)
		_ = pos
		p, err := a.Project(projVal)
		if err != nil {
			exitErr(err)
		}
		// find --set value
		newMode := ""
		for i := 0; i+1 < len(rest); i++ {
			if rest[i] == "--set" {
				newMode = strings.ToUpper(rest[i+1])
			}
		}
		if strings.HasPrefix(newMode, "-NO-SET-") || newMode == "" {
			fmt.Printf("%s mode=%s\n", p.Name, core.EffectiveMode(p))
			return 0
		}
		if !core.ValidMode(newMode) {
			exitErr(fmt.Errorf("invalid mode %q; valid: %s", newMode, strings.Join(core.OperatingModes, ", ")))
		}
		err = a.store.Update("OperatingModeChanged", func(st *core.State) error {
			pj := st.Projects[p.ID]
			pj.Mode = newMode
			st.Projects[p.ID] = pj
			return nil
		})
		if err != nil {
			exitErr(err)
		}
		fmt.Printf("%s mode=%s\n", p.Name, newMode)
		return 0
	case "decompose":
		// Deterministic PDP analysis of the project structure. It does not
		// invent subprojects; it analyzes what exists.
		p, jf := a.resolveProjectFlag(rest)
		st, _, err := a.store.Load()
		if err != nil {
			exitErr(err)
		}
		report, err := decomposition.Analyze(st, p.ID)
		if err != nil {
			exitErr(err)
		}
		if jf {
			printJSON(report)
			return 0
		}
		fmt.Printf("decomposition analysis for %s\n", p.Name)
		fmt.Println("  subprojects:")
		for _, sp := range report.Subprojects {
			line := fmt.Sprintf("    %s  %-24s %s tasks=%d completed=%d", sp.ID, sp.Name, sp.DerivedStatus, sp.Tasks, sp.CompletedTasks)
			for other, classes := range sp.Couplings {
				line += fmt.Sprintf(" [%s: %s]", other, strings.Join(classes, ","))
			}
			fmt.Println(line)
		}
		fmt.Printf("  integration order: %s\n", strings.Join(report.IntegrationOrder, " -> "))
		for i, g := range report.ParallelGroups {
			fmt.Printf("  parallel group %d: %s\n", i+1, strings.Join(g, ", "))
		}
		if len(report.Findings) > 0 {
			fmt.Println("  findings:")
			for _, f := range report.Findings {
				fmt.Println("    - " + f)
			}
		}
		return 0
	}
	usage()
	return 2
}

func (a *App) printStatus(p core.Project) int {
	st, _, err := a.store.Load()
	if err != nil {
		exitErr(err)
	}
	counts := map[string]int{}
	var blocked []string
	for _, t := range st.Tasks {
		if t.ProjectID != p.ID {
			continue
		}
		counts[t.State]++
		if t.State == "BLOCKED" || t.State == "FAILED" || t.State == "WAITING" {
			blocked = append(blocked, fmt.Sprintf("  %s %s: %s", t.State, t.ID, t.Reason))
		}
	}
	sortStrings(blocked)
	fmt.Printf("project %s (%s)\n  mode=%s mission=%s development=%s acceptance=%s execution=%s\n",
		p.Name, p.Domain, core.EffectiveMode(p), p.Mission, p.Development, p.Acceptance, p.Execution)
	fmt.Printf("  progress=%d no-progress=%d\n", p.Progress, p.NoProgress)
	if p.StopReason != "" {
		fmt.Printf("  stop_reason: %s\n", p.StopReason)
	}
	if p.ResumeReason != "" && p.ResumedAt != nil {
		fmt.Printf("  last_resume: %s at %s\n", p.ResumeReason, p.ResumedAt.Format(time.RFC3339))
	}
	if p.ReassessResult != "" {
		fmt.Printf("  reassessment: %s\n", p.ReassessResult)
	}
	if ps, perr := a.store.ProblemsSummary(p.ID); perr == nil && ps.Total > 0 {
		fmt.Printf("  problems: total=%d open=%d critical_open=%d %v\n", ps.Total, ps.Open, ps.CriticalOpen, ps.ByStatus)
	}
	for _, s := range []string{"DRAFT", "READY", "RUNNING", "WAITING", "REVIEW_REQUIRED", "INTEGRATION_REQUIRED", "COMPLETED", "FAILED", "BLOCKED", "CANCELLED"} {
		if counts[s] > 0 {
			fmt.Printf("  %-22s %d\n", s, counts[s])
		}
	}
	if len(blocked) > 0 {
		fmt.Println("  blocked/failed:")
		for _, b := range blocked {
			fmt.Println(b)
		}
	}
	return 0
}

func (a *App) cmdRequirement(args []string) int {
	if len(args) == 0 {
		usage()
		return 2
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "add":
		fs := flag.NewFlagSet("requirement add", flag.ContinueOnError)
		proj := fs.String("project", "", "project id or name (required)")
		desc := fs.String("desc", "", "requirement description (required)")
		acc := fs.String("acceptance", "", "acceptance criterion")
		command := fs.String("command", "", "command to execute when this requirement is materialized into a task")
		verify := fs.String("verify", "", "independent verification command for the materialized task")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		p, err := a.Project(*proj)
		if err != nil {
			exitErr(err)
		}
		if *desc == "" {
			exitErr(errors.New("--desc is required"))
		}
		var reqID string
		err = a.store.Update("RequirementAdded", func(st *core.State) error {
			r := core.Requirement{ID: core.ID("req"), ProjectID: p.ID, Description: *desc, Acceptance: *acc,
				Command: parseArgv(*command), Verify: parseArgv(*verify)}
			st.Requirements[r.ID] = r
			reqID = r.ID
			return nil
		})
		if err != nil {
			exitErr(err)
		}
		fmt.Println(reqID)
		a.ResetNoProgress(p)
		return 0
	case "list":
		if len(rest) != 1 {
			exitErr(errors.New("usage: praxion requirement list <project>"))
		}
		p, err := a.Project(rest[0])
		if err != nil {
			exitErr(err)
		}
		st, _, err := a.store.Load()
		if err != nil {
			exitErr(err)
		}
		ids := make([]string, 0)
		for id, r := range st.Requirements {
			if r.ProjectID == p.ID {
				ids = append(ids, id)
			}
		}
		sortStrings(ids)
		for _, id := range ids {
			r := st.Requirements[id]
			fmt.Printf("%s  %s\n", id, r.Description)
			if r.Acceptance != "" {
				fmt.Printf("         acceptance: %s\n", r.Acceptance)
			}
		}
		return 0
	}
	usage()
	return 2
}

func (a *App) cmdSubproject(args []string) int {
	if len(args) == 0 {
		usage()
		return 2
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "create":
		fs := flag.NewFlagSet("subproject create", flag.ContinueOnError)
		proj := fs.String("project", "", "project id or name (required)")
		name := fs.String("name", "", "subproject name (required)")
		objective := fs.String("objective", "", "objective")
		scope := fs.String("scope", "", "scope")
		exclusions := fs.String("exclusions", "", "explicit exclusions")
		contract := fs.String("contract", "", "interface/contract definition")
		acceptance := fs.String("acceptance", "", "acceptance criteria")
		deps := fs.String("dep", "", "comma-separated subproject ids this depends on")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		p, err := a.Project(*proj)
		if err != nil {
			exitErr(err)
		}
		if *name == "" {
			exitErr(errors.New("--name is required"))
		}
		var subID string
		err = a.store.Update("SubprojectCreated", func(st *core.State) error {
			sp := core.Subproject{
				ID: core.ID("sub"), ProjectID: p.ID, Name: *name, Objective: *objective,
				Scope: *scope, Exclusions: *exclusions, Contract: *contract, Acceptance: *acceptance,
				Dependencies: splitCSV(*deps), Integration: "NOT_INTEGRATED",
			}
			for _, d := range sp.Dependencies {
				if _, ok := st.Subprojects[d]; !ok {
					return fmt.Errorf("unknown subproject dependency %s", d)
				}
			}
			st.Subprojects[sp.ID] = sp
			if err := core.Validate(*st); err != nil {
				return err
			}
			subID = sp.ID
			return nil
		})
		if err != nil {
			exitErr(err)
		}
		fmt.Println(subID)
		a.ResetNoProgress(p)
		return 0
	case "integrate":
		// usage: subproject integrate <subproject-id> --project <P>
		pos, projVal := scanProjectPair(rest)
		if len(pos) != 1 || projVal == "" {
			exitErr(errors.New("usage: praxion subproject integrate <subproject-id> --project <project>"))
		}
		p, err := a.Project(projVal)
		if err != nil {
			exitErr(err)
		}
		ev, err := integration.IntegrateSubproject(a.store, p.ID, pos[0])
		if err != nil {
			exitErr(err)
		}
		fmt.Printf("subproject %s INTEGRATED (evidence %s)\n", pos[0], ev)
		a.ResetNoProgress(p)
		return 0
	case "list", "inspect":
		if len(rest) < 1 {
			exitErr(errors.New("usage: praxion subproject list|inspect --project <project>"))
		}
		var p core.Project
		if strings.HasPrefix(rest[0], "-") {
			p, _ = a.resolveProjectFlag(rest)
		} else {
			var err error
			p, err = a.Project(rest[0])
			if err != nil {
				exitErr(err)
			}
		}
		st, _, err := a.store.Load()
		if err != nil {
			exitErr(err)
		}
		ids := make([]string, 0)
		for id, sp := range st.Subprojects {
			if sp.ProjectID == p.ID {
				ids = append(ids, id)
			}
		}
		sortStrings(ids)
		if sub == "inspect" {
			for _, id := range ids {
				printJSON(st.Subprojects[id])
			}
			return 0
		}
		for _, id := range ids {
			sp := st.Subprojects[id]
			fmt.Printf("%s  %-24s deps=%s\n", id, sp.Name, strings.Join(sp.Dependencies, ","))
		}
		return 0
	}
	usage()
	return 2
}

func (a *App) cmdTask(args []string) int {
	if len(args) == 0 {
		usage()
		return 2
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "create":
		fs := flag.NewFlagSet("task create", flag.ContinueOnError)
		proj := fs.String("project", "", "project id or name (required)")
		title := fs.String("title", "", "task title (required)")
		subp := fs.String("subproject", "", "subproject id")
		command := fs.String("command", "", "command to execute, quoted argv string")
		mode := fs.String("mode", "process", "process or model")
		prompt := fs.String("prompt", "", "prompt for model tasks")
		modelName := fs.String("model", "", "model name for model tasks")
		outputPath := fs.String("output", "", "output file inside task workspace for model tasks")
		skillNames := fs.String("skill", "", "comma-separated skill names to provision into a model task")
		category := fs.String("category", "", "task category for endpoint routing (e.g. debugging, code_generation)")
		capability := fs.String("capability", "", "comma-separated required endpoint capabilities")
		maxCost := fs.Float64("max-cost", 0, "maximum expected model cost USD for api routing")
		expectedTokens := fs.Int("expected-tokens", 0, "estimated total tokens for api routing")
		verify := fs.String("verify", "", "independent verification command")
		dep := fs.String("dep", "", "comma-separated task ids this depends on")
		evdep := fs.String("evidence-dep", "", "comma-separated task ids whose verified PASS evidence is required")
		priority := fs.Int("priority", 2, "0..3, lower runs first")
		risk := fs.String("risk", "R1", "R0..R3")
		timeout := fs.Int("timeout", 300, "execution timeout seconds")
		workspace := fs.String("workspace", "", "execution workspace (default: per-task dir)")
		resource := fs.String("resource", "", "comma-separated shared resource names")
		ready := fs.Bool("ready", false, "transition directly to READY")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if fs.NArg() > 0 {
			exitErr(fmt.Errorf("unexpected positional arguments: %v", fs.Args()))
		}
		p, err := a.Project(*proj)
		if err != nil {
			exitErr(err)
		}
		if *title == "" {
			exitErr(errors.New("--title is required"))
		}
		riskClass := strings.ToUpper(strings.TrimSpace(*risk))
		if !core.ValidRisk(riskClass) {
			exitErr(fmt.Errorf("invalid risk %q (expected R0..R3)", *risk))
		}
		if !engine.ValidTaskMode(*mode) {
			exitErr(fmt.Errorf("invalid --mode %q (expected process, model or autofix)", *mode))
		}
		if *maxCost < 0 {
			exitErr(errors.New("--max-cost must be >= 0"))
		}
		if *expectedTokens < 0 {
			exitErr(errors.New("--expected-tokens must be >= 0"))
		}
		var taskID string
		err = a.store.Update("TaskCreated", func(st *core.State) error {
			t := core.Task{
				ID: core.ID("task"), ProjectID: p.ID, SubprojectID: *subp, Title: *title,
				State: "DRAFT", Risk: riskClass, Priority: *priority, TimeoutSeconds: *timeout,
				Mode: *mode, Prompt: *prompt, Model: *modelName, OutputPath: *outputPath,
				Category: strings.ToLower(strings.TrimSpace(*category)), Capabilities: splitCSV(*capability),
				MaxCostUSD: *maxCost, ExpectedTokens: *expectedTokens,
				SkillNames: splitCSV(*skillNames),
				Command:    parseArgv(*command), Verify: parseArgv(*verify),
				Dependencies: splitCSV(*dep), EvidenceDependencies: splitCSV(*evdep), Resources: splitCSV(*resource),
				MaxRetries: a.cfg.MaxRetries,
			}
			if t.Workspace == "" && *workspace != "" {
				t.Workspace = *workspace
			}
			if t.Workspace == "" {
				t.Workspace = filepath.Join(a.root, workspaceDir, "workspaces", t.ID)
			}
			if !filepath.IsAbs(t.Workspace) {
				t.Workspace = filepath.Join(a.root, t.Workspace)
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
			if *ready {
				if err := core.Transition(&t, "READY"); err != nil {
					return err
				}
			}
			st.Tasks[t.ID] = t
			taskID = t.ID
			return nil
		})
		if err != nil {
			exitErr(err)
		}
		fmt.Println(taskID)
		a.ResetNoProgress(p)
		return 0
	case "list":
		fs := flag.NewFlagSet("task list", flag.ContinueOnError)
		proj := fs.String("project", "", "project id or name")
		state := fs.String("state", "", "filter by state")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		st, _, err := a.store.Load()
		if err != nil {
			exitErr(err)
		}
		var p core.Project
		var haveP bool
		if *proj != "" {
			p, err = a.Project(*proj)
			if err != nil {
				exitErr(err)
			}
			haveP = true
		}
		var ids []string
		for id, t := range st.Tasks {
			if haveP && t.ProjectID != p.ID {
				continue
			}
			if *state != "" && t.State != strings.ToUpper(*state) {
				continue
			}
			ids = append(ids, id)
		}
		sortStrings(ids)
		for _, id := range ids {
			t := st.Tasks[id]
			fmt.Printf("%s  %-18s P%d %s  %s\n", id, t.State, t.Priority, t.Risk, t.Title)
		}
		return 0
	case "inspect":
		if len(rest) != 1 {
			exitErr(errors.New("usage: praxion task inspect <id>"))
		}
		st, _, err := a.store.Load()
		if err != nil {
			exitErr(err)
		}
		t, ok := st.Tasks[rest[0]]
		if !ok {
			exitErr(fmt.Errorf("task %s not found", rest[0]))
		}
		printJSON(t)
		return 0
	case "state":
		// Flags may appear before or after the task id.
		positional, toVal, reason := scanTaskStateArgs(rest)
		if len(positional) != 1 || toVal == "" {
			exitErr(errors.New("usage: praxion task state <id> --to STATE [--reason ...]"))
		}
		err := a.store.Update("TaskStateChanged", func(st *core.State) error {
			t, ok := st.Tasks[positional[0]]
			if !ok {
				return fmt.Errorf("task %s not found", positional[0])
			}
			to := strings.ToUpper(toVal)
			if to == "COMPLETED" {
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
			t.Reason = reason
			st.Tasks[t.ID] = t
			return nil
		})
		if err != nil {
			exitErr(err)
		}
		return 0
	case "approve":
		if len(rest) != 1 {
			exitErr(errors.New("usage: praxion task approve <id>"))
		}
		err := a.store.Update("ApprovalGranted", func(st *core.State) error {
			t, ok := st.Tasks[rest[0]]
			if !ok {
				return fmt.Errorf("task %s not found", rest[0])
			}
			if !core.ApprovalRequired(*st, t) {
				return fmt.Errorf("task %s is %s: approval not required", t.ID, t.Risk)
			}
			t.ApprovedDigest = core.Digest(t)
			st.Tasks[t.ID] = t
			return nil
		})
		if err != nil {
			exitErr(err)
		}
		return 0
	}
	usage()
	return 2
}

func (a *App) cmdDep(args []string) int {
	if args[0] != "add" {
		usage()
		return 2
	}
	fs := flag.NewFlagSet("dep add", flag.ContinueOnError)
	on := fs.String("on", "", "task id the target depends on (required)")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 1 || *on == "" {
		exitErr(errors.New("usage: praxion dep add <task> --on <task>"))
	}
	err := a.store.Update("DependencyAdded", func(st *core.State) error {
		t, ok := st.Tasks[fs.Arg(0)]
		if !ok {
			return fmt.Errorf("task %s not found", fs.Arg(0))
		}
		if _, ok := st.Tasks[*on]; !ok {
			return fmt.Errorf("task %s not found", *on)
		}
		for _, d := range t.Dependencies {
			if d == *on {
				return errors.New("dependency already exists")
			}
		}
		t.Dependencies = append(t.Dependencies, *on)
		st.Tasks[t.ID] = t
		return core.Validate(*st)
	})
	if err != nil {
		exitErr(err)
	}
	return 0
}

func (a *App) resolveProjectFlag(rest []string) (core.Project, bool) {
	fs := flag.NewFlagSet("project flag", flag.ContinueOnError)
	proj := fs.String("project", "", "project id or name")
	jsonOut := fs.Bool("json", false, "JSON output")
	if err := fs.Parse(rest); err != nil {
		exitErr(err)
	}
	if *proj == "" {
		exitErr(errors.New("--project is required"))
	}
	p, err := a.Project(*proj)
	if err != nil {
		exitErr(err)
	}
	return p, *jsonOut
}

func (a *App) cmdPlan(args []string) int {
	p, jf := a.resolveProjectFlag(args) // jf: JSON output requested
	st, _, err := a.store.Load()
	if err != nil {
		exitErr(err)
	}
	plan, err := (engine.Engine{Store: a.store, Cfg: a.cfg}).ComputePlan(st, p.ID)
	if err != nil {
		exitErr(err)
	}
	if jf {
		printJSON(plan)
		return 0
	}
	fmt.Printf("plan for %s\n", p.Name)
	for _, id := range plan.Executable {
		fmt.Printf("  executable  %s  %s\n", id, strings.Join(st.Tasks[id].Command, " "))
	}
	for _, id := range plan.Waiting {
		fmt.Printf("  waiting     %s  %s\n", id, plan.Blocked[id])
	}
	ids := make([]string, 0, len(plan.Blocked))
	for id := range plan.Blocked {
		ids = append(ids, id)
	}
	sortStrings(ids)
	for _, id := range ids {
		if st.Tasks[id].State != "READY" {
			fmt.Printf("  %-10s  %s  %s\n", strings.ToLower(st.Tasks[id].State), id, plan.Blocked[id])
		}
	}
	return 0
}

func (a *App) cmdRun(args []string, isContinue bool) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	proj := fs.String("project", "", "project id or name (required)")
	parallel := fs.Int("parallel", a.cfg.Parallelism, "max concurrent tasks")
	dry := fs.Bool("dry-run", false, "show what would run")
	verify := fs.Bool("verify", false, "run allow-listed workspace verification at cycle start")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	p, err := a.Project(*proj)
	if err != nil {
		exitErr(err)
	}
	if *parallel < 1 {
		exitErr(errors.New("--parallel must be >= 1"))
	}
	eng := a.newEngine()
	eng.Cfg.Parallelism = *parallel
	eng.Cfg.VerifyWorkspace = *verify
	// Ctrl-C requests cancellation: the task context is cancelled, the local
	// harness kills the process group, and the task/execution are recorded
	// truthfully as CANCELLED (bounded, no retry).
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	runCycle := func() error {
		reports, err := eng.RunOnce(ctx, p.ID, *dry)
		for _, r := range reports {
			fmt.Printf("  %-12s %s  %s\n", r.Outcome, r.TaskID, r.Detail)
		}
		return err
	}

	if !isContinue || *dry {
		// A dry run previews work and must not touch the persistent
		// no-progress counter.
		if err := runCycle(); err != nil {
			exitErr(err)
		}
		if *dry {
			fmt.Println("(dry-run; no-progress counter unchanged)")
		}
		return 0
	}
	res, err := eng.Continue(p.ID, runCycle)
	if err != nil {
		if res.Reassessment != nil {
			fmt.Printf("reassessment: %s\n", res.Reassessment.Recommendation)
		}
		exitErr(err)
	}
	if res.Resumed {
		fmt.Printf("resumed: %s\n", res.ResumeReason)
	}
	fmt.Printf("progress=%d counter=%d/%d\n", res.Progress, res.Counter, res.Threshold)
	if res.Recommendation != "" {
		fmt.Printf("next: %s\n", res.Recommendation)
	}
	if res.Stopped {
		fmt.Println("NO-PROGRESS TERMINATION: continuous development STOPPED after",
			res.Threshold, "consecutive Continue commands without meaningful progress.")
		fmt.Println("State preserved; add a new requirement/problem/evidence to trigger reassessment, or run `praxion activate`.")
		return 2
	}
	return 0
}

func (a *App) cmdLifecycle(cmd string, args []string) int {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	proj := fs.String("project", "", "project id or name (required)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	p, err := a.Project(*proj)
	if err != nil {
		exitErr(err)
	}
	target := map[string]string{"pause": "PAUSED", "stop": "STOPPED", "activate": "ACTIVE"}[cmd]
	err = a.store.Update("LifecycleChanged", func(st *core.State) error {
		pj := st.Projects[p.ID]
		pj.Development = target
		if target == "ACTIVE" {
			pj.Execution = "WAITING"
			pj.NoProgress = 0
		}
		st.Projects[p.ID] = pj
		return nil
	})
	if err != nil {
		exitErr(err)
	}
	fmt.Printf("%s: continuous development %s\n", p.Name, target)
	return 0
}

func (a *App) cmdRecover(args []string) int {
	fs := flag.NewFlagSet("recover", flag.ContinueOnError)
	proj := fs.String("project", "", "project id or name (required)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	p, err := a.Project(*proj)
	if err != nil {
		exitErr(err)
	}
	eng := a.newEngine()
	if err := a.store.Update("RecoveryStarted", func(st *core.State) error {
		pj := st.Projects[p.ID]
		pj.Execution = "WAITING"
		st.Projects[p.ID] = pj
		return nil
	}); err != nil {
		exitErr(err)
	}
	requeued, preserved, err := eng.Recover(p.ID)
	if err != nil {
		exitErr(err)
	}
	for _, id := range requeued {
		fmt.Printf("  requeued   %s (executor dead, bounded retry)\n", id)
	}
	for _, id := range preserved {
		fmt.Printf("  preserved  %s (executor alive or foreign host)\n", id)
	}
	if len(requeued)+len(preserved) == 0 {
		fmt.Println("no interrupted executions found")
	}
	return 0
}

func (a *App) cmdCheckpoint(args []string) int {
	if len(args) == 0 {
		usage()
		return 2
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "create":
		fs := flag.NewFlagSet("checkpoint create", flag.ContinueOnError)
		proj := fs.String("project", "", "project id or name (optional)")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		projectID := ""
		if *proj != "" {
			p, err := a.Project(*proj)
			if err != nil {
				exitErr(err)
			}
			projectID = p.ID
		}
		if err := a.store.CreateCheckpoint(projectID); err != nil {
			exitErr(err)
		}
		_, rev, err := a.store.Load()
		if err != nil {
			exitErr(err)
		}
		if projectID != "" {
			fmt.Printf("checkpoint created for project %s at revision %d\n", projectID, rev)
		} else {
			fmt.Printf("checkpoint created at revision %d\n", rev)
		}
		return 0
	case "list":
		fs := flag.NewFlagSet("checkpoint list", flag.ContinueOnError)
		proj := fs.String("project", "", "project id or name")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		projectID := ""
		if *proj != "" {
			p, err := a.Project(*proj)
			if err != nil {
				exitErr(err)
			}
			projectID = p.ID
		}
		checkpoints, listErr := a.store.ListCheckpoints(projectID)
		if listErr != nil {
			exitErr(listErr)
		}
		for _, c := range checkpoints {
			owner := c.ProjectID
			if owner == "" {
				owner = "(workspace)"
			}
			fmt.Printf("%s  rev=%d  owner=%s  digest=%s  at=%s\n", c.ID, c.Revision, owner, c.Digest[:16], c.At)
		}
		return 0
	case "restore":
		fs := flag.NewFlagSet("checkpoint restore", flag.ContinueOnError)
		id := fs.String("id", "", "checkpoint id (required)")
		proj := fs.String("project", "", "project id or name (required)")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if *id == "" || *proj == "" {
			exitErr(errors.New("--id and --project are required"))
		}
		p, err := a.Project(*proj)
		if err != nil {
			exitErr(err)
		}
		preRestore, restoreErr := a.store.RestoreCheckpoint(*id, p.ID)
		if restoreErr != nil {
			exitErr(restoreErr)
		}
		fmt.Printf("restored checkpoint %s for project %s (%s)\n", *id, p.ID, preRestore)
		return 0
	}
	usage()
	return 2
}

func (a *App) cmdJournal(args []string) int {
	fs := flag.NewFlagSet("journal", flag.ContinueOnError)
	kind := fs.String("type", "", "filter by event kind")
	limit := fs.Int("n", 50, "last N events")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	b, err := a.store.Journal()
	if err != nil {
		exitErr(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if *limit > 0 && len(lines) > *limit {
		lines = lines[len(lines)-*limit:]
	}
	for _, l := range lines {
		if *kind != "" && !strings.Contains(l, "\""+*kind+"\"") {
			continue
		}
		fmt.Println(l)
	}
	return 0
}

func (a *App) cmdEvidence(args []string) int {
	if len(args) == 0 {
		usage()
		return 2
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "add":
		fs := flag.NewFlagSet("evidence add", flag.ContinueOnError)
		proj := fs.String("project", "", "project id or name (required)")
		task := fs.String("task", "", "related task id")
		claim := fs.String("claim", "", "claim text (required)")
		source := fs.String("source", "", "source reference: command, url, path")
		level := fs.String("level", "E4", "E1..E6")
		classification := fs.String("classification", "UNKNOWN", "VERIFIED|INFERRED|ASSUMED|UNKNOWN|NOT_TESTED|BLOCKED")
		outcome := fs.String("outcome", "NOT_APPLICABLE", "PASS|FAIL|NOT_RUN|NOT_APPLICABLE")
		output := fs.String("output", "", "observed output")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		p, err := a.Project(*proj)
		if err != nil {
			exitErr(err)
		}
		if *claim == "" {
			exitErr(errors.New("--claim is required"))
		}
		switch strings.ToUpper(*level) {
		case "E1", "E2", "E3", "E4", "E5", "E6":
		default:
			exitErr(fmt.Errorf("invalid --level %q (expected E1..E6)", *level))
		}
		switch strings.ToUpper(*outcome) {
		case "PASS", "FAIL", "NOT_RUN", "NOT_APPLICABLE":
		default:
			exitErr(fmt.Errorf("invalid --outcome %q (expected PASS, FAIL, NOT_RUN, NOT_APPLICABLE)", *outcome))
		}
		switch strings.ToUpper(*classification) {
		case "VERIFIED", "INFERRED", "ASSUMED", "UNKNOWN", "NOT_TESTED", "BLOCKED":
		default:
			exitErr(fmt.Errorf("invalid --classification %q (expected VERIFIED, INFERRED, ASSUMED, UNKNOWN, NOT_TESTED, BLOCKED)", *classification))
		}
		if *task != "" && strings.EqualFold(*classification, "VERIFIED") && strings.EqualFold(*outcome, "PASS") {
			exitErr(errors.New("manual evidence cannot claim VERIFIED for a task; run a verification command or record a weaker classification"))
		}
		if *task != "" {
			st, _, lerr := a.store.Load()
			if lerr != nil {
				exitErr(lerr)
			}
			t, ok := st.Tasks[*task]
			if !ok || t.ProjectID != p.ID {
				exitErr(fmt.Errorf("task %s not found in project %s", *task, p.ID))
			}
		}
		var evID string
		err = a.store.Update("EvidenceRecorded", func(st *core.State) error {
			ev := core.Evidence{
				ID: core.ID("ev"), ProjectID: p.ID, TaskID: *task, Claim: *claim,
				Source: *source, Level: strings.ToUpper(*level),
				Classification: strings.ToUpper(*classification), Outcome: strings.ToUpper(*outcome),
				Output: *output, Environment: "manual", At: time.Now().UTC(),
			}
			ev.Digest = engine.EvidenceDigest(ev)
			st.Evidence[ev.ID] = ev
			evID = ev.ID
			return nil
		})
		if err != nil {
			exitErr(err)
		}
		fmt.Println(evID)
		return 0
	case "list":
		fs := flag.NewFlagSet("evidence list", flag.ContinueOnError)
		proj := fs.String("project", "", "project id or name (required)")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		p, err := a.Project(*proj)
		if err != nil {
			exitErr(err)
		}
		st, _, err := a.store.Load()
		if err != nil {
			exitErr(err)
		}
		var ids []string
		for id, ev := range st.Evidence {
			if ev.ProjectID == p.ID {
				ids = append(ids, id)
			}
		}
		sortStrings(ids)
		for _, id := range ids {
			ev := st.Evidence[id]
			fmt.Printf("%s  %-8s %-9s %s\n", id, ev.Level, ev.Outcome, ev.Claim)
		}
		return 0
	case "inspect":
		if len(rest) != 1 {
			exitErr(errors.New("usage: praxion evidence inspect <id>"))
		}
		st, _, err := a.store.Load()
		if err != nil {
			exitErr(err)
		}
		ev, ok := st.Evidence[rest[0]]
		if !ok {
			exitErr(fmt.Errorf("evidence %s not found", rest[0]))
		}
		printJSON(ev)
		return 0
	}
	usage()
	return 2
}

func (a *App) cmdReport(args []string) int {
	fs := flag.NewFlagSet("report", flag.ContinueOnError)
	proj := fs.String("project", "", "project id or name (required)")
	jsonOut := fs.Bool("json", false, "JSON output")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	p, err := a.Project(*proj)
	if err != nil {
		exitErr(err)
	}
	st, _, err := a.store.Load()
	if err != nil {
		exitErr(err)
	}
	states := map[string]int{}
	classifications := map[string]int{}
	problemSummary, _ := a.store.ProblemsSummary(p.ID)
	var incomplete []string
	for _, t := range st.Tasks {
		if t.ProjectID != p.ID {
			continue
		}
		states[t.State]++
		if t.State != "COMPLETED" && t.State != "CANCELLED" {
			item := t.ID + ": " + t.State
			if t.Reason != "" {
				item += " (" + t.Reason + ")"
			}
			incomplete = append(incomplete, item)
		}
	}
	for _, ev := range st.Evidence {
		if ev.ProjectID == p.ID {
			classifications[ev.Outcome]++
		}
	}
	sortStrings(incomplete)
	if *jsonOut {
		printJSON(map[string]any{
			"project": p, "task_states": states, "evidence_outcomes": classifications,
			"incomplete": incomplete, "problems": problemSummary,
		})
		return 0
	}
	fmt.Printf("report: %s (%s)\n", p.Name, p.ID)
	fmt.Printf("  mode=%s development=%s acceptance=%s execution=%s progress=%d no-progress=%d\n",
		core.EffectiveMode(p), p.Development, p.Acceptance, p.Execution, p.Progress, p.NoProgress)
	fmt.Printf("  task states: %v\n", states)
	fmt.Printf("  evidence outcomes: %v\n", classifications)
	fmt.Printf("  problems: total=%d open=%d critical_open=%d %v\n",
		problemSummary.Total, problemSummary.Open, problemSummary.CriticalOpen, problemSummary.ByStatus)
	var subs []string
	for _, sp := range st.Subprojects {
		if sp.ProjectID == p.ID {
			subs = append(subs, sp.ID+"="+sp.Integration)
		}
	}
	sortStrings(subs)
	if len(subs) > 0 {
		fmt.Printf("  subproject integration: %s\n", strings.Join(subs, " "))
	}
	if len(incomplete) > 0 {
		fmt.Println("  incomplete work:")
		for _, l := range incomplete {
			fmt.Println("    " + l)
		}
	} else {
		fmt.Println("  incomplete work: none reported (absence of reported work is not proof of acceptance)")
	}
	return 0
}

func (a *App) cmdDoctor(args []string) int {
	if err := a.store.Doctor(); err != nil {
		fmt.Fprintf(os.Stderr, "praxion doctor: FAILED: %v\n", err)
		return 1
	}
	if err := a.cfg.Validate(); err != nil {
		fmt.Fprintf(os.Stderr, "praxion doctor: FAILED: config: %v\n", err)
		return 1
	}
	apiScope, apiErr := a.apiConfigHealth()
	if apiErr != nil {
		fmt.Fprintf(os.Stderr, "praxion doctor: FAILED: api config: %v\n", apiErr)
		return 1
	}
	fmt.Println("storage: quick_check ok, journal WAL, integrity verified, state consistent")
	fmt.Println("harness: local process adapter (verified capabilities: start, cancel, timeout, bounded output)")
	fmt.Println("config: valid")
	fmt.Printf("api config: %s\n", apiScope)
	return 0
}

// apiConfigHealth checks the active API router configuration and reports the
// resolved scope or a hard error (an invalid local apis.json must surface in
// diagnostics, never silently fall back).
func (a *App) apiConfigHealth() (string, error) {
	res, err := apirouter.ResolveConfig(a.root)
	if err != nil {
		return "", err
	}
	if res.Scope == "none" {
		return "none configured", nil
	}
	return fmt.Sprintf("%s scope (%d endpoints)", res.Scope, len(res.Config.Endpoints)), nil
}

func (a *App) cmdConfig(args []string) int {
	if len(args) == 0 || args[0] != "validate" {
		usage()
		return 2
	}
	if _, err := Open(); err != nil {
		fmt.Fprintf(os.Stderr, "config invalid: %v\n", err)
		return 1
	}
	b, err := json.MarshalIndent(a.cfg, "", "  ")
	if err != nil {
		exitErr(err)
	}
	fmt.Println("config valid:")
	fmt.Println(string(b))
	return 0
}

func modeAllowsWork(mode string) bool {
	return mode == "AUTONOMOUS_EXECUTION" || mode == "MAINTENANCE" || mode == "ASSISTED_EXECUTION"
}

func splitCSV(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// parseArgv splits a command string respecting single and double quotes so
// `printf "a b"` becomes [printf, "a b"]. Shell metacharacters are not
// interpreted: the harness runs argv directly, without a shell.
func parseArgv(s string) []string {
	var out []string
	var cur strings.Builder
	inSingle, inDouble, has := false, false, false
	flush := func() {
		if has {
			out = append(out, cur.String())
			cur.Reset()
			has = false
		}
	}
	for _, r := range s {
		switch {
		case r == '\'' && !inDouble:
			inSingle = !inSingle
			has = true
		case r == '"' && !inSingle:
			inDouble = !inDouble
			has = true
		case (r == ' ' || r == '\t') && !inSingle && !inDouble:
			flush()
		default:
			cur.WriteRune(r)
			has = true
		}
	}
	flush()
	return out
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// scanTaskStateArgs extracts --to/--reason flags and the positional task id
// regardless of ordering.
func scanTaskStateArgs(args []string) (positional []string, to, reason string) {
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--to" || args[i] == "-to":
			if i+1 < len(args) {
				to = args[i+1]
				i++
			}
		case strings.HasPrefix(args[i], "--to="):
			to = strings.TrimPrefix(args[i], "--to=")
		case args[i] == "--reason" || args[i] == "-reason":
			if i+1 < len(args) {
				reason = args[i+1]
				i++
			}
		case strings.HasPrefix(args[i], "--reason="):
			reason = strings.TrimPrefix(args[i], "--reason=")
		default:
			positional = append(positional, args[i])
		}
	}
	return positional, to, reason
}

// cmdServe starts the local REST API server (roadmap: internal API surface).
// Bind to localhost by default; set PRAXION_API_TOKEN to require a bearer
// token for all requests.
func (a *App) cmdServe(args []string) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	addr := fs.String("addr", "127.0.0.1:7331", "listen address")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if err := validateListenAddr(*addr, os.Getenv("PRAXION_API_TOKEN") != ""); err != nil {
		exitErr(err)
	}
	srv := api.New(a.store, a.cfg, a.root)
	httpSrv := &http.Server{
		Addr:              *addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
		// No WriteTimeout: long execution/cycle requests legitimately run for
		// minutes; their handlers bound work with contexts.
	}
	fmt.Printf("praxion API listening on http://%s (token auth: %v)\n", *addr, os.Getenv("PRAXION_API_TOKEN") != "")
	// Graceful shutdown: finish in-flight requests, then close the store.
	errCh := make(chan error, 1)
	go func() { errCh <- httpSrv.ListenAndServe() }()
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			exitErr(err)
		}
	case <-sigCh:
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
		fmt.Println("praxion API stopped")
	}
	return 0
}

// validateListenAddr refuses a non-loopback listen address when bearer token
// authentication is not configured, so the local API (which can execute
// commands and create tasks) is never exposed unauthenticated off-host.
func validateListenAddr(addr string, tokenSet bool) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid listen address %q: %w", addr, err)
	}
	if tokenSet {
		return nil
	}
	if host == "" || host == "0.0.0.0" || host == "::" || host == "[::]" {
		return errors.New("refusing to listen on all interfaces without PRAXION_API_TOKEN; bind 127.0.0.1 or set a token")
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		if host != "localhost" {
			return fmt.Errorf("refusing non-loopback listen address %q without PRAXION_API_TOKEN", host)
		}
	}
	return nil
}

func (a *App) skillRoots() []string {
	return []string{
		filepath.Join(a.root, "skills"),
		filepath.Join(a.root, workspaceDir, "skills"),
	}
}

// cmdSkill implements Agent Skills-compatible discovery. Progressive
// disclosure: list reads only frontmatter metadata; inspect loads the body.
func (a *App) cmdSkill(args []string) int {
	if len(args) == 0 {
		usage()
		return 2
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		metas, errs := skills.Discover(a.skillRoots()...)
		for _, m := range metas {
			fmt.Printf("%-24s %s\n", m.Name, m.Description)
		}
		for _, e := range errs {
			fmt.Fprintf(os.Stderr, "warning: %v\n", e)
		}
		if len(metas) == 0 {
			fmt.Println("no skills found (expected <workspace>/skills/<name>/SKILL.md)")
		}
		return 0
	case "inspect":
		if len(rest) != 1 {
			exitErr(errors.New("usage: praxion skill inspect <name>"))
		}
		sk, err := skills.Find(rest[0], a.skillRoots()...)
		if err != nil {
			exitErr(err)
		}
		printJSON(sk)
		return 0
	}
	usage()
	return 2
}

func (a *App) modelRouter() (*models.Router, error) {
	path := filepath.Join(a.root, workspaceDir, "models.json")
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("no model configuration: create %s", path)
		}
		return nil, err
	}
	var cfg models.Config
	if err := json.Unmarshal(b, &cfg); err != nil {
		return nil, fmt.Errorf("invalid %s: %w", path, err)
	}
	r, err := models.NewRouter(cfg)
	if err != nil {
		return nil, err
	}
	r.Secrets = models.SecretsFile{Path: filepath.Join(a.root, workspaceDir, "secrets.json")}
	return r, nil
}

// modelsConfigPath is where model providers and profiles are configured.
func (a *App) modelsConfigPath() string { return filepath.Join(a.root, workspaceDir, "models.json") }

// loadOrInitConfig loads .praxion/config.json (or defaults when absent).
func (a *App) writeConfig() error {
	b, err := json.MarshalIndent(a.cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(a.root, workspaceDir, "config.json"), b, 0o600)
}

// cmdModel exposes the independent model router: profiles, cost-aware
// routing, and fallbacks. It never stores or prints provider secrets.
func (a *App) cmdModel(args []string) int {
	if len(args) == 0 {
		usage()
		return 2
	}
	sub, rest := args[0], args[1:]
	// Commands that must work before models.json exists (fresh workspace):
	// storing a credential and bootstrapping the local provider.
	if sub == "key" {
		if len(rest) != 1 {
			exitErr(errors.New("usage: praxion model key <ENV_NAME>  (value from stdin or PRAXION_KEY_VALUE)"))
		}
		val := os.Getenv("PRAXION_KEY_VALUE")
		if val == "" {
			b, err := io.ReadAll(io.LimitReader(os.Stdin, 4096))
			if err != nil {
				exitErr(err)
			}
			val = strings.TrimSpace(string(b))
		}
		if val == "" {
			exitErr(errors.New("no credential provided on stdin or PRAXION_KEY_VALUE"))
		}
		secrets := models.SecretsFile{Path: filepath.Join(a.root, workspaceDir, "secrets.json")}
		if err := secrets.Set(rest[0], val); err != nil {
			exitErr(err)
		}
		fmt.Printf("credential stored for %s in %s (mode 0600)\n", rest[0], secrets.Path)
		return 0
	}
	if sub == "setup-local" {
		fs := flag.NewFlagSet("model setup-local", flag.ContinueOnError)
		base := fs.String("base-url", "http://127.0.0.1:4000/v1", "OpenAI-compatible base URL")
		keyEnv := fs.String("key-env", "PRAXION_LOCAL_KEY", "environment variable / secrets key holding the API key")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		secrets := models.SecretsFile{Path: filepath.Join(a.root, workspaceDir, "secrets.json")}
		cfg := models.Config{
			Providers: []models.Provider{{Name: "local", BaseURL: *base, APIKeyEnv: *keyEnv}},
			Models:    []models.Profile{{Name: "probe", Provider: "local"}},
		}
		probeRouter, err := models.NewRouter(cfg)
		if err != nil {
			exitErr(err)
		}
		probeRouter.Secrets = secrets
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		ids, err := probeRouter.DiscoverModels(ctx, "local")
		if err != nil {
			exitErr(fmt.Errorf("local provider not reachable at %s: %w", *base, err))
		}
		cfg.Models = nil
		for _, id := range ids {
			cfg.Models = append(cfg.Models, models.Profile{
				Name: id, Provider: "local", Capabilities: []string{"chat"},
				ContextWindow: 8192, CostPer1KIn: 0, CostPer1KOut: 0,
			})
		}
		if len(cfg.Models) == 0 {
			exitErr(errors.New("provider returned no models"))
		}
		fileCfg, _ := json.MarshalIndent(models.Config{Providers: cfg.Providers, Models: cfg.Models}, "", "  ")
		if err := os.WriteFile(a.modelsConfigPath(), fileCfg, 0o600); err != nil {
			exitErr(err)
		}
		fmt.Printf("configured local provider %s with %d discovered models in %s\n", *base, len(cfg.Models), a.modelsConfigPath())
		fmt.Printf("store the credential with: praxion model key %s  (value on stdin)\n", *keyEnv)
		return 0
	}
	r, err := a.modelRouter()
	if err != nil {
		exitErr(err)
	}
	switch sub {
	case "list":
		for _, m := range r.Cfg.Models {
			fmt.Printf("%-20s provider=%-10s ctx=%-7d in=$%.3f out=$%.3f caps=%s\n",
				m.Name, m.Provider, m.ContextWindow, m.CostPer1KIn, m.CostPer1KOut, strings.Join(m.Capabilities, ","))
		}
		return 0
	case "inspect":
		if len(rest) != 1 {
			exitErr(errors.New("usage: praxion model inspect <name>"))
		}
		profile, provider, err := r.Find(rest[0])
		if err != nil {
			exitErr(err)
		}
		// Never print API keys; only the env var name.
		printJSON(map[string]any{"profile": profile, "provider": provider})
		return 0
	case "route":
		fs := flag.NewFlagSet("model route", flag.ContinueOnError)
		caps := fs.String("capabilities", "", "comma-separated required capabilities")
		minCtx := fs.Int("min-context", 0, "minimum context window")
		maxCost := fs.Float64("max-cost", 0, "max cost per 1K tokens (0 = unbounded)")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		req := models.Requirements{Capabilities: splitCSV(*caps), MinContext: *minCtx, MaxCostPer1K: *maxCost}
		best, fallbacks, err := r.Route(req)
		if err != nil {
			exitErr(err)
		}
		printJSON(map[string]any{"selected": best, "fallbacks": fallbacks})
		return 0
	case "probe":
		// verify provider reachability and credentials without exposing secrets
		if len(rest) != 1 {
			exitErr(errors.New("usage: praxion model probe <provider>"))
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		n, err := r.Probe(ctx, rest[0])
		if err != nil {
			fmt.Fprintf(os.Stderr, "provider %s: unreachable: %v\n", rest[0], err)
			return 1
		}
		fmt.Printf("provider %s: reachable, %d model(s) discovered\n", rest[0], n)
		return 0
	case "health":
		st, _, err := a.store.Load()
		if err != nil {
			exitErr(err)
		}
		if len(rest) == 1 {
			ph, ok := st.Providers[rest[0]]
			if !ok {
				ph = core.ProviderHealth{Provider: rest[0], State: "CLOSED"}
			}
			printJSON(ph)
			return 0
		}
		printJSON(st.Providers)
		return 0
	case "reset":
		if len(rest) != 1 {
			exitErr(errors.New("usage: praxion model reset <provider>"))
		}
		if err := (engine.Engine{Store: a.store}).ResetProviderHealth(rest[0]); err != nil {
			exitErr(err)
		}
		fmt.Printf("provider %s: circuit CLOSED\n", rest[0])
		return 0
	case "discover":
		if len(rest) != 1 {
			exitErr(errors.New("usage: praxion model discover <provider>"))
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		ids, err := r.DiscoverModels(ctx, rest[0])
		if err != nil {
			exitErr(err)
		}
		for _, id := range ids {
			fmt.Println(id)
		}
		return 0
	case "chat":
		fs := flag.NewFlagSet("model chat", flag.ContinueOnError)
		modelName := fs.String("model", "", "model name (required)")
		maxTokens := fs.Int("max-tokens", 256, "max output tokens")
		stream := fs.Bool("stream", false, "stream tokens as SSE")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if *modelName == "" {
			exitErr(errors.New("--model is required"))
		}
		prompt := strings.Join(fs.Args(), " ")
		if prompt == "" {
			exitErr(errors.New("prompt text is required"))
		}
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		defer cancel()
		if *stream {
			err := r.ChatStream(ctx, *modelName, []models.Message{{Role: "user", Content: prompt}}, *maxTokens, func(chunk string) {
				fmt.Print(chunk)
			})
			fmt.Println()
			if err != nil {
				exitErr(err)
			}
			return 0
		}
		res, err := r.Chat(ctx, *modelName, []models.Message{{Role: "user", Content: prompt}}, *maxTokens)
		if err != nil {
			exitErr(err)
		}
		fmt.Println(res.Content)
		fmt.Fprintf(os.Stderr, "tokens_in=%d tokens_out=%d cost=$%.6f latency_ms=%d\n",
			res.PromptTokens, res.CompletionTokens, res.Cost, res.LatencyMillis)
		return 0

	}
	usage()
	return 2
}

// cmdMCP serves Praxion as an MCP server over stdio (JSON-RPC 2.0).
// Least privilege: read-only inspection tools only; no mutating operation is
// exposed over MCP.
func (a *App) cmdMCP(args []string) int {
	if len(args) == 0 || args[0] != "serve" {
		exitErr(errors.New("usage: praxion mcp serve"))
	}
	srv := &mcp.Server{Store: a.store, Cfg: a.cfg}
	if err := srv.Serve(os.Stdin, os.Stdout); err != nil {
		exitErr(err)
	}
	return 0
}

func firstNonFlag(args []string) string {
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			return a
		}
	}
	return ""
}

// scanProjectPair extracts positional args and the --project value
// regardless of ordering.
func scanProjectPair(args []string) (pos []string, project string) {
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--project" || args[i] == "-project":
			if i+1 < len(args) {
				project = args[i+1]
				i++
			}
		case strings.HasPrefix(args[i], "--project="):
			project = strings.TrimPrefix(args[i], "--project=")
		default:
			pos = append(pos, args[i])
		}
	}
	return pos, project
}

// cmdHarness exposes the registered harness adapter's verified capabilities.
// Capabilities listed here are the ones the adapter actually implements; an
// unsupported operation is reported as unsupported, not assumed.
func (a *App) cmdHarness(args []string) int {
	if len(args) == 0 {
		usage()
		return 2
	}
	sub, rest := args[0], args[1:]
	h := harness.Local{}
	switch sub {
	case "list":
		fmt.Printf("%-16s capabilities=%s\n", "local-process", strings.Join(h.Capabilities(), ","))
		return 0
	case "inspect":
		if len(rest) != 1 || rest[0] != "local-process" {
			exitErr(errors.New("usage: praxion harness inspect local-process"))
		}
		printJSON(map[string]any{
			"name":               "local-process",
			"verified":           h.Capabilities(),
			"unsupported":        []string{"pause", "resume", "streaming", "persistent-session", "background-execution"},
			"workspace_required": true,
			"note":               "argv execution without a shell; no sandbox isolation claim",
		})
		return 0
	case "test":
		dir, err := os.MkdirTemp("", "praxion-harness-test-*")
		if err != nil {
			exitErr(err)
		}
		defer os.RemoveAll(dir)
		res := h.Run(context.Background(), harness.Package{
			ID: "harness-test", Command: []string{"sh", "-c", "echo harness-ok"}, Workspace: dir, TimeoutSeconds: 30,
		})
		ok := res.ExitCode == 0 && strings.Contains(res.Output, "harness-ok")
		printJSON(map[string]any{"harness": "local-process", "ok": ok, "exit_code": res.ExitCode, "output": res.Output, "error": res.Error})
		if !ok {
			return 1
		}
		return 0
	}
	usage()
	return 2
}

func (a *App) cmdCircular(args []string) int {
	if len(args) == 0 {
		usage()
		return 2
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "context":
		ctx, err := circular.LoadContext(a.root)
		if err != nil {
			exitErr(err)
		}
		if ctx == nil {
			fmt.Println("no circular context found; initialize with 'praxion circular reconstruct'")
			return 0
		}
		fmt.Print(ctx.Format())
		return 0
	case "reconstruct":
		fs := flag.NewFlagSet("circular reconstruct", flag.ContinueOnError)
		proj := fs.String("project", "", "project id or name (required)")
		save := fs.Bool("save", false, "save reconstruction to .circular/reconstructions/")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if *proj == "" {
			exitErr(errors.New("--project is required"))
		}
		p, err := a.Project(*proj)
		if err != nil {
			exitErr(err)
		}
		rec, err := circular.ReconstructContext(a.root, p.ID)
		if err != nil {
			exitErr(err)
		}
		fmt.Print(circular.FormatReconstruction(rec))
		if *save {
			if err := circular.SaveReconstruction(a.root, rec); err != nil {
				fmt.Fprintf(os.Stderr, "warning: save reconstruction: %v\n", err)
			} else {
				fmt.Println("reconstruction saved to .circular/reconstructions/")
			}
		}
		return 0
	case "validate":
		fs := flag.NewFlagSet("circular validate", flag.ContinueOnError)
		proj := fs.String("project", "", "project id or name (required)")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if *proj == "" {
			exitErr(errors.New("--project is required"))
		}
		p, err := a.Project(*proj)
		if err != nil {
			exitErr(err)
		}
		rec, err := circular.ReconstructContext(a.root, p.ID)
		if err != nil {
			exitErr(err)
		}
		if len(rec.Inconsistencies) == 0 {
			fmt.Println("continuity validation: PASSED (no inconsistencies detected)")
			return 0
		}
		fmt.Println("continuity validation: INCONSISTENCIES DETECTED")
		for _, inc := range rec.Inconsistencies {
			fmt.Printf("  ! %s\n", inc)
		}
		return 1
	case "update":
		// Update circular context from current state
		fs := flag.NewFlagSet("circular update", flag.ContinueOnError)
		proj := fs.String("project", "", "project id or name (required)")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if *proj == "" {
			exitErr(errors.New("--project is required"))
		}
		p, err := a.Project(*proj)
		if err != nil {
			exitErr(err)
		}
		st, _, err := a.store.Load()
		if err != nil {
			exitErr(err)
		}
		ctx, _ := circular.LoadContext(a.root)
		if ctx == nil {
			ctx = &circular.Context{Version: "1.0"}
		}
		ctx.UpdateFromState(st, p.ID)
		if err := circular.SaveContext(a.root, ctx); err != nil {
			exitErr(err)
		}
		fmt.Println("circular context updated from current state")
		return 0
	}
	usage()
	return 2
}

func (a *App) cmdDiscovery(args []string) int {
	if len(args) == 0 {
		usage()
		return 2
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "run":
		fs := flag.NewFlagSet("discovery run", flag.ContinueOnError)
		proj := fs.String("project", "", "project id or name (required)")
		model := fs.String("model", "", "model name (required)")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if *proj == "" || *model == "" {
			exitErr(errors.New("--project and --model are required"))
		}
		p, err := a.Project(*proj)
		if err != nil {
			exitErr(err)
		}
		r, err := a.modelRouter()
		if err != nil {
			exitErr(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		eng := engine.Engine{Store: a.store, Cfg: a.cfg, Router: r}
		items, chatRes, err := eng.DiscoverAndPersist(ctx, p.ID, *model)
		if err != nil {
			exitErr(err)
		}
		accepted := 0
		for _, it := range items {
			if it.Status == discovery.DiscStatusAccepted {
				accepted++
			}
		}
		fmt.Printf("discovery completed: %d items found, %d accepted\n", len(items), accepted)
		if chatRes.Cost > 0 {
			fmt.Printf("model cost: $%.6f, tokens: %d\n", chatRes.Cost, chatRes.PromptTokens+chatRes.CompletionTokens)
		}
		return 0
	case "list":
		fs := flag.NewFlagSet("discovery list", flag.ContinueOnError)
		proj := fs.String("project", "", "project id or name (required)")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if *proj == "" {
			exitErr(errors.New("--project is required"))
		}
		p, err := a.Project(*proj)
		if err != nil {
			exitErr(err)
		}
		items, err := a.store.GetDiscoveryItems(p.ID)
		if err != nil {
			exitErr(err)
		}
		for _, item := range items {
			fmt.Printf("%s  %s  [%s]  %s  impact=%s risk=%s conf=%.2f\n",
				item.ID, item.Title, item.Category, item.Status, item.Impact, item.Risk, item.Confidence)
		}
		return 0
	case "prioritize":
		fs := flag.NewFlagSet("discovery prioritize", flag.ContinueOnError)
		proj := fs.String("project", "", "project id or name (required)")
		model := fs.String("model", "", "model name (required)")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if *proj == "" || *model == "" {
			exitErr(errors.New("--project and --model are required"))
		}
		p, err := a.Project(*proj)
		if err != nil {
			exitErr(err)
		}
		r, err := a.modelRouter()
		if err != nil {
			exitErr(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		eng := engine.Engine{Store: a.store, Cfg: a.cfg, Router: r}
		results, chatRes, err := eng.PrioritizeBacklog(ctx, p.ID, *model)
		if err != nil {
			exitErr(err)
		}
		for _, res := range results {
			fmt.Printf("priority=%d score=%.2f %s: %s\n", res.Priority, res.Score, res.ItemID, res.Rationale)
		}
		if chatRes.Cost > 0 {
			fmt.Printf("model cost: $%.6f\n", chatRes.Cost)
		}
		return 0
	case "decompose":
		fs := flag.NewFlagSet("discovery decompose", flag.ContinueOnError)
		proj := fs.String("project", "", "project id or name (required)")
		model := fs.String("model", "", "model name (required)")
		itemID := fs.String("item", "", "backlog item id (required)")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if *proj == "" || *model == "" || *itemID == "" {
			exitErr(errors.New("--project, --model, and --item are required"))
		}
		p, err := a.Project(*proj)
		if err != nil {
			exitErr(err)
		}
		r, err := a.modelRouter()
		if err != nil {
			exitErr(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		eng := engine.Engine{Store: a.store, Cfg: a.cfg, Router: r}
		rec, chatRes, err := eng.DecomposeBacklogItem(ctx, p.ID, *model, *itemID)
		if err != nil {
			exitErr(err)
		}
		fmt.Printf("decomposed into %d subprojects:\n", rec.SubprojectCount)
		for _, sp := range rec.Subprojects {
			fmt.Printf("  %s: %s (risk=%s)\n", sp.Name, sp.Objective, sp.Risk)
		}
		for _, dep := range rec.Dependencies {
			fmt.Printf("  dependency: %s -> %s [%s] %s\n", dep.From, dep.To, dep.Type, dep.Reason)
		}
		if chatRes.Cost > 0 {
			fmt.Printf("model cost: $%.6f\n", chatRes.Cost)
		}
		return 0
	}
	usage()
	return 2
}

func (a *App) cmdBacklog(args []string) int {
	if len(args) == 0 {
		usage()
		return 2
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		fs := flag.NewFlagSet("backlog list", flag.ContinueOnError)
		proj := fs.String("project", "", "project id or name (required)")
		state := fs.String("state", "", "filter by state (comma-separated)")
		budget := fs.Bool("budget", false, "show budget info")
		staleness := fs.Bool("staleness", false, "show staleness info")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if *proj == "" {
			exitErr(errors.New("--project is required"))
		}
		p, err := a.Project(*proj)
		if err != nil {
			exitErr(err)
		}
		var states []string
		if *state != "" {
			states = strings.Split(*state, ",")
		}
		items, err := a.store.GetBacklogItems(p.ID, states)
		if err != nil {
			exitErr(err)
		}
		discovery.SortByPriority(items)
		for _, item := range items {
			extra := ""
			if *budget && (item.ModelCostUSD > 0 || item.ModelTokens > 0) {
				extra += fmt.Sprintf(" cost=$%.6f tokens=%d", item.ModelCostUSD, item.ModelTokens)
			}
			if *staleness {
				if item.LastDiscoveryAt != nil {
					age := time.Since(*item.LastDiscoveryAt)
					extra += fmt.Sprintf(" last_discovery=%s ttl=%s", age.Round(time.Second), item.DiscoveryTTL)
				} else if item.DiscoveryTTL != "" {
					extra += fmt.Sprintf(" ttl=%s (never discovered)", item.DiscoveryTTL)
				}
			}
			fmt.Printf("%s  priority=%d  %s  [%s]  worker=%s subproject=%s%s\n",
				item.ID, item.Priority, item.Title, item.State, item.AssignedWorker, item.AssignedSubproject, extra)
		}
		return 0
	case "refresh":
		fs := flag.NewFlagSet("backlog refresh", flag.ContinueOnError)
		proj := fs.String("project", "", "project id or name (required)")
		itemID := fs.String("item", "", "item id (required)")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if *proj == "" || *itemID == "" {
			exitErr(errors.New("--project and --item are required"))
		}
		p, err := a.Project(*proj)
		if err != nil {
			exitErr(err)
		}
		item, err := a.store.GetBacklogItem(*itemID)
		if err != nil {
			exitErr(err)
		}
		if item.ProjectID != p.ID {
			exitErr(errors.New("backlog item not in project"))
		}
		now := time.Now().UTC()
		item.LastDiscoveryAt = &now
		item.UpdatedAt = now
		if err := a.store.UpdateBacklogItem(item); err != nil {
			exitErr(err)
		}
		fmt.Printf("backlog item refreshed: %s\n", item.ID)
		return 0
	case "promote":
		fs := flag.NewFlagSet("backlog promote", flag.ContinueOnError)
		proj := fs.String("project", "", "project id or name (required)")
		itemID := fs.String("item", "", "backlog item id (required)")
		command := fs.String("command", "", "command to execute, quoted argv string")
		verify := fs.String("verify", "", "independent verification command")
		subp := fs.String("subproject", "", "subproject id")
		ready := fs.Bool("ready", false, "transition task directly to READY")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if *proj == "" || *itemID == "" {
			exitErr(errors.New("--project and --item are required"))
		}
		p, err := a.Project(*proj)
		if err != nil {
			exitErr(err)
		}
		item, err := a.store.GetBacklogItem(*itemID)
		if err != nil {
			exitErr(err)
		}
		if item.ProjectID != p.ID {
			exitErr(errors.New("backlog item not in project"))
		}
		task, err := a.store.PromoteBacklogItem(*itemID, core.Task{
			Command: parseArgv(*command), Verify: parseArgv(*verify),
			SubprojectID: *subp, TimeoutSeconds: 300,
		}, a.root, *ready)
		if err != nil {
			exitErr(err)
		}
		fmt.Println(task.ID)
		return 0
	case "create":
		fs := flag.NewFlagSet("backlog create", flag.ContinueOnError)
		proj := fs.String("project", "", "project id or name (required)")
		title := fs.String("title", "", "title (required)")
		desc := fs.String("desc", "", "description")
		category := fs.String("category", "improvement", "category")
		priority := fs.Int("priority", 100, "priority (1=highest)")
		risk := fs.String("risk", "R1", "risk level (R0-R3)")
		ttl := fs.String("ttl", "24h", "discovery TTL (e.g. 24h, 0=disable)")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if *proj == "" || *title == "" {
			exitErr(errors.New("--project and --title are required"))
		}
		p, err := a.Project(*proj)
		if err != nil {
			exitErr(err)
		}
		item := discovery.BacklogItem{
			ID:              core.ID("bl"),
			ProjectID:       p.ID,
			Title:           *title,
			Description:     *desc,
			Category:        *category,
			Priority:        *priority,
			State:           discovery.BacklogStateBacklog,
			Risk:            *risk,
			CreatedAt:       time.Now().UTC(),
			UpdatedAt:       time.Now().UTC(),
			DiscoveryTTL:    *ttl,
			LastDiscoveryAt: nil,
		}
		if err := discovery.ValidateBacklogItem(item); err != nil {
			exitErr(err)
		}
		if err := a.store.SaveBacklogItems([]discovery.BacklogItem{item}); err != nil {
			exitErr(err)
		}
		fmt.Printf("backlog item created: %s\n", item.ID)
		return 0
	case "get":
		fs := flag.NewFlagSet("backlog get", flag.ContinueOnError)
		proj := fs.String("project", "", "project id or name (required)")
		itemID := fs.String("item", "", "item id (required)")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if *proj == "" || *itemID == "" {
			exitErr(errors.New("--project and --item are required"))
		}
		p, err := a.Project(*proj)
		if err != nil {
			exitErr(err)
		}
		item, err := a.store.GetBacklogItem(*itemID)
		if err != nil {
			exitErr(err)
		}
		if item.ProjectID != p.ID {
			exitErr(errors.New("backlog item not in project"))
		}
		printJSON(item)
		return 0
	case "update":
		fs := flag.NewFlagSet("backlog update", flag.ContinueOnError)
		proj := fs.String("project", "", "project id or name (required)")
		itemID := fs.String("item", "", "item id (required)")
		state := fs.String("state", "", "new state")
		priority := fs.Int("priority", 0, "new priority (0=unchanged)")
		worker := fs.String("worker", "", "assigned worker")
		ttl := fs.String("ttl", "", "discovery TTL (e.g. 24h, 0=disable)")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if *proj == "" || *itemID == "" {
			exitErr(errors.New("--project and --item are required"))
		}
		p, err := a.Project(*proj)
		if err != nil {
			exitErr(err)
		}
		item, err := a.store.GetBacklogItem(*itemID)
		if err != nil {
			exitErr(err)
		}
		if item.ProjectID != p.ID {
			exitErr(errors.New("backlog item not in project"))
		}
		if *state != "" {
			item.State = *state
		}
		if *priority > 0 {
			item.Priority = *priority
		}
		if *worker != "" {
			item.AssignedWorker = *worker
		}
		if *ttl != "" {
			item.DiscoveryTTL = *ttl
		}
		item.UpdatedAt = time.Now().UTC()
		if err := discovery.ValidateBacklogItem(*item); err != nil {
			exitErr(err)
		}
		if err := a.store.UpdateBacklogItem(item); err != nil {
			exitErr(err)
		}
		fmt.Printf("backlog item updated: %s\n", item.ID)
		return 0
	}
	usage()
	return 2
}

func (a *App) cmdWorkers(args []string) int {
	if len(args) == 0 {
		usage()
		return 2
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		workers, err := a.store.ListWorkerProfiles()
		if err != nil {
			exitErr(err)
		}
		for _, w := range workers {
			fmt.Printf("%s  %s  harness=%s model=%s load=%d/%d status=%s\n",
				w.ID, w.Name, w.HarnessType, w.ModelName, w.CurrentLoad, w.MaxLoad, w.Status)
		}
		return 0
	case "create":
		fs := flag.NewFlagSet("workers create", flag.ContinueOnError)
		name := fs.String("name", "", "worker name (required)")
		harness := fs.String("harness", "local-process", "harness type")
		model := fs.String("model", "", "model name")
		maxLoad := fs.Int("max-load", 2, "max concurrent tasks")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if *name == "" {
			exitErr(errors.New("--name is required"))
		}
		if *maxLoad <= 0 {
			exitErr(errors.New("--max-load must be > 0"))
		}
		worker := discovery.WorkerProfile{
			ID:            core.ID("wkr"),
			Name:          *name,
			HarnessType:   *harness,
			ModelName:     *model,
			MaxLoad:       *maxLoad,
			Status:        "AVAILABLE",
			LastHeartbeat: time.Now().UTC(),
		}
		if err := a.store.SaveWorkerProfile(&worker); err != nil {
			exitErr(err)
		}
		fmt.Printf("worker created: %s\n", worker.ID)
		return 0
	case "get":
		fs := flag.NewFlagSet("workers get", flag.ContinueOnError)
		id := fs.String("id", "", "worker id (required)")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if *id == "" {
			exitErr(errors.New("--id is required"))
		}
		worker, err := a.store.GetWorkerProfile(*id)
		if err != nil {
			exitErr(err)
		}
		printJSON(worker)
		return 0
	case "heartbeat":
		fs := flag.NewFlagSet("workers heartbeat", flag.ContinueOnError)
		id := fs.String("id", "", "worker id (required)")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if *id == "" {
			exitErr(errors.New("--id is required"))
		}
		if err := a.store.TouchWorkerHeartbeat(*id); err != nil {
			exitErr(err)
		}
		fmt.Println("heartbeat updated")
		return 0
	case "assignments":
		fs := flag.NewFlagSet("workers assignments", flag.ContinueOnError)
		id := fs.String("id", "", "worker id (required)")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if *id == "" {
			exitErr(errors.New("--id is required"))
		}
		assignments, err := a.store.ListAssignments(*id)
		if err != nil {
			exitErr(err)
		}
		for _, a := range assignments {
			fmt.Printf("%s  backlog=%s subproject=%s status=%s assigned=%s\n",
				a.ID, a.BacklogItemID, a.SubprojectID, a.Status, a.AssignedAt.Format(time.RFC3339))
		}
		return 0
	}
	usage()
	return 2
}

func (a *App) cmdCycle(args []string) int {
	if len(args) == 0 {
		usage()
		return 2
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "run":
		fs := flag.NewFlagSet("cycle run", flag.ContinueOnError)
		proj := fs.String("project", "", "project id or name (required)")
		dry := fs.Bool("dry-run", false, "show what would run without executing")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if *proj == "" {
			exitErr(errors.New("--project is required"))
		}
		p, err := a.Project(*proj)
		if err != nil {
			exitErr(err)
		}
		eng := a.newEngine()
		ctx := context.Background()
		reports, err := eng.RunModelDrivenCycle(ctx, p.ID, *dry)
		if err != nil {
			exitErr(err)
		}
		for _, r := range reports {
			fmt.Printf("  %-12s %s  %s\n", r.Outcome, r.TaskID, r.Detail)
		}
		if *dry {
			fmt.Println("(dry-run)")
		}
		return 0
	}
	usage()
	return 2
}

// cmdInspect provides inspection maintenance. `inspect reeval` re-evaluates
// historical inspection findings with the corrected scanner, preserving
// original records and transitioning only demonstrated false positives to
// SUPERSEDED with explicit evidence.
func (a *App) cmdInspect(args []string) int {
	if len(args) == 0 || args[0] != "reeval" {
		exitErr(errors.New("usage: praxion inspect reeval --project P"))
	}
	fs := flag.NewFlagSet("inspect reeval", flag.ContinueOnError)
	proj := fs.String("project", "", "project id or name (required)")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if *proj == "" {
		exitErr(errors.New("--project is required"))
	}
	p, err := a.Project(*proj)
	if err != nil {
		exitErr(err)
	}
	if !modeAllowsWork(core.EffectiveMode(p)) {
		exitErr(fmt.Errorf("project mode %s does not permit inspection re-evaluation", core.EffectiveMode(p)))
	}
	eng := a.newEngine()
	res, err := eng.ReevaluateInspectionFindings(p.ID)
	if err != nil {
		exitErr(err)
	}
	printJSON(res)
	return 0
}

func (a *App) cmdProblem(args []string) int {
	if len(args) == 0 {
		usage()
		return 2
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "add":
		fs := flag.NewFlagSet("problem add", flag.ContinueOnError)
		proj := fs.String("project", "", "project id or name (required)")
		title := fs.String("title", "", "problem title (required)")
		desc := fs.String("desc", "", "description")
		cat := fs.String("category", "defect", "category (defect, missing_feature, risk, improvement, performance, documentation, security)")
		origin := fs.String("origin", "manual", "origin (manual, discovery, review, crash, test)")
		component := fs.String("component", "", "affected component")
		severity := fs.String("severity", "MEDIUM", "severity (LOW, MEDIUM, HIGH, CRITICAL)")
		priority := fs.Int("priority", 100, "priority (lower = higher)")
		risk := fs.String("risk", "R1", "risk class R0..R3")
		acceptance := fs.String("acceptance", "", "acceptance criteria")
		evidence := fs.String("evidence", "", "evidence reference")
		command := fs.String("command", "", "command to execute when this problem is materialized into a task")
		verify := fs.String("verify", "", "verification command for the materialized task")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if *proj == "" || *title == "" {
			exitErr(errors.New("--project and --title are required"))
		}
		p, err := a.Project(*proj)
		if err != nil {
			exitErr(err)
		}
		pr := core.Problem{
			Command: parseArgv(*command), Verify: parseArgv(*verify),
			ProjectID: p.ID, Title: *title, Description: *desc, Category: *cat,
			Origin: *origin, Component: *component, Severity: strings.ToUpper(*severity),
			Priority: *priority, Risk: strings.ToUpper(*risk), Acceptance: *acceptance,
		}
		if *evidence != "" {
			pr.EvidenceRefs = []string{*evidence}
		}
		if err := core.ValidateProblem(&pr); err != nil {
			exitErr(err)
		}
		created, err := a.store.CreateProblem(pr)
		if err != nil {
			exitErr(err)
		}
		fmt.Println(created.ID)
		return 0
	case "list":
		fs := flag.NewFlagSet("problem list", flag.ContinueOnError)
		proj := fs.String("project", "", "project id or name")
		status := fs.String("status", "", "filter status")
		cat := fs.String("category", "", "filter category")
		open := fs.Bool("open", false, "only open problems")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		projectID := ""
		if *proj != "" {
			p, err := a.Project(*proj)
			if err != nil {
				exitErr(err)
			}
			projectID = p.ID
		}
		items, err := a.store.ListProblems(projectID, *status, *cat)
		if err != nil {
			exitErr(err)
		}
		for _, p := range items {
			if *open && (p.Status == core.ProblemResolved || p.Status == core.ProblemVerified || p.Status == core.ProblemRejected || p.Status == core.ProblemWontFix) {
				continue
			}
			fmt.Printf("%s  %-12s %-8s P%d %s  %s\n", p.ID, p.Status, p.Severity, p.Priority, p.Category, p.Title)
		}
		return 0
	case "get":
		fs := flag.NewFlagSet("problem get", flag.ContinueOnError)
		id := fs.String("id", "", "problem id (required)")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if *id == "" {
			exitErr(errors.New("--id is required"))
		}
		p, err := a.store.GetProblem(*id)
		if err != nil {
			exitErr(err)
		}
		printJSON(p)
		return 0
	case "status":
		fs := flag.NewFlagSet("problem status", flag.ContinueOnError)
		id := fs.String("id", "", "problem id (required)")
		to := fs.String("to", "", "new status (required)")
		resolution := fs.String("resolution", "", "resolution text (for RESOLVED)")
		evidence := fs.String("evidence", "", "evidence reference (required for VERIFIED)")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if *id == "" || *to == "" {
			exitErr(errors.New("--id and --to are required"))
		}
		var refs []string
		if *evidence != "" {
			refs = []string{*evidence}
		}
		p, err := a.store.TransitionProblemStatus(*id, strings.ToUpper(*to), *resolution, refs)
		if err != nil {
			exitErr(err)
		}
		fmt.Printf("problem %s -> %s\n", p.ID, p.Status)
		return 0
	case "update":
		fs := flag.NewFlagSet("problem update", flag.ContinueOnError)
		id := fs.String("id", "", "problem id (required)")
		priority := fs.Int("priority", -1, "new priority")
		severity := fs.String("severity", "", "new severity")
		rootCause := fs.String("root-cause", "", "root cause")
		worker := fs.String("worker", "", "assigned worker")
		taskID := fs.String("task", "", "linked task id")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if *id == "" {
			exitErr(errors.New("--id is required"))
		}
		if *taskID != "" {
			pr, perr := a.store.GetProblem(*id)
			if perr != nil {
				exitErr(perr)
			}
			st, _, lerr := a.store.Load()
			if lerr != nil {
				exitErr(lerr)
			}
			t, ok := st.Tasks[*taskID]
			if !ok || t.ProjectID != pr.ProjectID {
				exitErr(fmt.Errorf("task %s not found in problem project", *taskID))
			}
		}
		err := a.store.UpdateProblem(*id, "ProblemUpdated", func(p *core.Problem) error {
			if *severity != "" {
				p.Severity = strings.ToUpper(*severity)
			}
			if verr := core.ValidateProblem(p); verr != nil {
				return verr
			}
			if *priority >= 0 {
				p.Priority = *priority
			}
			if *rootCause != "" {
				p.RootCause = *rootCause
			}
			if *worker != "" {
				p.AssignedWorker = *worker
			}
			if *taskID != "" {
				p.TaskID = *taskID
			}
			return nil
		})
		if err != nil {
			exitErr(err)
		}
		fmt.Printf("problem updated: %s\n", *id)
		return 0
	case "promote":
		fs := flag.NewFlagSet("problem promote", flag.ContinueOnError)
		id := fs.String("id", "", "problem id (required)")
		command := fs.String("command", "", "command to execute, quoted argv string")
		verify := fs.String("verify", "", "independent verification command")
		autofix := fs.Bool("autofix", false, "create a model autofix task (proposes validated source edits, then verifies)")
		modelName := fs.String("model", "", "model for autofix tasks")
		prompt := fs.String("prompt", "", "extra instructions for autofix tasks")
		ready := fs.Bool("ready", false, "transition task directly to READY")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if *id == "" {
			exitErr(errors.New("--id is required"))
		}
		t := core.Task{Command: parseArgv(*command), Verify: parseArgv(*verify), TimeoutSeconds: 600}
		if *autofix {
			p, err := a.store.GetProblem(*id)
			if err != nil {
				exitErr(err)
			}
			proj, err := a.Project(p.ProjectID)
			if err != nil {
				exitErr(err)
			}
			if strings.TrimSpace(proj.Workspace) == "" {
				exitErr(errors.New("project has no workspace directory configured; set with 'project create --workspace' or 'PUT /projects/{id}'"))
			}
			t.Mode = "autofix"
			t.Model = *modelName
			if t.Model == "" {
				t.Model = proj.Model
			}
			if t.Model == "" {
				exitErr(errors.New("--model is required for autofix (or set the project model)"))
			}
			t.Workspace = proj.Workspace
			t.Prompt = fmt.Sprintf("Fix this problem:\nTitle: %s\nDescription: %s\nRoot cause: %s\nAcceptance: %s\n%s",
				p.Title, p.Description, p.RootCause, p.Acceptance, *prompt)
			if len(t.Verify) == 0 {
				t.Verify = []string{"sh", "-c", "go test ./..."}
			}
			if t.Risk == "" {
				t.Risk = p.Risk
			}
			if t.Risk == "" {
				t.Risk = "R1"
			}
		}
		task, err := a.store.PromoteProblem(*id, t, a.root, *ready)
		if err != nil {
			exitErr(err)
		}
		fmt.Println(task.ID)
		return 0
	case "summary":
		fs := flag.NewFlagSet("problem summary", flag.ContinueOnError)
		proj := fs.String("project", "", "project id or name (required)")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if *proj == "" {
			exitErr(errors.New("--project is required"))
		}
		p, err := a.Project(*proj)
		if err != nil {
			exitErr(err)
		}
		sum, err := a.store.ProblemsSummary(p.ID)
		if err != nil {
			exitErr(err)
		}
		printJSON(sum)
		return 0
	}
	usage()
	return 2
}

func (a *App) cmdBackup(args []string) int {
	if len(args) != 1 {
		exitErr(errors.New("usage: praxion backup <file>"))
	}
	dest := args[0]
	if !filepath.IsAbs(dest) {
		dest = filepath.Join(a.root, dest)
	}
	if err := a.store.Backup(dest); err != nil {
		exitErr(err)
	}
	fmt.Printf("backup written and validated: %s\n", dest)
	return 0
}

func (a *App) cmdRestore(args []string) int {
	if len(args) != 1 {
		exitErr(errors.New("usage: praxion restore <file>"))
	}
	src := args[0]
	if !filepath.IsAbs(src) {
		src = filepath.Join(a.root, src)
	}
	pre, err := a.store.Restore(src)
	if err != nil {
		exitErr(err)
	}
	fmt.Printf("restored from validated backup: %s\npre-restore copy: %s\n", src, pre)
	return 0
}
