package apirouter

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

// TaskRequirement describes what a task needs from an endpoint.
type TaskRequirement struct {
	TaskID         string   `json:"task_id,omitempty"`
	Capabilities   []string `json:"capabilities,omitempty"`
	Category       string   `json:"category,omitempty"`
	MinContext     int      `json:"min_context,omitempty"`
	MaxCostUSD     float64  `json:"max_cost_usd,omitempty"` // expected call ceiling (0 = unbounded)
	EstimateTokens int      `json:"estimate_tokens,omitempty"`
	Exclude        []string `json:"exclude,omitempty"`
}

// Decision explains why an endpoint was selected or rejected. It is
// deterministic given config, requirements and experience samples.
type Decision struct {
	Selected   string      `json:"selected,omitempty"`
	Candidates []Candidate `json:"candidates"`
	Scope      string      `json:"scope"`
	Routed     bool        `json:"routed"`
	Reason     string      `json:"reason,omitempty"`
}

type Candidate struct {
	EndpointID   string   `json:"endpoint_id"`
	Eligible     bool     `json:"eligible"`
	RejectReason string   `json:"reject_reason,omitempty"`
	Provider     string   `json:"provider,omitempty"`
	Model        string   `json:"model,omitempty"`
	ModelVersion string   `json:"model_version,omitempty"`
	Billing      string   `json:"billing"`
	ExpectedCost float64  `json:"expected_cost_usd"`
	Score        float64  `json:"score"`
	Uses         string   `json:"uses"` // "task-specific", "category", "endpoint", "prior"
	Confidence   float64  `json:"confidence"`
	Stats        Stats    `json:"stats"`
	Reasons      []string `json:"reasons"`
}

// Router selects endpoints deterministically using config + experience.
type Router struct {
	Scope      string
	Cfg        Config
	ProjectExp *Experience
	SystemExp  *Experience
	PaidAuth   *Experience // authorization store (project experience db)
}

// New builds a router from a resolved config and experience stores.
func New(cfg Config, scope string, projectExp, systemExp *Experience, auth *Experience) (*Router, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if projectExp == nil {
		projectExp = &Experience{}
	}
	if systemExp == nil {
		systemExp = &Experience{}
	}
	if auth == nil {
		auth = projectExp
	}
	return &Router{Scope: scope, Cfg: cfg, ProjectExp: projectExp, SystemExp: systemExp, PaidAuth: auth}, nil
}

// expectedCost estimates the call cost for one endpoint from its price list
// and the requirement's token estimate. Missing prices are 0 (FREE endpoints).
func expectedCost(e Endpoint, req TaskRequirement) float64 {
	in := float64(req.EstimateTokens) / 2
	out := float64(req.EstimateTokens) / 2
	if out > float64(e.MaxOutput) && e.MaxOutput > 0 {
		out = float64(e.MaxOutput)
	}
	return in/1000*e.CostPer1KIn + out/1000*e.CostPer1KOut
}

// MergeStats combines project and system observations without double-counting:
// observations sharing execution_id and endpoint_id are counted once, project
// provenance wins for overlapping execution ids.
func MergeStats(project, system []Observation) []Observation {
	seen := map[string]bool{}
	out := make([]Observation, 0, len(project)+len(system))
	for _, o := range project {
		k := o.ExecutionID + "\x00" + o.EndpointID
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, o)
	}
	for _, o := range system {
		k := o.ExecutionID + "\x00" + o.EndpointID
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, o)
	}
	return out
}

