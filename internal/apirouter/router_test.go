package apirouter

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func writeConfig(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

const twoEndpoints = `{
  "schema_version": 1,
  "endpoints": [
    {"id":"ep-free","provider":"p1","base_url":"http://127.0.0.1:1/v1","model":"same-model","billing":"FREE","capabilities":["code"],"context_window":32000},
    {"id":"ep-paid","provider":"p2","base_url":"http://127.0.0.1:2/v1","model":"same-model","billing":"PAID","capabilities":["code"],"context_window":32000,"cost_per_1k_in":1,"cost_per_1k_out":2}
  ]
}`

func TestConfigResolutionScopes(t *testing.T) {
	root := t.TempDir()
	sys := filepath.Join(t.TempDir(), "system-apis.json")
	t.Setenv("PRAXION_SYSTEM_APIS", sys)
	writeConfig(t, sys, twoEndpoints)

	// No project config -> system config
	res, err := ResolveConfig(root)
	if err != nil || res.Scope != "system" || len(res.Config.Endpoints) != 2 {
		t.Fatalf("expected system scope: %+v err=%v", res, err)
	}
	// Valid project config completely replaces system config (no merge)
	writeConfig(t, ProjectConfigPath(root), `{"schema_version":1,"endpoints":[{"id":"only-local","provider":"p","base_url":"http://localhost:9/v1","model":"m","billing":"FREE"}]}`)
	res, err = ResolveConfig(root)
	if err != nil || res.Scope != "project" || len(res.Config.Endpoints) != 1 || res.Config.Endpoints[0].ID != "only-local" {
		t.Fatalf("project config must replace system config: %+v err=%v", res, err)
	}
	// Invalid local config is an explicit error, never a silent fallback.
	writeConfig(t, ProjectConfigPath(root), `{"schema_version":1,"endpoints":[{"id":"bad","provider":"p","base_url":"http://x","model":"m","billing":"BOGUS"}]}`)
	if _, err := ResolveConfig(root); err == nil {
		t.Fatal("invalid project config must fail, not fall back to system")
	}
	// Schema version mismatch rejected.
	writeConfig(t, ProjectConfigPath(root), `{"schema_version":2,"endpoints":[]}`)
	if _, err := ResolveConfig(root); err == nil {
		t.Fatal("wrong schema_version must fail")
	}
}

func TestTwoEndpointsSameModelIndependentProfiles(t *testing.T) {
	exp := &Experience{Path: filepath.Join(t.TempDir(), "exp.db")}
	ok := true
	if _, err := exp.Record(Observation{Scope: "project", ProjectID: "p", ExecutionID: "e1", EndpointID: "ep-free", Model: "same-model", TaskSuccess: &ok, ObservedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	a, _ := exp.List("project", "ep-free", "", "")
	b, _ := exp.List("project", "ep-paid", "", "")
	if len(a) != 1 || len(b) != 0 {
		t.Fatalf("same model endpoints must keep separate profiles: free=%d paid=%d", len(a), len(b))
	}
	// Duplicate execution/endpoint in same scope not double counted.
	inserted, err := exp.Record(Observation{Scope: "project", ProjectID: "p", ExecutionID: "e1", EndpointID: "ep-free", Model: "same-model"})
	if err != nil || inserted {
		t.Fatalf("duplicate must be ignored: inserted=%v err=%v", inserted, err)
	}
}

func TestDualScopeIsolationAndMerge(t *testing.T) {
	proj := &Experience{Path: filepath.Join(t.TempDir(), "proj.db")}
	sys := &Experience{Path: filepath.Join(t.TempDir(), "sys.db")}
	ok := true
	if _, err := proj.Record(Observation{Scope: "project", ProjectID: "p1", ExecutionID: "e1", EndpointID: "a", TaskSuccess: &ok}); err != nil {
		t.Fatal(err)
	}
	if _, err := sys.Record(Observation{Scope: "system", ProjectID: "p2", ExecutionID: "e2", EndpointID: "a", TaskSuccess: &ok}); err != nil {
		t.Fatal(err)
	}
	po, _ := proj.List("project", "a", "", "")
	so, _ := sys.List("system", "a", "", "")
	if len(po) != 1 || len(so) != 1 {
		t.Fatalf("scopes must be independent: project=%d system=%d", len(po), len(so))
	}
	merged := MergeStats(po, so)
	if len(merged) != 2 {
		t.Fatalf("both experiences must be consulted without duplicate counting: %d", len(merged))
	}
	// Same execution in both scopes is counted once during routing merge.
	_, _ = proj.Record(Observation{Scope: "project", ProjectID: "p1", ExecutionID: "e9", EndpointID: "a", TaskSuccess: &ok})
	_, _ = sys.Record(Observation{Scope: "system", ProjectID: "p1", ExecutionID: "e9", EndpointID: "a", TaskSuccess: &ok})
	po, _ = proj.List("project", "a", "", "")
	so = []Observation{{ExecutionID: "e9", EndpointID: "a"}, {ExecutionID: "e10", EndpointID: "a"}}
	if got := len(MergeStats(po, so)); got != 3 {
		t.Fatalf("overlapping execution must merge once: got %d", got)
	}
}

func TestPaidRequiresAuthorizationAndFreeDoesNot(t *testing.T) {
	dir := t.TempDir()
	exp := &Experience{Path: filepath.Join(dir, "exp.db")}
	cfg, err := parseConfig([]byte(twoEndpoints))
	if err != nil {
		t.Fatal(err)
	}
	r, err := New(cfg, "project", exp, exp, exp)
	if err != nil {
		t.Fatal(err)
	}
	dec, sel, err := r.Select("p", TaskRequirement{TaskID: "t1", Capabilities: []string{"code"}, EstimateTokens: 1000})
	if err != nil {
		t.Fatal(err)
	}
	if !dec.Routed || sel == "" {
		t.Fatalf("free endpoint must be selectable without financial authorization: %+v", dec)
	}
	// Force paid only by excluding free.
	dec, sel, _ = r.Select("p", TaskRequirement{TaskID: "t1", Capabilities: []string{"code"}, EstimateTokens: 1000, Exclude: []string{"ep-free"}})
	if dec.Routed {
		t.Fatalf("paid endpoint must not be selected without authorization: %s %+v", sel, dec)
	}
	for _, c := range dec.Candidates {
		if c.EndpointID == "ep-paid" && c.RejectReason == "" {
			t.Fatalf("paid rejection must be explained: %+v", c)
		}
	}
	// Authorize with sufficient limits.
	if _, err := exp.AuthorizePaid(PaidAuthorization{ProjectID: "p", TaskID: "t1", EndpointID: "ep-paid", MaxCostUSD: 2, MaxTokens: 10000}); err != nil {
		t.Fatal(err)
	}
	dec, sel, _ = r.Select("p", TaskRequirement{TaskID: "t1", Capabilities: []string{"code"}, EstimateTokens: 1000, Exclude: []string{"ep-free"}})
	if !dec.Routed || sel != "ep-paid" {
		t.Fatalf("authorized paid endpoint must be selectable: %+v", dec)
	}
	// Exhausted budget denies selection.
	if err := exp.RecordAuthorizedUsage("p", "t1", "ep-paid", 2.0, 10); err != nil {
		t.Fatal(err)
	}
	dec, _, _ = r.Select("p", TaskRequirement{TaskID: "t1", Capabilities: []string{"code"}, EstimateTokens: 1000, Exclude: []string{"ep-free"}})
	if dec.Routed {
		t.Fatal("exhausted paid authorization must deny selection")
	}
	// Unauthorized paid: exhausted/unavailable paid must not be silently selected.
}

func TestSelectionPrefersVerifiedTaskPerformance(t *testing.T) {
	plain := &Experience{Path: filepath.Join(t.TempDir(), "plain.db")}
	fast := &Experience{Path: filepath.Join(t.TempDir(), "fast.db")}
	cfg, _ := parseConfig([]byte(`{"schema_version":1,"endpoints":[
		{"id":"ep-a","provider":"p","base_url":"http://127.0.0.1:1/v1","model":"m","billing":"FREE","capabilities":["code"]},
		{"id":"ep-b","provider":"p","base_url":"http://127.0.0.1:2/v1","model":"m","billing":"FREE","capabilities":["code"]}
	]}`))
	r, _ := New(cfg, "project", plain, fast, plain)
	ok := true
	// ep-a has one success; ep-b has many verified category successes.
	_, _ = plain.Record(Observation{Scope: "project", ProjectID: "p", ExecutionID: "a1", EndpointID: "ep-a", Category: "debugging", TaskSuccess: &ok, Quality: 0.5, QualityMethod: "manual"})
	for i := 0; i < 20; i++ {
		_, _ = fast.Record(Observation{Scope: "system", ProjectID: "other", ExecutionID: "b" + string(rune('a'+i)), EndpointID: "ep-b", Category: "debugging", TaskSuccess: &ok, Verified: &ok, Quality: 0.9, QualityMethod: "verified"})
	}
	dec, sel, _ := r.Select("p", TaskRequirement{TaskID: "t", Category: "debugging", Capabilities: []string{"code"}, EstimateTokens: 1000})
	if !dec.Routed || sel != "ep-b" {
		t.Fatalf("verified task-specific performance must win: selected=%s decision=%+v", sel, dec)
	}
	// Reproducible: same inputs same decision.
	dec2, sel2, _ := r.Select("p", TaskRequirement{TaskID: "t", Category: "debugging", Capabilities: []string{"code"}, EstimateTokens: 1000})
	if sel != sel2 || len(dec.Candidates) != len(dec2.Candidates) || dec.Reason != dec2.Reason {
		t.Fatalf("routing decision must be deterministic")
	}
}

func TestInsufficientSamplesConservativeAndMissingMetricsZero(t *testing.T) {
	exp := &Experience{Path: filepath.Join(t.TempDir(), "exp.db")}
	ok := true
	_, _ = exp.Record(Observation{Scope: "project", ProjectID: "p", ExecutionID: "e1", EndpointID: "a", TaskSuccess: &ok})
	obs, _ := exp.List("project", "a", "", "")
	st := Aggregate(obs)
	if st.Confidence >= 0.5 || st.Samples != 1 {
		t.Fatalf("one success must stay low confidence: %+v", st)
	}
	if st.LatencySamples != 0 || st.CostSamples != 0 {
		t.Fatalf("missing metrics must not be recorded as measured samples: %+v", st)
	}
	// Explicit zero latency is a reported measurement.
	_, _ = exp.Record(Observation{Scope: "project", ProjectID: "p", ExecutionID: "e2", EndpointID: "a", LatencyMS: 0, LatencyReported: true, CostUSD: 0, CostReported: true})
	obs, _ = exp.List("project", "a", "", "")
	st = Aggregate(obs)
	if st.LatencySamples != 1 || st.CostSamples != 1 {
		t.Fatalf("reported zero must remain distinguishable from missing: %+v", st)
	}
}

func TestModelVersionChangePreservesHistoricalAttribution(t *testing.T) {
	exp := &Experience{Path: filepath.Join(t.TempDir(), "exp.db")}
	ok := true
	_, _ = exp.Record(Observation{Scope: "project", ProjectID: "p", ExecutionID: "e1", EndpointID: "ep", Model: "m", ModelVersion: "v1", TaskSuccess: &ok})
	_, _ = exp.Record(Observation{Scope: "project", ProjectID: "p", ExecutionID: "e2", EndpointID: "ep", Model: "m", ModelVersion: "v2", TaskSuccess: &ok})
	obs, _ := exp.List("project", "ep", "", "")
	if len(obs) != 2 || obs[0].ModelVersion != "v1" || obs[1].ModelVersion != "v2" {
		t.Fatalf("versions must be preserved per observation: %+v", obs)
	}
}

func TestModelIdentityChangeDoesNotPolluteHistory(t *testing.T) {
	exp := &Experience{Path: filepath.Join(t.TempDir(), "exp.db")}
	ok, bad := true, false
	_, _ = exp.Record(Observation{Scope: "project", ProjectID: "p", ExecutionID: "e1", EndpointID: "ep", Model: "m", ModelVersion: "v1", TaskSuccess: &ok})
	_, _ = exp.Record(Observation{Scope: "project", ProjectID: "p", ExecutionID: "e2", EndpointID: "ep", Model: "m", ModelVersion: "v2", TaskSuccess: &bad})
	cfg, _ := parseConfig([]byte(`{"schema_version":1,"endpoints":[
		{"id":"ep","provider":"p","base_url":"http://127.0.0.1:1/v1","model":"m","model_version":"v2","billing":"FREE"}
	]}`))
	r, _ := New(cfg, "project", exp, nil, exp)
	dec, sel, err := r.Select("p", TaskRequirement{TaskID: "t"})
	if err != nil || !dec.Routed || sel != "ep" {
		t.Fatalf("select failed: %+v %v", dec, err)
	}
	if len(dec.Candidates) != 1 {
		t.Fatal("expected one candidate")
	}
	st := dec.Candidates[0].Stats
	if st.Samples != 1 || st.TaskFailures != 1 || st.TaskSuccesses != 0 {
		t.Fatalf("stats must be scoped to current model version v2 only: %+v", st)
	}
}

func TestPaidTokenLimitEnforced(t *testing.T) {
	dir := t.TempDir()
	exp := &Experience{Path: filepath.Join(dir, "exp.db")}
	cfg, err := parseConfig([]byte(twoEndpoints))
	if err != nil {
		t.Fatal(err)
	}
	r, err := New(cfg, "project", exp, exp, exp)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := exp.AuthorizePaid(PaidAuthorization{ProjectID: "p", TaskID: "t1", EndpointID: "ep-paid", MaxCostUSD: 2, MaxTokens: 1500}); err != nil {
		t.Fatal(err)
	}
	// Fits: 1000 estimated tokens < 1500
	dec, sel, _ := r.Select("p", TaskRequirement{TaskID: "t1", Capabilities: []string{"code"}, EstimateTokens: 1000, Exclude: []string{"ep-free"}})
	if !dec.Routed || sel != "ep-paid" {
		t.Fatalf("authorized paid endpoint within token limit must be selectable: %+v", dec)
	}
	// Exceeds token limit: 2000 > 1500
	dec, _, _ = r.Select("p", TaskRequirement{TaskID: "t1", Capabilities: []string{"code"}, EstimateTokens: 2000, Exclude: []string{"ep-free"}})
	if dec.Routed {
		t.Fatal("paid endpoint must not be selected when estimated tokens exceed authorization")
	}
}

func TestRecentDegradationDetectedAndPenalized(t *testing.T) {
	exp := &Experience{Path: filepath.Join(t.TempDir(), "exp.db")}
	base := time.Now().UTC().Add(-time.Hour)
	ok, bad := true, false
	// Historically strong: 10 successes, then recent 3 failures.
	for i := 0; i < 10; i++ {
		_, _ = exp.Record(Observation{Scope: "project", ProjectID: "p", ExecutionID: "old" + string(rune('a'+i)), EndpointID: "ep", TaskSuccess: &ok, ObservedAt: base.Add(time.Duration(i) * time.Minute)})
	}
	for i := 0; i < 6; i++ {
		_, _ = exp.Record(Observation{Scope: "project", ProjectID: "p", ExecutionID: "new" + string(rune('a'+i)), EndpointID: "ep", TaskSuccess: &bad, ObservedAt: base.Add(time.Duration(20+i) * time.Minute)})
	}
	obs, _ := exp.List("project", "ep", "", "")
	st := Aggregate(obs)
	// Recent window holds the latest 10 outcomes: 4 successes, 6 failures.
	if !st.Degraded || st.RecentSamples != 10 || st.RecentFailures != 6 {
		t.Fatalf("recent degradation not detected: %+v", st)
	}
	// Stable healthy endpoint gets higher score.
	okExp := &Experience{Path: filepath.Join(t.TempDir(), "ok.db")}
	for i := 0; i < 13; i++ {
		_, _ = okExp.Record(Observation{Scope: "project", ProjectID: "p", ExecutionID: "h" + string(rune('a'+i)), EndpointID: "ep-ok", TaskSuccess: &ok, ObservedAt: base.Add(time.Duration(i) * time.Minute)})
	}
	// Compare scores directly through Aggregate.
	okObs, _ := okExp.List("project", "ep-ok", "", "")
	stableStats := Aggregate(okObs)
	if st.LastObservedAt == nil {
		t.Fatal("last observed timestamp missing")
	}
	for _, o := range obs {
		if o.ObservedAt.After(*st.LastObservedAt) {
			t.Fatal("last observed timestamp must be the latest observation")
		}
	}
	if score(Candidate{Stats: st}, TaskRequirement{}) >= score(Candidate{Stats: stableStats}, TaskRequirement{}) {
		t.Fatalf("degraded endpoint must score lower: degraded=%v stable=%v", st, stableStats)
	}
}

func TestDecisionAuditTrailPersistentBoundedAndRedacted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "exp.db")
	exp := &Experience{Path: path}
	dec := Decision{Scope: "project", Selected: "ep-a", Routed: true, Reason: "selected ep-a",
		Candidates: []Candidate{{EndpointID: "ep-a", Eligible: true}, {EndpointID: "ep-b", Eligible: false, RejectReason: "paid endpoint requires authorization"}}}
	var ids sync.Map
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id, err := exp.RecordDecision("p1", "t1", dec)
			if err != nil {
				t.Errorf("record: %v", err)
				return
			}
			ids.Store(id, true)
		}(i)
	}
	wg.Wait()
	// Reopen to prove persistence across database reopen.
	reopened := &Experience{Path: path}
	all, err := reopened.ListDecisions("p1", "t1")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 16 {
		t.Fatalf("concurrent decisions overwritten/lost: %d", len(all))
	}
	seen := map[string]bool{}
	for _, d := range all {
		if seen[d.ID] {
			t.Fatalf("duplicate decision id %s", d.ID)
		}
		seen[d.ID] = true
		if d.Decision.Selected != "ep-a" || len(d.Decision.Candidates) != 2 || d.Decision.Candidates[1].RejectReason == "" {
			t.Fatalf("decision payload lost: %+v", d)
		}
		if d.TaskID != "t1" || d.ProjectID != "p1" || d.CreatedAt.IsZero() {
			t.Fatalf("identity/timestamp lost: %+v", d)
		}
	}
	// Deterministic ordering and task filter.
	limited, err := reopened.ListDecisionsLimited("p1", "t1", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(limited) != 5 || limited[0].ID != all[0].ID || limited[4].ID != all[4].ID {
		t.Fatalf("bounded order wrong: %d", len(limited))
	}
	other, err := reopened.ListDecisions("p1", "other-task")
	if err != nil {
		t.Fatal(err)
	}
	if len(other) != 0 {
		t.Fatalf("task filter leaked decisions: %d", len(other))
	}
	// Payload must not contain credentials or the raw prompt.
	raw, _ := json.Marshal(all)
	for _, forbidden := range []string{"api_key", "authorization_secret", "Bearer "} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("decision payload contains sensitive marker %q", forbidden)
		}
	}
	// Empty project id rejected (no unattributable audit records).
	if _, err := exp.RecordDecision("", "t", dec); err == nil {
		t.Fatal("decision without project id must be rejected")
	}
}

