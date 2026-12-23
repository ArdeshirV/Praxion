package cli

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"

	"praxion/internal/apirouter"
	"praxion/internal/core"
)

// cmdAPI exposes API-centric routing configuration, experience and
// authorization observability. It never prints credentials.
func (a *App) cmdAPI(args []string) int {
	if len(args) == 0 {
		usage()
		return 2
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "config":
		return a.apiConfig(rest)
	case "endpoints":
		return a.apiEndpoints(rest)
	case "experience":
		return a.apiExperience(rest)
	case "route":
		return a.apiRoute(rest)
	case "authorize":
		return a.apiAuthorize(rest)
	case "decisions":
		return a.apiDecisions(rest)
	case "reservations":
		return a.apiReservations(rest)
	case "authorizations":
		return a.apiAuthorizations(rest)
	default:
		exitErr(fmt.Errorf("unknown api subcommand %q", sub))
		return 2
	}
}

func (a *App) apiConfig(args []string) int {
	if len(args) == 0 {
		exitErr(errors.New("usage: praxion api config inspect|validate [--scope system|project]"))
	}
	sub := args[0]
	fs := flag.NewFlagSet("api config", flag.ContinueOnError)
	scope := fs.String("scope", "", "system or project")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	switch sub {
	case "inspect":
		res, err := apirouter.ResolveConfig(a.root)
		if err != nil {
			exitErr(err)
		}
		if *scope == "" || *scope == res.Scope {
			printJSON(res)
			return 0
		}
		if *scope == "project" {
			path := apirouter.ProjectConfigPath(a.root)
			b, rerr := os.ReadFile(path)
			if rerr != nil {
				exitErr(fmt.Errorf("project api config %s: %w", path, rerr))
			}
			var cfg apirouter.Config
			if jerr := jsonUnmarshalStrict(b, &cfg); jerr != nil {
				exitErr(fmt.Errorf("project api config %s is invalid: %w", path, jerr))
			}
			printJSON(map[string]any{"scope": "project", "path": path, "config": cfg})
			return 0
		}
		path, perr := apirouter.SystemConfigPath()
		if perr != nil {
			exitErr(perr)
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			exitErr(fmt.Errorf("system api config %s: %w", path, rerr))
		}
		var cfg apirouter.Config
		if jerr := jsonUnmarshalStrict(b, &cfg); jerr != nil {
			exitErr(fmt.Errorf("system api config %s is invalid: %w", path, jerr))
		}
		printJSON(map[string]any{"scope": "system", "path": path, "config": cfg})
		return 0
	case "validate":
		if *scope == "system" {
			path, err := apirouter.SystemConfigPath()
			if err != nil {
				exitErr(err)
			}
			if err := apirouter.ValidateConfigFile(path); err != nil {
				exitErr(err)
			}
			fmt.Println("system api config: valid")
			return 0
		}
		if *scope == "project" {
			path := apirouter.ProjectConfigPath(a.root)
			if err := apirouter.ValidateConfigFile(path); err != nil {
				exitErr(err)
			}
			fmt.Println("project api config: valid")
			return 0
		}
		res, err := apirouter.ResolveConfig(a.root)
		if err != nil {
			exitErr(err)
		}
		if res.Scope == "none" {
			fmt.Println("api config: none configured")
			return 0
		}
		if err := res.Config.Validate(); err != nil {
			exitErr(err)
		}
		fmt.Printf("api config: valid (%s scope, %d endpoints)\n", res.Scope, len(res.Config.Endpoints))
		return 0
	}
	exitErr(fmt.Errorf("unknown api config subcommand %q", sub))
	return 2
}

