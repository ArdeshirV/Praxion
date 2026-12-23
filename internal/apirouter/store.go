package apirouter

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const experienceSchema = `
CREATE TABLE IF NOT EXISTS observations (
    id TEXT PRIMARY KEY,
    scope TEXT NOT NULL,
    project_id TEXT NOT NULL,
    task_id TEXT NOT NULL DEFAULT '',
    execution_id TEXT NOT NULL,
    endpoint_id TEXT NOT NULL,
    provider TEXT NOT NULL DEFAULT '',
    model TEXT NOT NULL DEFAULT '',
    model_version TEXT NOT NULL DEFAULT '',
    category TEXT NOT NULL DEFAULT '',
    capability TEXT NOT NULL DEFAULT '',
    http_ok INTEGER NOT NULL DEFAULT 0,
    http_reported INTEGER NOT NULL DEFAULT 0,
    failure_kind TEXT NOT NULL DEFAULT '',
    task_success INTEGER,
    verified INTEGER,
    quality REAL NOT NULL DEFAULT 0,
    quality_method TEXT NOT NULL DEFAULT '',
    latency_ms INTEGER NOT NULL DEFAULT 0,
    latency_reported INTEGER NOT NULL DEFAULT 0,
    prompt_tokens INTEGER NOT NULL DEFAULT 0,
    completion_tokens INTEGER NOT NULL DEFAULT 0,
    cost_usd REAL NOT NULL DEFAULT 0,
    cost_reported INTEGER NOT NULL DEFAULT 0,
    evidence_id TEXT NOT NULL DEFAULT '',
    observed_at TEXT NOT NULL,
    UNIQUE(scope, execution_id, endpoint_id)
);
CREATE INDEX IF NOT EXISTS idx_obs_endpoint ON observations(endpoint_id, category);
CREATE INDEX IF NOT EXISTS idx_obs_scope_project ON observations(scope, project_id);
CREATE TABLE IF NOT EXISTS decisions (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL,
    task_id TEXT NOT NULL DEFAULT '',
    scope TEXT NOT NULL DEFAULT '',
    selected TEXT NOT NULL DEFAULT '',
    routed INTEGER NOT NULL DEFAULT 0,
    payload TEXT NOT NULL,
    created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS authorization_events (
    id TEXT PRIMARY KEY,
    authorization_id TEXT NOT NULL,
    project_id TEXT NOT NULL,
    task_id TEXT NOT NULL,
    endpoint_id TEXT NOT NULL,
    action TEXT NOT NULL,
    old_max_cost_usd REAL NOT NULL DEFAULT 0,
    new_max_cost_usd REAL NOT NULL DEFAULT 0,
    old_max_tokens INTEGER NOT NULL DEFAULT 0,
    new_max_tokens INTEGER NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS authorizations (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL,
    task_id TEXT NOT NULL,
    endpoint_id TEXT NOT NULL,
    max_cost_usd REAL NOT NULL,
    max_tokens INTEGER NOT NULL,
    used_cost_usd REAL NOT NULL DEFAULT 0,
    used_tokens INTEGER NOT NULL DEFAULT 0,
    estimated_cost_usd REAL NOT NULL DEFAULT 0,
    estimated_tokens INTEGER NOT NULL DEFAULT 0,
    unknown_usage_calls INTEGER NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL,
    UNIQUE(project_id, task_id, endpoint_id)
);
`

// Experience is one scoped SQLite performance-experience store.
type Experience struct{ Path string }

func (e Experience) open() (*sql.DB, error) {
	if err := os.MkdirAll(filepath.Dir(e.Path), 0o700); err != nil {
		return nil, err
	}
	dsn := "file:" + e.Path + "?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(experienceSchema); err != nil {
		db.Close()
		return nil, err
	}
	// Additive migration for databases created before estimated accounting.
	for _, stmt := range []string{
		`ALTER TABLE authorizations ADD COLUMN estimated_cost_usd REAL NOT NULL DEFAULT 0`,
		`ALTER TABLE authorizations ADD COLUMN estimated_tokens INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE authorizations ADD COLUMN unknown_usage_calls INTEGER NOT NULL DEFAULT 0`,
	} {
		_, _ = db.Exec(stmt) // duplicate-column errors are expected on current schema
	}
	_ = os.Chmod(e.Path, 0o600)
	return db, nil
}