func TestReservationLifecycleAndIdempotency(t *testing.T) {
	exp := &Experience{Path: filepath.Join(t.TempDir(), "exp.db")}
	if _, err := exp.AuthorizePaid(PaidAuthorization{ProjectID: "p", TaskID: "t", EndpointID: "ep", MaxCostUSD: 1, MaxTokens: 1000}); err != nil {
		t.Fatal(err)
	}
	// Reserve: persisted NOT_DISPATCHED, estimate consumed exactly once.
	r, err := exp.ReserveAttempt("p", "t", "exec1", "ep", 0, 100, 100, 0.2)
	if err != nil {
		t.Fatal(err)
	}
	if r.State != ResNotDispatched || r.ReservedCostUSD != 0.2 || r.ReservedTokens != 200 {
		t.Fatalf("reservation fields wrong: %+v", r)
	}
	list, err := exp.ListReservations("p", "t")
	if err != nil || len(list) != 1 || list[0].ID != r.ID || list[0].State != ResNotDispatched {
		t.Fatalf("reservation not persisted: %+v err=%v", list, err)
	}
	auth, _ := exp.GetAuthorization("p", "t", "ep")
	if auth.EstimatedCostUSD < 0.199 || auth.EstimatedTokens != 200 || auth.UsedCostUSD != 0 {
		t.Fatalf("estimate not consumed once: %+v", auth)
	}
	// Mark dispatched.
	if err := exp.MarkReservationDispatched(r.ID); err != nil {
		t.Fatal(err)
	}
	if err := exp.MarkReservationDispatched(r.ID); err == nil {
		t.Fatal("double dispatch marker must fail")
	}
	// Finalize with reported usage: release estimate, add measured usage.
	if err := exp.FinalizeReservation(r.ID, FinalizeOutcome{Success: true, UsageReported: true, ReportedIn: 90, ReportedOut: 110, ReportedCostUSD: 0.25}); err != nil {
		t.Fatal(err)
	}
	auth, _ = exp.GetAuthorization("p", "t", "ep")
	if auth.EstimatedCostUSD > 1e-9 || auth.EstimatedTokens != 0 || auth.UsedCostUSD < 0.249 || auth.UsedTokens != 200 {
		t.Fatalf("reported reconciliation wrong: %+v", auth)
	}
	// Idempotent: a repeated finalize does not double-account.
	if err := exp.FinalizeReservation(r.ID, FinalizeOutcome{Success: true, UsageReported: true, ReportedIn: 90, ReportedOut: 110, ReportedCostUSD: 0.25}); err != nil {
		t.Fatal(err)
	}
	auth2, _ := exp.GetAuthorization("p", "t", "ep")
	if auth2.UsedCostUSD != auth.UsedCostUSD || auth2.UsedTokens != auth.UsedTokens {
		t.Fatalf("finalize was not idempotent: %+v vs %+v", auth, auth2)
	}
	list, _ = exp.ListReservations("p", "t")
	if list[0].State != ResSucceededReported || !list[0].UsageReported || list[0].ReconciledAt == nil {
		t.Fatalf("final reservation state wrong: %+v", list[0])
	}
}