func (a *App) apiEndpoints(args []string) int {
	fs := flag.NewFlagSet("api endpoints", flag.ContinueOnError)
	cat := fs.String("category", "", "filter by task category")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	res, err := apirouter.ResolveConfig(a.root)
	if err != nil {
		exitErr(err)
	}
	if res.Scope == "none" {
		exitErr(errors.New("no api configuration found (project .praxion/apis.json or system apis.json)"))
	}
	projectID := firstProjectIDFromStore(a)
	sysPath, _ := apirouter.SystemExperiencePath()
	projExp := &apirouter.Experience{Path: apirouter.ProjectExperiencePath(a.root)}
	sysExp := &apirouter.Experience{Path: sysPath}
	r, err := apirouter.New(res.Config, res.Scope, projExp, sysExp, projExp)
	if err != nil {
		exitErr(err)
	}
	// For each endpoint expose eligibility for a generic task requirement.
	var out []map[string]any
	for _, ep := range res.Config.Endpoints {
		req := apirouter.TaskRequirement{Capabilities: ep.Capabilities, Category: *cat, MinContext: 0}
		dec, _, _ := r.Select(projectID, req)
		var cand apirouter.Candidate
		for _, c := range dec.Candidates {
			if c.EndpointID == ep.ID {
				cand = c
			}
		}
		out = append(out, map[string]any{
			"endpoint": ep, "eligible": cand.Eligible, "reject_reason": cand.RejectReason,
			"scope": res.Scope,
		})
	}
	printJSON(out)
	return 0
}

func (a *App) apiExperience(args []string) int {
	fs := flag.NewFlagSet("api experience", flag.ContinueOnError)
	scope := fs.String("scope", "", "system or project (default both)")
	endpoint := fs.String("endpoint", "", "endpoint id")
	category := fs.String("category", "", "task category")
	compare := fs.Bool("compare", false, "compare system and project stats side by side")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *scope != "" && *scope != "project" && *scope != "system" {
		exitErr(fmt.Errorf("invalid --scope %q (expected project or system)", *scope))
	}
	sysPath, err := apirouter.SystemExperiencePath()
	if err != nil {
		exitErr(err)
	}
	projExp := apirouter.Experience{Path: apirouter.ProjectExperiencePath(a.root)}
	sysExp := apirouter.Experience{Path: sysPath}
	type env struct {
		Scope string                  `json:"scope"`
		Stats []apirouter.Stats       `json:"stats"`
		Obs   []apirouter.Observation `json:"observations,omitempty"`
	}
	build := func(exp apirouter.Experience, name string) (env, error) {
		obs, lerr := exp.List(name, *endpoint, *category, "")
		if lerr != nil {
			return env{}, lerr
		}
		byEp := map[string][]apirouter.Observation{}
		for _, o := range obs {
			byEp[o.EndpointID] = append(byEp[o.EndpointID], o)
		}
		keys := make([]string, 0, len(byEp))
		for k := range byEp {
			keys = append(keys, k)
		}
		sortStrings(keys)
		var stats []apirouter.Stats
		for _, k := range keys {
			st := apirouter.Aggregate(byEp[k])
			st.EndpointID = k
			stats = append(stats, st)
		}
		return env{Scope: name, Stats: stats, Obs: obs}, nil
	}
	if *compare {
		pe, perr := build(projExp, "project")
		if perr != nil {
			exitErr(perr)
		}
		se, serr := build(sysExp, "system")
		if serr != nil {
			exitErr(serr)
		}
		printJSON(map[string]any{"project": pe, "system": se})
		return 0
	}
	out := map[string]any{}
	if *scope == "" || *scope == "project" {
		pe, perr := build(projExp, "project")
		if perr != nil {
			exitErr(perr)
		}
		out["project"] = pe
	}
	if *scope == "" || *scope == "system" {
		se, serr := build(sysExp, "system")
		if serr != nil {
			exitErr(serr)
		}
		out["system"] = se
	}
	printJSON(out)
	return 0
}