// Observation is one endpoint execution observation. Pointer fields preserve
// the difference between an unknown/unreported value and a measured zero.
type Observation struct {
	ID               string    `json:"id"`
	Scope            string    `json:"scope"` // "system" or "project"
	ProjectID        string    `json:"project_id"`
	TaskID           string    `json:"task_id,omitempty"`
	ExecutionID      string    `json:"execution_id"`
	EndpointID       string    `json:"endpoint_id"`
	Provider         string    `json:"provider"`
	Model            string    `json:"model"`
	ModelVersion     string    `json:"model_version,omitempty"`
	Category         string    `json:"category,omitempty"`
	Capability       string    `json:"capability,omitempty"`
	HTTPOK           bool      `json:"http_ok"`
	HTTPReported     bool      `json:"http_reported"`
	FailureKind      string    `json:"failure_kind,omitempty"`
	TaskSuccess      *bool     `json:"task_success,omitempty"`
	Verified         *bool     `json:"verified,omitempty"`
	Quality          float64   `json:"quality"`
	QualityMethod    string    `json:"quality_method,omitempty"`
	LatencyMS        int64     `json:"latency_ms"`
	LatencyReported  bool      `json:"latency_reported"`
	PromptTokens     int       `json:"prompt_tokens"`
	CompletionTokens int       `json:"completion_tokens"`
	CostUSD          float64   `json:"cost_usd"`
	CostReported     bool      `json:"cost_reported"`
	EvidenceID       string    `json:"evidence_id,omitempty"`
	ObservedAt       time.Time `json:"observed_at"`
}

func boolPtr(b bool) *bool { return &b }
func boolInt(p *bool) any {
	if p == nil {
		return nil
	}
	if *p {
		return 1
	}
	return 0
}