func TestReservationUnknownUsageAndPreDispatchRelease(t *testing.T) {
	exp := &Experience{Path: filepath.Join(t.TempDir(), "exp.db")}
	if _, err := exp.AuthorizePaid(PaidAuthorization{ProjectID: "p", TaskID: "t", EndpointID: "ep", MaxCostUSD: 1, MaxTokens: 1000}); err != nil {
		t.Fatal(err)
	}
	// Unknown usage after dispatch: estimate remains consumed (not released).
	r1, err := exp.ReserveAttempt("p", "t", "exec1", "ep", 0, 100, 100, 0.4)
	if err != nil {
		t.Fatal(err)
	}
	_ = exp.MarkReservationDispatched(r1.ID)
	if err := exp.FinalizeReservation(r1.ID, FinalizeOutcome{Success: true, UsageReported: false}); err != nil {
		t.Fatal(err)
	}
	auth, _ := exp.GetAuthorization("p", "t", "ep")
	if auth.EstimatedCostUSD < 0.399 || auth.EstimatedTokens != 200 || auth.UsedTokens != 0 {
		t.Fatalf("unknown usage must retain conservative estimate: %+v", auth)
	}
	list, _ := exp.ListReservations("p", "t")
	if list[0].State != ResSucceededUnknown || list[0].UsageReported {
		t.Fatalf("state=%+v", list[0])
	}
	// Pre-dispatch failure: estimate fully released.
	r2, err := exp.ReserveAttempt("p", "t", "exec2", "ep", 1, 100, 100, 0.4)
	if err != nil {
		t.Fatal(err)
	}
	if err := exp.FinalizeReservation(r2.ID, FinalizeOutcome{PreDispatchError: true}); err != nil {
		t.Fatal(err)
	}
	auth2, _ := exp.GetAuthorization("p", "t", "ep")
	if auth2.EstimatedCostUSD < 0.399 || auth2.EstimatedTokens != 200 {
		t.Fatalf("pre-dispatch release wrong: %+v", auth2)
	}
	list, _ = exp.ListReservations("p", "t")
	if list[1].State != ResReconciled {
		t.Fatalf("pre-dispatch state=%s", list[1].State)
	}
}