func (a *App) apiRoute(args []string) int {
	fs := flag.NewFlagSet("api route", flag.ContinueOnError)
	taskID := fs.String("task", "", "task id")
	cat := fs.String("category", "", "task category")
	caps := fs.String("capability", "", "comma-separated required capabilities")
	minCtx := fs.Int("min-context", 0, "minimum context window")
	maxCost := fs.Float64("max-cost", 0, "maximum expected cost USD")
	estTokens := fs.Int("estimate-tokens", 1024, "estimated total tokens")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	projectID := ""
	if *taskID != "" {
		st, _, lerr := a.store.Load()
		if lerr != nil {
			exitErr(lerr)
		}
		t, ok := st.Tasks[*taskID]
		if !ok {
			exitErr(fmt.Errorf("task %s not found", *taskID))
		}
		projectID = t.ProjectID
		if *cat == "" {
			*cat = t.Category
		}
		if *caps == "" {
			*caps = joinStrings(t.Capabilities, ",")
		}
		if *maxCost == 0 {
			*maxCost = t.MaxCostUSD
		}
		if t.ExpectedTokens > 0 && *estTokens == 1024 {
			*estTokens = t.ExpectedTokens
		}
	}
	if projectID == "" {
		projectID = firstProjectIDFromStore(a)
	}
	res, err := apirouter.ResolveConfig(a.root)
	if err != nil {
		exitErr(err)
	}
	if res.Scope == "none" {
		exitErr(errors.New("no api configuration found"))
	}
	sysPath, _ := apirouter.SystemExperiencePath()
	projExp := &apirouter.Experience{Path: apirouter.ProjectExperiencePath(a.root)}
	sysExp := &apirouter.Experience{Path: sysPath}
	r, err := apirouter.New(res.Config, res.Scope, projExp, sysExp, projExp)
	if err != nil {
		exitErr(err)
	}
	dec, sel, derr := r.Select(projectID, apirouter.TaskRequirement{
		TaskID: *taskID, Capabilities: splitCSV(*caps), Category: *cat,
		MinContext: *minCtx, MaxCostUSD: *maxCost, EstimateTokens: *estTokens,
	})
	if derr != nil {
		exitErr(derr)
	}
	_ = sel
	printJSON(dec)
	return 0
}

func (a *App) apiAuthorize(args []string) int {
	if len(args) == 0 || args[0] != "paid" {
		exitErr(errors.New("usage: praxion api authorize paid --project P --task T --endpoint E --max-cost USD --max-tokens N"))
	}
	fs := flag.NewFlagSet("api authorize paid", flag.ContinueOnError)
	proj := fs.String("project", "", "project id or name (required)")
	taskID := fs.String("task", "", "task id (required)")
	endpoint := fs.String("endpoint", "", "endpoint id (required)")
	maxCost := fs.Float64("max-cost", 0, "maximum authorized cost USD (required)")
	maxTokens := fs.Int("max-tokens", 0, "maximum authorized tokens (required)")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if *proj == "" || *taskID == "" || *endpoint == "" || *maxCost <= 0 || *maxTokens <= 0 {
		exitErr(errors.New("project, task, endpoint, positive max-cost and max-tokens are required"))
	}
	p, err := a.Project(*proj)
	if err != nil {
		exitErr(err)
	}
	st, _, lerr := a.store.Load()
	if lerr != nil {
		exitErr(lerr)
	}
	if t, ok := st.Tasks[*taskID]; !ok || t.ProjectID != p.ID {
		exitErr(fmt.Errorf("task %s not found in project %s", *taskID, p.ID))
	}
	res, rerr := apirouter.ResolveConfig(a.root)
	if rerr != nil {
		exitErr(rerr)
	}
	if _, ok := res.Config.EndpointByID(*endpoint); !ok {
		exitErr(fmt.Errorf("endpoint %q not configured in active api config", *endpoint))
	}
	projExp := &apirouter.Experience{Path: apirouter.ProjectExperiencePath(a.root)}
	auth, err := projExp.AuthorizePaid(apirouter.PaidAuthorization{
		ProjectID: p.ID, TaskID: *taskID, EndpointID: *endpoint,
		MaxCostUSD: *maxCost, MaxTokens: *maxTokens,
	})
	if err != nil {
		exitErr(err)
	}
	printJSON(auth)
	return 0
}