// Record inserts one observation. A repeated (scope, execution_id, endpoint_id)
// is ignored so the same execution is never counted twice in the same scope.
func (e Experience) Record(o Observation) (bool, error) {
	if o.Scope != "system" && o.Scope != "project" {
		return false, fmt.Errorf("invalid experience scope %q", o.Scope)
	}
	if o.ExecutionID == "" || o.EndpointID == "" {
		return false, errors.New("observation requires execution_id and endpoint_id")
	}
	if o.ObservedAt.IsZero() {
		o.ObservedAt = time.Now().UTC()
	}
	if o.ID == "" {
		// Random ID: concurrent observations for the same endpoint can share a
		// timestamp; a time-derived ID would make INSERT OR IGNORE silently
		// drop one of them.
		o.ID = newID("obs")
	}
	db, err := e.open()
	if err != nil {
		return false, err
	}
	defer db.Close()
	var res sql.Result
	for attempt := 0; attempt < 20; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(5+attempt*5) * time.Millisecond)
		}
		res, err = db.Exec(`INSERT OR IGNORE INTO observations
			(id,scope,project_id,task_id,execution_id,endpoint_id,provider,model,model_version,category,capability,
			 http_ok,http_reported,failure_kind,task_success,verified,quality,quality_method,
			 latency_ms,latency_reported,prompt_tokens,completion_tokens,cost_usd,cost_reported,evidence_id,observed_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			o.ID, o.Scope, o.ProjectID, o.TaskID, o.ExecutionID, o.EndpointID, o.Provider, o.Model, o.ModelVersion,
			strings.ToLower(strings.TrimSpace(o.Category)), o.Capability,
			boolToInt(o.HTTPOK), boolToInt(o.HTTPReported), o.FailureKind, boolInt(o.TaskSuccess), boolInt(o.Verified),
			o.Quality, o.QualityMethod, o.LatencyMS, boolToInt(o.LatencyReported), o.PromptTokens, o.CompletionTokens,
			o.CostUSD, boolToInt(o.CostReported), o.EvidenceID, o.ObservedAt.UTC().Format(time.RFC3339Nano))
		if err == nil || !isBusy(err) {
			break
		}
	}
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// UpdateTaskOutcome attaches verified task outcome/quality to an existing
// observation without creating a second sample for the same execution.
func (e Experience) UpdateTaskOutcome(scope, executionID, endpointID string, success, verified bool, quality float64, method string) error {
	db, err := e.open()
	if err != nil {
		return err
	}
	defer db.Close()
	q := `UPDATE observations SET task_success=?, verified=?, quality=?, quality_method=? WHERE execution_id=?`
	args := []any{boolToInt(success), boolToInt(verified), quality, method, executionID}
	if scope != "" {
		q += " AND scope=?"
		args = append(args, scope)
	}
	if endpointID != "" {
		q += " AND endpoint_id=?"
		args = append(args, endpointID)
	}
	_, err = db.Exec(q, args...)
	return err
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// List filters observations deterministically.
func (e Experience) List(scope, endpointID, category, projectID string) ([]Observation, error) {
	db, err := e.open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	q := "SELECT id,scope,project_id,task_id,execution_id,endpoint_id,provider,model,model_version,category,capability,http_ok,http_reported,failure_kind,task_success,verified,quality,quality_method,latency_ms,latency_reported,prompt_tokens,completion_tokens,cost_usd,cost_reported,evidence_id,observed_at FROM observations WHERE 1=1"
	var args []any
	if scope != "" {
		q += " AND scope=?"
		args = append(args, scope)
	}
	if endpointID != "" {
		q += " AND endpoint_id=?"
		args = append(args, endpointID)
	}
	if category != "" {
		q += " AND category=?"
		args = append(args, strings.ToLower(strings.TrimSpace(category)))
	}
	if projectID != "" {
		q += " AND project_id=?"
		args = append(args, projectID)
	}
	q += " ORDER BY observed_at, id"
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Observation
	for rows.Next() {
		var o Observation
		var httpOK, httpRep, latencyRep, costRep int
		var ts, ver sql.NullInt64
		var at string
		if err := rows.Scan(&o.ID, &o.Scope, &o.ProjectID, &o.TaskID, &o.ExecutionID, &o.EndpointID,
			&o.Provider, &o.Model, &o.ModelVersion, &o.Category, &o.Capability, &httpOK, &httpRep, &o.FailureKind,
			&ts, &ver, &o.Quality, &o.QualityMethod, &o.LatencyMS, &latencyRep, &o.PromptTokens, &o.CompletionTokens,
			&o.CostUSD, &costRep, &o.EvidenceID, &at); err != nil {
			return nil, err
		}
		o.HTTPOK, o.HTTPReported = httpOK == 1, httpRep == 1
		o.LatencyReported, o.CostReported = latencyRep == 1, costRep == 1
		if ts.Valid {
			b := ts.Int64 == 1
			o.TaskSuccess = &b
		}
		if ver.Valid {
			b := ver.Int64 == 1
			o.Verified = &b
		}
		o.ObservedAt, _ = time.Parse(time.RFC3339Nano, at)
		out = append(out, o)
	}
	return out, rows.Err()
}

// Stats is a confidence-aware aggregate. All measured counters are counts, not
// guesses; missing values are tracked by the Reported flags in observations.
type Stats struct {
	EndpointID          string     `json:"endpoint_id"`
	Samples             int        `json:"samples"`
	AvailabilityOK      int        `json:"availability_ok"`
	AvailabilityFail    int        `json:"availability_fail"`
	TaskSuccesses       int        `json:"task_successes"`
	TaskFailures        int        `json:"task_failures"`
	TaskUnknown         int        `json:"task_unknown"`
	VerifiedSamples     int        `json:"verified_samples"`
	AvgQuality          float64    `json:"avg_quality"`
	QualitySamples      int        `json:"quality_samples"`
	AvgLatencyMS        float64    `json:"avg_latency_ms"`
	LatencySamples      int        `json:"latency_samples"`
	CostSamples         int        `json:"cost_samples"`
	TotalCostUSD        float64    `json:"total_cost_usd"`
	LastObservedAt      *time.Time `json:"last_observed_at,omitempty"`
	SuccessRateEstimate float64    `json:"success_rate_estimate"`
	Confidence          float64    `json:"confidence"`
	WilsonLowerBound    float64    `json:"wilson_lower_bound"`
	RecentSamples       int        `json:"recent_samples"`
	RecentSuccesses     int        `json:"recent_successes"`
	RecentFailures      int        `json:"recent_failures"`
	RecentSuccessRate   float64    `json:"recent_success_rate"`
	Degraded            bool       `json:"degraded"`
}

// Aggregate computes stats for one endpoint (optionally one category and
// project) from observations. Confidence is tied to sample count.
func Aggregate(obs []Observation) Stats {
	st := Stats{}
	for _, o := range obs {
		st.Samples++
		if o.HTTPOK {
			st.AvailabilityOK++
		} else {
			st.AvailabilityFail++
		}
		if o.TaskSuccess != nil {
			if *o.TaskSuccess {
				st.TaskSuccesses++
			} else {
				st.TaskFailures++
			}
		} else {
			st.TaskUnknown++
		}
		if o.Verified != nil && *o.Verified {
			st.VerifiedSamples++
		}
		if o.QualityMethod != "" && o.Quality > 0 {
			st.AvgQuality += o.Quality
			st.QualitySamples++
		}
		if o.LatencyReported {
			st.AvgLatencyMS += float64(o.LatencyMS)
			st.LatencySamples++
		}
		if o.CostReported {
			st.TotalCostUSD += o.CostUSD
			st.CostSamples++
		}
		if st.LastObservedAt == nil || o.ObservedAt.After(*st.LastObservedAt) {
			t := o.ObservedAt
			st.LastObservedAt = &t
		}
	}
	if st.QualitySamples > 0 {
		st.AvgQuality /= float64(st.QualitySamples)
	}
	if st.LatencySamples > 0 {
		st.AvgLatencyMS /= float64(st.LatencySamples)
	}
	known := st.TaskSuccesses + st.TaskFailures
	if known > 0 {
		st.SuccessRateEstimate = float64(st.TaskSuccesses) / float64(known)
		st.WilsonLowerBound = wilsonLower(st.TaskSuccesses, known, 1.96)
	}
	// Confidence grows with sample count; 0 at 0 samples, approaching 1.
	st.Confidence = float64(known) / float64(known+5)

	// Recent window: the latest outcomes among observations that carry a
	// task outcome, ordered by observation time. Old high scores must not
	// permanently mask recent degradation.
	sorted := append([]Observation(nil), obs...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if !sorted[i].ObservedAt.Equal(sorted[j].ObservedAt) {
			return sorted[i].ObservedAt.Before(sorted[j].ObservedAt)
		}
		return sorted[i].ID < sorted[j].ID
	})
	var recent []bool
	for _, o := range sorted {
		if o.TaskSuccess != nil {
			recent = append(recent, *o.TaskSuccess)
		}
	}
	const recentWindow = 10
	if len(recent) > recentWindow {
		recent = recent[len(recent)-recentWindow:]
	}
	st.RecentSamples = len(recent)
	for _, ok := range recent {
		if ok {
			st.RecentSuccesses++
		} else {
			st.RecentFailures++
		}
	}
	if st.RecentSamples > 0 {
		st.RecentSuccessRate = float64(st.RecentSuccesses) / float64(st.RecentSamples)
	}
	if st.RecentSamples >= 3 && st.SuccessRateEstimate-st.RecentSuccessRate >= 0.2 {
		st.Degraded = true
	}
	return st
}

func wilsonLower(successes, n int, z float64) float64 {
	if n == 0 {
		return 0
	}
	p := float64(successes) / float64(n)
	zn := z * z
	denom := 1 + zn/float64(n)
	centre := p + zn/(2*float64(n))
	margin := z * math.Sqrt((p*(1-p)+zn/(4*float64(n)))/float64(n))
	v := (centre - margin) / denom
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// PaidAuthorization is the explicit financial authorization for one paid
// endpoint used by one task.
type PaidAuthorization struct {
	ID          string  `json:"id"`
	ProjectID   string  `json:"project_id"`
	TaskID      string  `json:"task_id"`
	EndpointID  string  `json:"endpoint_id"`
	MaxCostUSD  float64 `json:"max_cost_usd"`
	MaxTokens   int     `json:"max_tokens"`
	UsedCostUSD float64 `json:"used_cost_usd"`
	UsedTokens  int     `json:"used_tokens"`
	// EstimatedCostUSD/EstimatedTokens record reservations for paid calls whose
	// provider did not report usage. Limit enforcement counts used+estimated
	// so unreported calls cannot silently bypass the authorized ceiling.
	EstimatedCostUSD  float64   `json:"estimated_cost_usd"`
	EstimatedTokens   int       `json:"estimated_tokens"`
	UnknownUsageCalls int       `json:"unknown_usage_calls"`
	CreatedAt         time.Time `json:"created_at"`
}

func (e Experience) AuthorizePaid(a PaidAuthorization) (PaidAuthorization, error) {
	if a.ProjectID == "" || a.TaskID == "" || a.EndpointID == "" {
		return PaidAuthorization{}, errors.New("authorization requires project, task and endpoint")
	}
	if a.MaxCostUSD <= 0 || a.MaxTokens <= 0 {
		return PaidAuthorization{}, errors.New("authorization requires positive max_cost_usd and max_tokens")
	}
	if a.ID == "" {
		a.ID = fmt.Sprintf("auth_%d_%s", time.Now().UTC().UnixNano(), a.EndpointID)
	}
	if a.CreatedAt.IsZero() {
		a.CreatedAt = time.Now().UTC()
	}
	db, err := e.open()
	if err != nil {
		return PaidAuthorization{}, err
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return PaidAuthorization{}, err
	}
	defer tx.Rollback()
	var oldTokens int
	var oldCostUSD float64
	var existingID string
	err = tx.QueryRow(`SELECT id, max_cost_usd, max_tokens FROM authorizations WHERE project_id=? AND task_id=? AND endpoint_id=?`,
		a.ProjectID, a.TaskID, a.EndpointID).Scan(&existingID, &oldCostUSD, &oldTokens)
	action := "created"
	authID := a.ID
	if err == nil {
		action = "updated"
		authID = existingID
	} else if !errors.Is(err, sql.ErrNoRows) {
		return PaidAuthorization{}, err
	}
	if _, err = tx.Exec(`INSERT INTO authorizations(id,project_id,task_id,endpoint_id,max_cost_usd,max_tokens,used_cost_usd,used_tokens,created_at)
		VALUES (?,?,?,?,?,?,0,0,?)
		ON CONFLICT(project_id,task_id,endpoint_id) DO UPDATE SET max_cost_usd=excluded.max_cost_usd, max_tokens=excluded.max_tokens`,
		a.ID, a.ProjectID, a.TaskID, a.EndpointID, a.MaxCostUSD, a.MaxTokens, a.CreatedAt.UTC().Format(time.RFC3339Nano)); err != nil {
		return PaidAuthorization{}, err
	}
	if _, err = tx.Exec(`INSERT INTO authorization_events
		(id,authorization_id,project_id,task_id,endpoint_id,action,old_max_cost_usd,new_max_cost_usd,old_max_tokens,new_max_tokens,created_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		newID("authev"), authID, a.ProjectID, a.TaskID, a.EndpointID, action,
		oldCostUSD, a.MaxCostUSD, oldTokens, a.MaxTokens, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return PaidAuthorization{}, err
	}
	if err := tx.Commit(); err != nil {
		return PaidAuthorization{}, err
	}
	return e.GetAuthorization(a.ProjectID, a.TaskID, a.EndpointID)
}