func TestConcurrentReservationsCannotExceedAuthorization(t *testing.T) {
	exp := &Experience{Path: filepath.Join(t.TempDir(), "exp.db")}
	if _, err := exp.AuthorizePaid(PaidAuthorization{ProjectID: "p", TaskID: "t", EndpointID: "ep", MaxCostUSD: 0.5, MaxTokens: 1000}); err != nil {
		t.Fatal(err)
	}
	var ok int32
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := exp.ReserveAttempt("p", "t", "exec"+string(rune('a'+i)), "ep", i, 100, 100, 0.3); err == nil {
				atomic.AddInt32(&ok, 1)
			}
		}(i)
	}
	wg.Wait()
	if ok != 1 {
		t.Fatalf("only one reservation fits the authorized ceiling: got %d", ok)
	}
	auth, _ := exp.GetAuthorization("p", "t", "ep")
	if auth.EstimatedCostUSD > 0.5+1e-9 || auth.EstimatedTokens > 1000 {
		t.Fatalf("authorization exceeded by concurrent reservations: %+v", auth)
	}
}

func TestInterruptedReservationReconcilesConservative(t *testing.T) {
	exp := &Experience{Path: filepath.Join(t.TempDir(), "exp.db")}
	if _, err := exp.AuthorizePaid(PaidAuthorization{ProjectID: "p", TaskID: "t", EndpointID: "ep", MaxCostUSD: 1, MaxTokens: 1000}); err != nil {
		t.Fatal(err)
	}
	r, err := exp.ReserveAttempt("p", "t", "dead-exec", "ep", 0, 100, 100, 0.3)
	if err != nil {
		t.Fatal(err)
	}
	if err := exp.MarkReservationDispatched(r.ID); err != nil {
		t.Fatal(err)
	}
	ids, err := exp.ReconcileInterruptedReservations("p", map[string]bool{"dead-exec": true})
	if err != nil || len(ids) != 1 || ids[0] != r.ID {
		t.Fatalf("interrupted reservation not reconciled: %v err=%v", ids, err)
	}
	list, _ := exp.ListReservations("p", "t")
	if list[0].State != ResOutcomeUnknown {
		t.Fatalf("state=%s", list[0].State)
	}
	// Estimate stays consumed conservatively; further reservation denied.
	auth, _ := exp.GetAuthorization("p", "t", "ep")
	if auth.EstimatedCostUSD < 0.299 {
		t.Fatalf("interrupted reservation estimate released prematurely: %+v", auth)
	}
	if _, err := exp.ReserveAttempt("p", "t", "retry-exec", "ep", 1, 100, 100, 0.8); err == nil {
		t.Fatal("remaining ceiling must still be reduced")
	}
}