func (a *App) apiAuthorizations(args []string) int {
	fs := flag.NewFlagSet("api authorizations", flag.ContinueOnError)
	taskID := fs.String("task", "", "filter by task id")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	projectID := firstProjectIDFromStore(a)
	if *taskID != "" {
		st, _, lerr := a.store.Load()
		if lerr != nil {
			exitErr(lerr)
		}
		t, ok := st.Tasks[*taskID]
		if !ok {
			exitErr(fmt.Errorf("task %s not found", *taskID))
		}
		projectID = t.ProjectID
	}
	exp := apirouter.Experience{Path: apirouter.ProjectExperiencePath(a.root)}
	auths, err := exp.ListAuthorizations(projectID, *taskID)
	if err != nil {
		exitErr(err)
	}
	if auths == nil {
		auths = []apirouter.PaidAuthorization{}
	}
	printJSON(auths)
	return 0
}

func (a *App) apiReservations(args []string) int {
	fs := flag.NewFlagSet("api reservations", flag.ContinueOnError)
	taskID := fs.String("task", "", "filter by task id")
	jsonOut := fs.Bool("json", false, "JSON output")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	_ = jsonOut
	projectID := firstProjectIDFromStore(a)
	if *taskID != "" {
		st, _, lerr := a.store.Load()
		if lerr != nil {
			exitErr(lerr)
		}
		t, ok := st.Tasks[*taskID]
		if !ok {
			exitErr(fmt.Errorf("task %s not found", *taskID))
		}
		projectID = t.ProjectID
	}
	exp := apirouter.Experience{Path: apirouter.ProjectExperiencePath(a.root)}
	res, err := exp.ListReservations(projectID, *taskID)
	if err != nil {
		exitErr(err)
	}
	if res == nil {
		res = []apirouter.Reservation{}
	}
	printJSON(res)
	return 0
}

func (a *App) apiDecisions(args []string) int {
	fs := flag.NewFlagSet("api decisions", flag.ContinueOnError)
	jsonOut := fs.Bool("json", false, "JSON output")
	taskID := fs.String("task", "", "filter by task id")
	limit := fs.Int("limit", apirouter.DecisionsDefaultLimit, "maximum decisions returned (bounded)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *limit <= 0 {
		exitErr(errors.New("--limit must be >= 1"))
	}
	_ = jsonOut
	projectID := firstProjectIDFromStore(a)
	if *taskID != "" {
		st, _, lerr := a.store.Load()
		if lerr != nil {
			exitErr(lerr)
		}
		t, ok := st.Tasks[*taskID]
		if !ok {
			exitErr(fmt.Errorf("task %s not found", *taskID))
		}
		projectID = t.ProjectID
	}
	projExp := apirouter.Experience{Path: apirouter.ProjectExperiencePath(a.root)}
	decs, err := projExp.ListDecisionsLimited(projectID, *taskID, *limit)
	if err != nil {
		exitErr(err)
	}
	if decs == nil {
		decs = []apirouter.RoutingDecision{}
	}
	printJSON(decs)
	return 0
}

func jsonUnmarshalStrict(b []byte, v any) error {
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

func firstProjectIDFromStore(a *App) string {
	st, _, err := a.store.Load()
	if err != nil {
		return ""
	}
	return firstProjectIDOf(st)
}

func firstProjectIDOf(st core.State) string {
	ids := make([]string, 0, len(st.Projects))
	for id := range st.Projects {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	if len(ids) == 0 {
		return ""
	}
	return ids[0]
}

func joinStrings(xs []string, sep string) string { return strings.Join(xs, sep) }