func (e Experience) GetAuthorization(projectID, taskID, endpointID string) (PaidAuthorization, error) {
	db, err := e.open()
	if err != nil {
		return PaidAuthorization{}, err
	}
	defer db.Close()
	var a PaidAuthorization
	var at string
	err = db.QueryRow(`SELECT id,project_id,task_id,endpoint_id,max_cost_usd,max_tokens,used_cost_usd,used_tokens,estimated_cost_usd,estimated_tokens,unknown_usage_calls,created_at
		FROM authorizations WHERE project_id=? AND task_id=? AND endpoint_id=?`, projectID, taskID, endpointID).
		Scan(&a.ID, &a.ProjectID, &a.TaskID, &a.EndpointID, &a.MaxCostUSD, &a.MaxTokens, &a.UsedCostUSD, &a.UsedTokens,
			&a.EstimatedCostUSD, &a.EstimatedTokens, &a.UnknownUsageCalls, &at)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return PaidAuthorization{}, fmt.Errorf("no paid authorization for task %s endpoint %s", taskID, endpointID)
		}
		return PaidAuthorization{}, err
	}
	a.CreatedAt, _ = time.Parse(time.RFC3339Nano, at)
	return a, nil
}

// ConsumedCost returns reported usage plus estimated reservations for calls
// whose provider usage was unknown.
func (a PaidAuthorization) ConsumedCost() float64 {
	return a.UsedCostUSD + a.EstimatedCostUSD
}