func TestConcurrentFinalizeAccountsExactlyOnce(t *testing.T) {
	exp := &Experience{Path: filepath.Join(t.TempDir(), "exp.db")}
	if _, err := exp.AuthorizePaid(PaidAuthorization{ProjectID: "p", TaskID: "t", EndpointID: "ep", MaxCostUSD: 5, MaxTokens: 10000}); err != nil {
		t.Fatal(err)
	}
	r, err := exp.ReserveAttempt("p", "t", "exec1", "ep", 0, 100, 100, 0.5)
	if err != nil {
		t.Fatal(err)
	}
	if err := exp.MarkReservationDispatched(r.ID); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = exp.FinalizeReservation(r.ID, FinalizeOutcome{
				Success: true, UsageReported: true, ReportedIn: 80, ReportedOut: 90, ReportedCostUSD: 0.4,
			})
		}()
	}
	wg.Wait()
	auth, _ := exp.GetAuthorization("p", "t", "ep")
	if auth.UsedCostUSD < 0.399 || auth.UsedCostUSD > 0.401 || auth.UsedTokens != 170 {
		t.Fatalf("concurrent finalize double-accounted: %+v", auth)
	}
	if auth.EstimatedCostUSD > 1e-9 || auth.EstimatedTokens != 0 {
		t.Fatalf("estimate must be released exactly once: %+v", auth)
	}
	res, _ := exp.ListReservations("p", "t")
	if len(res) != 1 || res[0].State != ResSucceededReported {
		t.Fatalf("reservation state=%+v", res)
	}
}