func hasAll(have, need []string) bool {
	for _, n := range need {
		found := false
		for _, h := range have {
			if strings.EqualFold(h, n) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// Select evaluates endpoints in deterministic order, records rejection reasons
// and selects the highest-scoring eligible endpoint. Experience precedence:
// task-category observations on this endpoint > endpoint observations; both
// project and system scopes are consulted (merged without double counting).
func (r *Router) Select(projectID string, req TaskRequirement) (Decision, string, error) {
	dec := Decision{Scope: r.Scope}
	projObs, err := r.read(projectID, r.ProjectExp, "project")
	if err != nil {
		return dec, "", err
	}
	sysObs, err := r.read(projectID, r.SystemExp, "system")
	if err != nil {
		return dec, "", err
	}
	allObs := MergeStats(projObs, sysObs)

	eps := append([]Endpoint(nil), r.Cfg.Endpoints...)
	sort.Slice(eps, func(i, j int) bool { return eps[i].ID < eps[j].ID })

	var eligible []Candidate
	for _, e := range eps {
		c := Candidate{EndpointID: e.ID, Provider: e.Provider, Model: e.Model, ModelVersion: e.ModelVersion,
			Billing: strings.ToUpper(e.Billing), ExpectedCost: expectedCost(e, req)}
		if containsFold(req.Exclude, e.ID) {
			c.RejectReason = "excluded after earlier failure"
			dec.Candidates = append(dec.Candidates, c)
			continue
		}
		if !hasAll(e.Capabilities, req.Capabilities) {
			c.RejectReason = "missing required capabilities " + strings.Join(req.Capabilities, ",")
			dec.Candidates = append(dec.Candidates, c)
			continue
		}
		if req.MinContext > 0 && e.ContextWindow > 0 && e.ContextWindow < req.MinContext {
			c.RejectReason = fmt.Sprintf("context window %d < required %d", e.ContextWindow, req.MinContext)
			dec.Candidates = append(dec.Candidates, c)
			continue
		}
		if req.Category != "" && len(e.Categories) > 0 && !containsFold(e.Categories, req.Category) {
			c.RejectReason = fmt.Sprintf("endpoint does not serve category %q", req.Category)
			dec.Candidates = append(dec.Candidates, c)
			continue
		}
		if req.MaxCostUSD > 0 && c.ExpectedCost > req.MaxCostUSD {
			c.RejectReason = fmt.Sprintf("expected cost $%.4f exceeds ceiling $%.4f", c.ExpectedCost, req.MaxCostUSD)
			dec.Candidates = append(dec.Candidates, c)
			continue
		}
		// Paid endpoint requires explicit authorization for this task+endpoint.
		if c.Billing == BillingPaid {
			auth, aerr := r.PaidAuth.GetAuthorization(projectID, req.TaskID, e.ID)
			if aerr != nil {
				c.RejectReason = "paid endpoint requires authorization: " + aerr.Error()
				dec.Candidates = append(dec.Candidates, c)
				continue
			}
			if auth.RemainingCost() <= 0 || auth.RemainingTokens() <= 0 {
				c.RejectReason = "paid endpoint authorization exhausted"
				dec.Candidates = append(dec.Candidates, c)
				continue
			}
			if c.ExpectedCost > auth.RemainingCost() {
				c.RejectReason = fmt.Sprintf("expected cost $%.4f exceeds remaining authorized $%.4f", c.ExpectedCost, auth.RemainingCost())
				dec.Candidates = append(dec.Candidates, c)
				continue
			}
			if req.EstimateTokens > 0 && req.EstimateTokens > auth.RemainingTokens() {
				c.RejectReason = fmt.Sprintf("estimated tokens %d exceed remaining authorized %d", req.EstimateTokens, auth.RemainingTokens())
				dec.Candidates = append(dec.Candidates, c)
				continue
			}
			c.Reasons = append(c.Reasons, fmt.Sprintf("paid authorization valid (remaining cost $%.4f, remaining tokens %d)",
				auth.RemainingCost(), auth.RemainingTokens()))
		}
		// Stats: identity-scoped to the configured model revision when known,
		// so observations from a silently changed model are not attributed to
		// the historical identity. Prefer task-category observations.
		catObs := filterObs(allObs, e.ID, e.ModelVersion, req.Category)
		epObs := filterObs(allObs, e.ID, e.ModelVersion, "")
		chosen, uses := epObs, "endpoint"
		if len(catObs) > 0 {
			chosen, uses = catObs, "category"
		}
		if len(chosen) > 0 {
			hasTask := false
			for _, o := range chosen {
				if o.TaskSuccess != nil {
					hasTask = true
					break
				}
			}
			if hasTask {
				uses = "task-specific"
			}
		} else {
			uses = "prior"
		}
		c.Stats = Aggregate(chosen)
		c.Stats.EndpointID = e.ID
		c.Confidence = c.Stats.Confidence
		c.Uses = uses
		c.Score = score(c, req)
		c.Eligible = true
		if len(chosen) == 0 {
			c.Reasons = append(c.Reasons, "no endpoint performance samples; conservative prior")
		} else {
			c.Reasons = append(c.Reasons, fmt.Sprintf("%s confidence=%.2f samples=%d success_rate=%.2f quality=%.2f cost_samples=%d latency_samples=%d recent_samples=%d recent_success_rate=%.2f degraded=%v",
				uses, c.Confidence, c.Stats.Samples, c.Stats.SuccessRateEstimate, c.Stats.AvgQuality, c.Stats.CostSamples, c.Stats.LatencySamples, c.Stats.RecentSamples, c.Stats.RecentSuccessRate, c.Stats.Degraded))
		}
		c.Reasons = append(c.Reasons, fmt.Sprintf("expected_cost=%.6f billing=%s", c.ExpectedCost, c.Billing))
		dec.Candidates = append(dec.Candidates, c)
		eligible = append(eligible, c)
	}
	if len(eligible) == 0 {
		dec.Reason = "no eligible endpoint satisfies requirements and authorization"
		return dec, "", nil
	}
	sort.SliceStable(eligible, func(i, j int) bool {
		if eligible[i].Score != eligible[j].Score {
			return eligible[i].Score > eligible[j].Score
		}
		if eligible[i].ExpectedCost != eligible[j].ExpectedCost {
			return eligible[i].ExpectedCost < eligible[j].ExpectedCost
		}
		return eligible[i].EndpointID < eligible[j].EndpointID
	})
	dec.Selected = eligible[0].EndpointID
	dec.Routed = true
	dec.Reason = fmt.Sprintf("selected %s (%s, score=%.4f)", eligible[0].EndpointID, eligible[0].Uses, eligible[0].Score)
	// Reflect the selected endpoint in candidate list ordering too.
	dec.Candidates = sortCandidates(dec.Candidates, eligible)
	return dec, eligible[0].EndpointID, nil
}

func sortCandidates(all []Candidate, eligible []Candidate) []Candidate {
	rank := map[string]int{}
	for i, c := range eligible {
		rank[c.EndpointID] = i
	}
	out := append([]Candidate(nil), all...)
	sort.SliceStable(out, func(i, j int) bool {
		ri, oki := rank[out[i].EndpointID]
		rj, okj := rank[out[j].EndpointID]
		if oki && okj {
			return ri < rj
		}
		if oki != okj {
			return oki
		}
		return out[i].EndpointID < out[j].EndpointID
	})
	return out
}

// score is deterministic: confidence-weighted success rate and quality,
// cost penalty, bounded low-confidence exploration bonus. Unknown history
// gets a neutral prior, not a fabricated success.
func score(c Candidate, req TaskRequirement) float64 {
	base := 0.5
	if c.Stats.TaskSuccesses+c.Stats.TaskFailures > 0 {
		// Evidence-weighted: blend observed success with neutral prior.
		// When recent observations exist, blend historical and recent rates so
		// degradation or improvement is reflected rather than hidden.
		rate := c.Stats.SuccessRateEstimate
		if c.Stats.RecentSamples >= 3 {
			rate = 0.6*c.Stats.SuccessRateEstimate + 0.4*c.Stats.RecentSuccessRate
		}
		base = c.Confidence*rate + (1-c.Confidence)*0.5
	}
	s := base
	if c.Stats.Degraded {
		s -= 0.15
	}
	if c.Stats.QualitySamples > 0 {
		s += 0.25 * c.Confidence * (c.Stats.AvgQuality - 0.5)
	}
	if c.Stats.Samples == 0 {
		s += 0.05 // small controlled exploration for unmeasured endpoints
	}
	// cost penalty relative to requirement ceiling or absolute price.
	cost := c.ExpectedCost
	if req.MaxCostUSD > 0 {
		cost = cost / req.MaxCostUSD
	}
	s -= 0.20 * cost
	if c.Stats.StabilityScore() > 0 {
		s -= 0.10 * (1 - c.Stats.StabilityScore())
	}
	return s
}

// StabilityScore is a simple reliability proxy based on availability.
func (s Stats) StabilityScore() float64 {
	total := s.AvailabilityOK + s.AvailabilityFail
	if total == 0 {
		return 0
	}
	return float64(s.AvailabilityOK) / float64(total)
}

func (r *Router) read(projectID string, exp *Experience, scope string) ([]Observation, error) {
	if exp == nil || exp.Path == "" {
		return nil, nil
	}
	// Project experience is scoped to this project; system experience spans
	// all projects (provenance project_id remains on each observation).
	filterProject := projectID
	if scope == "system" {
		filterProject = ""
	}
	obs, err := exp.List(scope, "", "", filterProject)
	if err != nil {
		return nil, err
	}
	// Ensure scope label matches store role even if observations were written
	// under the same scope tag.
	for i := range obs {
		obs[i].Scope = scope
	}
	return obs, nil
}

func filterObs(all []Observation, endpointID, modelVersion, category string) []Observation {
	var out []Observation
	cat := strings.ToLower(strings.TrimSpace(category))
	for _, o := range all {
		if o.EndpointID != endpointID {
			continue
		}
		if modelVersion != "" && o.ModelVersion != modelVersion {
			continue
		}
		if modelVersion == "" && o.ModelVersion != "" && o.ModelVersion != "unknown" {
			continue
		}
		if cat != "" && o.Category != cat {
			continue
		}
		out = append(out, o)
	}
	return out
}

func containsFold(xs []string, v string) bool {
	for _, x := range xs {
		if strings.EqualFold(x, v) {
			return true
		}
	}
	return false
}

var errNoEndpoints = errors.New("no endpoints configured")