// ConsumedTokens returns reported plus estimated token consumption.
func (a PaidAuthorization) ConsumedTokens() int {
	return a.UsedTokens + a.EstimatedTokens
}

// Overrun reports whether reported/estimated consumption exceeded the
// authorized limits. Overruns are surfaced, never hidden.
func (a PaidAuthorization) Overrun() bool {
	return a.ConsumedCost() > a.MaxCostUSD+1e-9 || a.ConsumedTokens() > a.MaxTokens
}

// RemainingCost is the cost still within the authorized ceiling.
func (a PaidAuthorization) RemainingCost() float64 {
	v := a.MaxCostUSD - a.ConsumedCost()
	if v < 0 {
		return 0
	}
	return v
}

// RemainingTokens is the token budget still within the authorized ceiling.
func (a PaidAuthorization) RemainingTokens() int {
	v := a.MaxTokens - a.ConsumedTokens()
	if v < 0 {
		return 0
	}
	return v
}

// ListAuthorizations returns paid authorizations for a project (and optional
// task), ordered deterministically by endpoint id.
func (e Experience) ListAuthorizations(projectID, taskID string) ([]PaidAuthorization, error) {
	db, err := e.open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	q := `SELECT id,project_id,task_id,endpoint_id,max_cost_usd,max_tokens,used_cost_usd,used_tokens,estimated_cost_usd,estimated_tokens,unknown_usage_calls,created_at
		FROM authorizations WHERE 1=1`
	var args []any
	if projectID != "" {
		q += " AND project_id=?"
		args = append(args, projectID)
	}
	if taskID != "" {
		q += " AND task_id=?"
		args = append(args, taskID)
	}
	q += " ORDER BY endpoint_id, id"
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PaidAuthorization
	for rows.Next() {
		var a PaidAuthorization
		var at string
		if err := rows.Scan(&a.ID, &a.ProjectID, &a.TaskID, &a.EndpointID, &a.MaxCostUSD, &a.MaxTokens,
			&a.UsedCostUSD, &a.UsedTokens, &a.EstimatedCostUSD, &a.EstimatedTokens, &a.UnknownUsageCalls, &at); err != nil {
			return nil, err
		}
		a.CreatedAt, _ = time.Parse(time.RFC3339Nano, at)
		out = append(out, a)
	}
	return out, rows.Err()
}