func TestAuthorizationChangeIsAuditedAndOverrunSurfaced(t *testing.T) {
	exp := &Experience{Path: filepath.Join(t.TempDir(), "exp.db")}
	a1, err := exp.AuthorizePaid(PaidAuthorization{ProjectID: "p", TaskID: "t", EndpointID: "ep", MaxCostUSD: 1, MaxTokens: 1000})
	if err != nil {
		t.Fatal(err)
	}
	a2, err := exp.AuthorizePaid(PaidAuthorization{ProjectID: "p", TaskID: "t", EndpointID: "ep", MaxCostUSD: 2, MaxTokens: 2000})
	if err != nil {
		t.Fatal(err)
	}
	if a1.ID != a2.ID || a2.MaxCostUSD != 2 {
		t.Fatalf("authorization update changed identity or limits: %+v %+v", a1, a2)
	}
	db, err := exp.open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT action, authorization_id, old_max_cost_usd, new_max_cost_usd FROM authorization_events WHERE project_id='p' ORDER BY created_at, id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var actions []string
	for rows.Next() {
		var action, authID string
		var oldC, newC float64
		if err := rows.Scan(&action, &authID, &oldC, &newC); err != nil {
			t.Fatal(err)
		}
		if authID != a1.ID {
			t.Fatalf("authorization event references wrong authorization id: %q want %q", authID, a1.ID)
		}
		actions = append(actions, action)
	}
	if len(actions) != 2 || actions[0] != "created" || actions[1] != "updated" {
		t.Fatalf("authorization changes not audited: %v", actions)
	}
	// Overrun surfaced: reported usage above limit triggers Overrun and blocks
	// further reservations.
	if err := exp.RecordAuthorizedUsage("p", "t", "ep", 5, 5000); err != nil {
		t.Fatal(err)
	}
	a, _ := exp.GetAuthorization("p", "t", "ep")
	if !a.Overrun() {
		t.Fatalf("overrun not surfaced: %+v", a)
	}
	if _, err := exp.ReserveAttempt("p", "t", "e", "ep", 0, 10, 10, 0.01); err == nil {
		t.Fatal("reservation must be refused while authorization is overrun")
	}
}