// RecordAuthorizedUsage adds actual usage against an authorization. Exceeding
// the authorized limits is reported (never hidden), but the executed call is
// still accounted for.
func (e Experience) RecordAuthorizedUsage(projectID, taskID, endpointID string, cost float64, tokens int) error {
	db, err := e.open()
	if err != nil {
		return err
	}
	defer db.Close()
	res, err := db.Exec(`UPDATE authorizations SET used_cost_usd=used_cost_usd+?, used_tokens=used_tokens+?
		WHERE project_id=? AND task_id=? AND endpoint_id=?`, cost, tokens, projectID, taskID, endpointID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("no paid authorization for task %s endpoint %s", taskID, endpointID)
	}
	return nil
}

// SystemExperiencePath returns the system-wide experience database path.
func SystemExperiencePath() (string, error) {
	if v := os.Getenv("PRAXION_SYSTEM_EXPERIENCE"); v != "" {
		return v, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "praxion", "experience.db"), nil
}

// ProjectExperiencePath returns the project-local experience database path.
func ProjectExperiencePath(workspaceRoot string) string {
	return filepath.Join(workspaceRoot, ".praxion", "experience", "experience.db")
}

// Dump is a JSON-auditable snapshot of a store.
func (e Experience) Dump() ([]byte, error) {
	obs, err := e.List("", "", "", "")
	if err != nil {
		return nil, err
	}
	return json.MarshalIndent(map[string]any{"path": e.Path, "observations": obs}, "", "  ")
}

// RoutingDecision is one persisted, explainable routing decision.
type RoutingDecision struct {
	ID        string    `json:"id"`
	ProjectID string    `json:"project_id"`
	TaskID    string    `json:"task_id,omitempty"`
	Decision  Decision  `json:"decision"`
	CreatedAt time.Time `json:"created_at"`
}

// RecordDecision persists a routing decision for auditability. IDs are random
// so concurrent writers cannot collide or overwrite another decision; the
// decision is append-only (no ON CONFLICT replacement).
func (e Experience) RecordDecision(projectID, taskID string, dec Decision) (string, error) {
	if projectID == "" {
		return "", errors.New("routing decision requires project_id")
	}
	b, err := json.Marshal(dec)
	if err != nil {
		return "", err
	}
	now := time.Now().UTC()
	id := newID("dec")
	db, err := e.open()
	if err != nil {
		return "", err
	}
	defer db.Close()
	_, err = db.Exec(`INSERT INTO decisions(id,project_id,task_id,scope,selected,routed,payload,created_at) VALUES (?,?,?,?,?,?,?,?)`,
		id, projectID, taskID, dec.Scope, dec.Selected, boolToInt(dec.Routed), string(b), now.Format(time.RFC3339Nano))
	if err != nil {
		return "", err
	}
	return id, nil
}

func isBusy(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "locked") || strings.Contains(s, "busy")
}

func newID(prefix string) string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Fallback: time + counter still unique enough for append-only logs.
		return fmt.Sprintf("%s_%d", prefix, time.Now().UTC().UnixNano())
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}

// ListDecisions returns decisions in chronological order, optionally filtered
// by project and/or task. It is bounded by DecisionsDefaultLimit.
func (e Experience) ListDecisions(projectID, taskID string) ([]RoutingDecision, error) {
	return e.ListDecisionsLimited(projectID, taskID, DecisionsDefaultLimit)
}

const (
	DecisionsDefaultLimit = 1000
	DecisionsMaxLimit     = 5000
)

// ListDecisionsLimited returns at most limit decisions (oldest first). A
// non-positive limit uses the default bound; values above the maximum are
// clamped. The payload contains only candidate IDs, scores, reasons, stats
// and routing scope — never credentials, prompts or endpoint secrets.
func (e Experience) ListDecisionsLimited(projectID, taskID string, limit int) ([]RoutingDecision, error) {
	if limit <= 0 {
		limit = DecisionsDefaultLimit
	}
	if limit > DecisionsMaxLimit {
		limit = DecisionsMaxLimit
	}
	db, err := e.open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	q := `SELECT id,project_id,task_id,payload,created_at FROM decisions WHERE 1=1`
	var args []any
	if projectID != "" {
		q += " AND project_id=?"
		args = append(args, projectID)
	}
	if taskID != "" {
		q += " AND task_id=?"
		args = append(args, taskID)
	}
	q += " ORDER BY created_at, id LIMIT ?"
	args = append(args, limit)
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RoutingDecision
	for rows.Next() {
		var d RoutingDecision
		var payload, at string
		if err := rows.Scan(&d.ID, &d.ProjectID, &d.TaskID, &payload, &at); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(payload), &d.Decision); err != nil {
			return nil, err
		}
		d.CreatedAt, _ = time.Parse(time.RFC3339Nano, at)
		out = append(out, d)
	}
	return out, rows.Err()
}

// RecordEstimatedUsage accounts for a paid call whose provider did not report
// usage, or which failed after dispatch (cost unknown). Estimates are kept
// separate from reported usage (never presented as measured) but count
// against remaining authorization so retries/failovers cannot bypass limits.
func (e Experience) RecordEstimatedUsage(projectID, taskID, endpointID string, estCost float64, estTokens int) error {
	db, err := e.open()
	if err != nil {
		return err
	}
	defer db.Close()
	res, err := db.Exec(`UPDATE authorizations SET
		estimated_cost_usd=estimated_cost_usd+?, estimated_tokens=estimated_tokens+?, unknown_usage_calls=unknown_usage_calls+1
		WHERE project_id=? AND task_id=? AND endpoint_id=?`, estCost, estTokens, projectID, taskID, endpointID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("no paid authorization for task %s endpoint %s", taskID, endpointID)
	}
	return nil
}