func TestListAuthorizationsDeterministic(t *testing.T) {
	exp := &Experience{Path: filepath.Join(t.TempDir(), "exp.db")}
	if _, err := exp.AuthorizePaid(PaidAuthorization{ProjectID: "p", TaskID: "t1", EndpointID: "b", MaxCostUSD: 1, MaxTokens: 100}); err != nil {
		t.Fatal(err)
	}
	if _, err := exp.AuthorizePaid(PaidAuthorization{ProjectID: "p", TaskID: "t1", EndpointID: "a", MaxCostUSD: 1, MaxTokens: 100}); err != nil {
		t.Fatal(err)
	}
	auths, err := exp.ListAuthorizations("p", "t1")
	if err != nil || len(auths) != 2 || auths[0].EndpointID != "a" || auths[1].EndpointID != "b" {
		t.Fatalf("authorizations not deterministic: %+v err=%v", auths, err)
	}
	if none, err := exp.ListAuthorizations("p", "missing"); err != nil || len(none) != 0 {
		t.Fatalf("unexpected: %+v err=%v", none, err)
	}
}

func TestInterruptedNotDispatchedReservationReleasesEstimate(t *testing.T) {
	exp := &Experience{Path: filepath.Join(t.TempDir(), "exp.db")}
	if _, err := exp.AuthorizePaid(PaidAuthorization{ProjectID: "p", TaskID: "t", EndpointID: "ep", MaxCostUSD: 1, MaxTokens: 1000}); err != nil {
		t.Fatal(err)
	}
	r, err := exp.ReserveAttempt("p", "t", "dead-no-dispatch", "ep", 0, 100, 100, 0.4)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := exp.ReconcileInterruptedReservations("p", map[string]bool{"dead-no-dispatch": true}); err != nil {
		t.Fatal(err)
	}
	list, _ := exp.ListReservations("p", "t")
	if list[0].State != ResReconciled {
		t.Fatalf("never-dispatched reservation must be released, state=%s", list[0].State)
	}
	auth, _ := exp.GetAuthorization("p", "t", "ep")
	if auth.EstimatedCostUSD > 1e-9 || auth.EstimatedTokens != 0 {
		t.Fatalf("estimate not released for never-dispatched reservation: %+v", auth)
	}
	_ = r
}

func TestConcurrentObservationsSameEndpointNotDropped(t *testing.T) {
	exp := &Experience{Path: filepath.Join(t.TempDir(), "exp.db")}
	at := time.Now().UTC()
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// Same ObservedAt, different execution ids, no explicit ID.
			if _, err := exp.Record(Observation{Scope: "project", ProjectID: "p",
				ExecutionID: "e" + string(rune('a'+i)), EndpointID: "ep", ObservedAt: at}); err != nil {
				t.Errorf("record: %v", err)
			}
		}(i)
	}
	wg.Wait()
	obs, err := exp.List("project", "ep", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(obs) != 20 {
		t.Fatalf("concurrent observations dropped: got %d want 20", len(obs))
	}
}
