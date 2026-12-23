package apirouter

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Reservation lifecycle states.
const (
	ResNotDispatched     = "NOT_DISPATCHED"
	ResDispatched        = "DISPATCHED"
	ResOutcomeUnknown    = "OUTCOME_UNKNOWN"
	ResSucceededReported = "SUCCEEDED_USAGE_REPORTED"
	ResSucceededUnknown  = "SUCCEEDED_USAGE_UNKNOWN"
	ResFailedReported    = "FAILED_USAGE_REPORTED"
	ResFailedUnknown     = "FAILED_USAGE_UNKNOWN"
	ResReconciled        = "RECONCILED"
)

const reservationSchema = `
CREATE TABLE IF NOT EXISTS reservations (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL,
    task_id TEXT NOT NULL,
    execution_id TEXT NOT NULL DEFAULT '',
    authorization_id TEXT NOT NULL,
    endpoint_id TEXT NOT NULL,
    attempt INTEGER NOT NULL DEFAULT 0,
    request_id TEXT NOT NULL DEFAULT '',
    model TEXT NOT NULL DEFAULT '',
    billing_provider TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL,
    est_input_tokens INTEGER NOT NULL DEFAULT 0,
    est_output_tokens INTEGER NOT NULL DEFAULT 0,
    est_total_tokens INTEGER NOT NULL DEFAULT 0,
    est_cost_usd REAL NOT NULL DEFAULT 0,
    reserved_cost_usd REAL NOT NULL DEFAULT 0,
    reserved_tokens INTEGER NOT NULL DEFAULT 0,
    reported_input_tokens INTEGER NOT NULL DEFAULT 0,
    reported_output_tokens INTEGER NOT NULL DEFAULT 0,
    reported_cost_usd REAL NOT NULL DEFAULT 0,
    usage_reported INTEGER NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL,
    dispatched_at TEXT,
    completed_at TEXT,
    reconciled_at TEXT,
    note TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_res_task ON reservations(project_id, task_id);
CREATE INDEX IF NOT EXISTS idx_res_exec ON reservations(execution_id);
`

// Reservation is the durable record of one paid dispatch attempt. Its estimate
// is consumed from the authorization before dispatch and reconciled exactly
// once when the outcome is known.
type Reservation struct {
	ID                string     `json:"id"`
	ProjectID         string     `json:"project_id"`
	TaskID            string     `json:"task_id"`
	ExecutionID       string     `json:"execution_id"`
	AuthorizationID   string     `json:"authorization_id"`
	EndpointID        string     `json:"endpoint_id"`
	Attempt           int        `json:"attempt"`
	RequestID         string     `json:"request_id,omitempty"`
	Model             string     `json:"model,omitempty"`
	BillingProvider   string     `json:"billing_provider,omitempty"`
	State             string     `json:"state"`
	EstInputTokens    int        `json:"est_input_tokens"`
	EstOutputTokens   int        `json:"est_output_tokens"`
	EstTotalTokens    int        `json:"est_total_tokens"`
	EstCostUSD        float64    `json:"est_cost_usd"`
	ReservedCostUSD   float64    `json:"reserved_cost_usd"`
	ReservedTokens    int        `json:"reserved_tokens"`
	ReportedInTokens  int        `json:"reported_input_tokens"`
	ReportedOutTokens int        `json:"reported_output_tokens"`
	ReportedCostUSD   float64    `json:"reported_cost_usd"`
	UsageReported     bool       `json:"usage_reported"`
	CreatedAt         time.Time  `json:"created_at"`
	DispatchedAt      *time.Time `json:"dispatched_at,omitempty"`
	CompletedAt       *time.Time `json:"completed_at,omitempty"`
	ReconciledAt      *time.Time `json:"reconciled_at,omitempty"`
	Note              string     `json:"note,omitempty"`
}

func ensureReservationSchema(db *sql.DB) error {
	if _, err := db.Exec(reservationSchema); err != nil {
		return err
	}
	for _, stmt := range []string{
		`ALTER TABLE reservations ADD COLUMN request_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE reservations ADD COLUMN model TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE reservations ADD COLUMN billing_provider TEXT NOT NULL DEFAULT ''`,
	} {
		_, _ = db.Exec(stmt)
	}
	return nil
}

func parseMaybeTime(s sql.NullString) *time.Time {
	if !s.Valid || s.String == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, s.String)
	if err != nil {
		return nil
	}
	return &t
}

// ReserveAttempt atomically validates authorization limits against
// used + estimated (including outstanding reservations), inserts a
// NOT_DISPATCHED reservation, and adds the estimate to the authorization's
// estimated consumption. If persistence fails nothing is reserved and the
// caller must not dispatch.
func (e Experience) ReserveAttempt(projectID, taskID, executionID, endpointID string, attempt int, estIn, estOut int, estCost float64) (Reservation, error) {
	if projectID == "" || taskID == "" || endpointID == "" {
		return Reservation{}, errors.New("reservation requires project, task and endpoint")
	}
	if estCost < 0 || estIn < 0 || estOut < 0 {
		return Reservation{}, errors.New("reservation estimate must not be negative")
	}
	totalTokens := estIn + estOut
	db, err := e.open()
	if err != nil {
		return Reservation{}, err
	}
	defer db.Close()
	if err := ensureReservationSchema(db); err != nil {
		return Reservation{}, err
	}
	tx, err := db.Begin()
	if err != nil {
		return Reservation{}, err
	}
	defer tx.Rollback()
	var authID string
	var maxCost, usedCost, estCostStored float64
	var maxTokens, usedTokens, estTokensStored int
	err = tx.QueryRow(`SELECT id,max_cost_usd,max_tokens,used_cost_usd,used_tokens,estimated_cost_usd,estimated_tokens
		FROM authorizations WHERE project_id=? AND task_id=? AND endpoint_id=?`, projectID, taskID, endpointID).
		Scan(&authID, &maxCost, &maxTokens, &usedCost, &usedTokens, &estCostStored, &estTokensStored)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Reservation{}, fmt.Errorf("paid endpoint requires authorization: no paid authorization for task %s endpoint %s", taskID, endpointID)
		}
		return Reservation{}, err
	}
	// Prevent overrun: when a prior call reported more than authorized,
	// reservations are refused until an operator re-authorizes with an
	// explicit new ceiling.
	if usedCost > maxCost+1e-9 || usedTokens > maxTokens {
		return Reservation{}, fmt.Errorf("paid endpoint %s authorization overrun: reported usage exceeds authorized limits; re-authorization required", endpointID)
	}
	remainingCost := maxCost - usedCost - estCostStored
	remainingTokens := maxTokens - usedTokens - estTokensStored
	if remainingCost <= 0 || remainingTokens <= 0 {
		return Reservation{}, fmt.Errorf("paid endpoint %s authorization exhausted", endpointID)
	}
	if estCost > remainingCost+1e-12 {
		return Reservation{}, fmt.Errorf("estimated cost $%.6f exceeds remaining authorized $%.6f", estCost, remainingCost)
	}
	if totalTokens > remainingTokens {
		return Reservation{}, fmt.Errorf("estimated tokens %d exceed remaining authorized %d", totalTokens, remainingTokens)
	}
	now := time.Now().UTC()
	r := Reservation{
		ID: newID("res"), ProjectID: projectID, TaskID: taskID, ExecutionID: executionID,
		AuthorizationID: authID, EndpointID: endpointID, Attempt: attempt, State: ResNotDispatched,
		EstInputTokens: estIn, EstOutputTokens: estOut, EstTotalTokens: totalTokens, EstCostUSD: estCost,
		ReservedCostUSD: estCost, ReservedTokens: totalTokens, CreatedAt: now,
	}
	r.RequestID = newID("req")
	r.Model = ""
	r.BillingProvider = ""
	if _, err := tx.Exec(`INSERT INTO reservations
		(id,project_id,task_id,execution_id,authorization_id,endpoint_id,attempt,request_id,state,
		 est_input_tokens,est_output_tokens,est_total_tokens,est_cost_usd,reserved_cost_usd,reserved_tokens,created_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.ID, r.ProjectID, r.TaskID, r.ExecutionID, r.AuthorizationID, r.EndpointID, r.Attempt, r.RequestID, r.State,
		r.EstInputTokens, r.EstOutputTokens, r.EstTotalTokens, r.EstCostUSD, r.ReservedCostUSD, r.ReservedTokens,
		now.Format(time.RFC3339Nano)); err != nil {
		return Reservation{}, err
	}
	if _, err := tx.Exec(`UPDATE authorizations SET estimated_cost_usd=estimated_cost_usd+?, estimated_tokens=estimated_tokens+?
		WHERE project_id=? AND task_id=? AND endpoint_id=?`, estCost, totalTokens, projectID, taskID, endpointID); err != nil {
		return Reservation{}, err
	}
	if err := tx.Commit(); err != nil {
		return Reservation{}, err
	}
	return r, nil
}

// MarkReservationDispatched records that the reserved request was sent.
func (e Experience) MarkReservationDispatched(id string) error {
	db, err := e.open()
	if err != nil {
		return err
	}
	defer db.Close()
	if err := ensureReservationSchema(db); err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := db.Exec(`UPDATE reservations SET state=?, dispatched_at=? WHERE id=? AND state=?`,
		ResDispatched, now, id, ResNotDispatched)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("reservation %s is not in NOT_DISPATCHED state", id)
	}
	return nil
}

// FinalizeOutcome describes the outcome of one reserved attempt.
type FinalizeOutcome struct {
	Success          bool
	UsageReported    bool
	PreDispatchError bool // authoritative proof the request was never sent
	ReportedIn       int
	ReportedOut      int
	ReportedCostUSD  float64
	Note             string
}

// FinalizeReservation reconciles a reservation exactly once.
//   - reported usage: estimate released, reported cost/tokens added to used;
//   - unknown usage after dispatch: conservative estimate stays consumed;
//   - authoritative pre-dispatch failure: estimate released, nothing charged;
//   - repeated finalize on an already reconciled/unknown reservation is a no-op
//     (idempotent, never double-accounts).
func (e Experience) FinalizeReservation(id string, out FinalizeOutcome) error {
	db, err := e.open()
	if err != nil {
		return err
	}
	defer db.Close()
	if err := ensureReservationSchema(db); err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var r Reservation
	var created string
	var dispatched, completed, reconciled sql.NullString
	var usageRep int
	var outcomeText sql.NullString
	err = tx.QueryRow(`SELECT id,project_id,task_id,execution_id,authorization_id,endpoint_id,attempt,state,
		est_input_tokens,est_output_tokens,est_total_tokens,est_cost_usd,reserved_cost_usd,reserved_tokens,
		reported_input_tokens,reported_output_tokens,reported_cost_usd,usage_reported,
		created_at,dispatched_at,completed_at,reconciled_at,note
		FROM reservations WHERE id=?`, id).
		Scan(&r.ID, &r.ProjectID, &r.TaskID, &r.ExecutionID, &r.AuthorizationID, &r.EndpointID, &r.Attempt, &r.State,
			&r.EstInputTokens, &r.EstOutputTokens, &r.EstTotalTokens, &r.EstCostUSD, &r.ReservedCostUSD, &r.ReservedTokens,
			&r.ReportedInTokens, &r.ReportedOutTokens, &r.ReportedCostUSD, &usageRep,
			&created, &dispatched, &completed, &reconciled, &outcomeText)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("reservation %s not found", id)
		}
		return err
	}
	// Idempotency: terminal states are never re-accounted.
	switch r.State {
	case ResReconciled, ResOutcomeUnknown, ResSucceededUnknown, ResFailedUnknown,
		ResSucceededReported, ResFailedReported:
		return nil
	}
	now := time.Now().UTC()
	newState := ResReconciled
	releaseEstimate := false
	addUsed := false
	reason := out.Note
	switch {
	case out.UsageReported:
		if out.Success {
			newState = ResSucceededReported
		} else {
			newState = ResFailedReported
		}
		releaseEstimate = true
		addUsed = true
	case out.PreDispatchError:
		// Proven never sent: release reservation fully.
		newState = ResReconciled
		releaseEstimate = true
		if reason == "" {
			reason = "pre-dispatch failure; request never sent"
		}
	case r.State == ResNotDispatched:
		// Reservation existed but no dispatch marker: conservatively unknown.
		newState = ResOutcomeUnknown
		reason = "outcome unknown (no dispatch confirmation)"
	default:
		if out.Success {
			newState = ResSucceededUnknown
		} else {
			newState = ResFailedUnknown
		}
		if reason == "" {
			reason = "usage unavailable; estimate retained conservatively"
		}
	}
	// Conditional transition: only a non-terminal reservation may be
	// reconciled. RowsAffected==0 means a concurrent finalizer won the race;
	// returning without touching the authorization is the idempotent outcome
	// and prevents double accounting.
	res, uerr := tx.Exec(`UPDATE reservations SET state=?, reported_input_tokens=?, reported_output_tokens=?,
		reported_cost_usd=?, usage_reported=?, completed_at=?, reconciled_at=?, note=?
		WHERE id=? AND state IN (?,?)`,
		newState, out.ReportedIn, out.ReportedOut, out.ReportedCostUSD, boolToInt(out.UsageReported),
		now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano), reason, id,
		ResNotDispatched, ResDispatched)
	if uerr != nil {
		return uerr
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return tx.Commit()
	}
	if releaseEstimate {
		if _, err := tx.Exec(`UPDATE authorizations SET
			estimated_cost_usd=MAX(0, estimated_cost_usd-?), estimated_tokens=MAX(0, estimated_tokens-?)
			WHERE id=?`, r.ReservedCostUSD, r.ReservedTokens, r.AuthorizationID); err != nil {
			return err
		}
	}
	if addUsed {
		if _, err := tx.Exec(`UPDATE authorizations SET used_cost_usd=used_cost_usd+?, used_tokens=used_tokens+?
			WHERE id=?`, out.ReportedCostUSD, out.ReportedIn+out.ReportedOut, r.AuthorizationID); err != nil {
			return err
		}
	}
	if newState == ResSucceededUnknown || newState == ResFailedUnknown || newState == ResOutcomeUnknown {
		if _, err := tx.Exec(`UPDATE authorizations SET unknown_usage_calls=unknown_usage_calls+1 WHERE id=?`, r.AuthorizationID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return nil
}

// ReconcileInterruptedReservations marks outstanding (non-terminal)
// reservations of dead executions as OUTCOME_UNKNOWN, keeping their
// conservative estimate consumed. It returns the affected reservation IDs.
func (e Experience) ReconcileInterruptedReservations(projectID string, executionIDs map[string]bool) ([]string, error) {
	if e.Path == "" || len(executionIDs) == 0 {
		return nil, nil
	}
	db, err := e.open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if err := ensureReservationSchema(db); err != nil {
		return nil, err
	}
	q := `SELECT id,execution_id,state FROM reservations WHERE project_id=? AND state IN (?,?)`
	args := []any{projectID, ResNotDispatched, ResDispatched}
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id, execID, state string
		if err := rows.Scan(&id, &execID, &state); err != nil {
			rows.Close()
			return nil, err
		}
		if executionIDs[execID] {
			ids = append(ids, id)
		}
	}
	rows.Close()
	// NOT_DISPATCHED is authoritative proof the request never left the
	// process (the dispatch marker is persisted before the HTTP call): its
	// estimate is released. DISPATCHED is ambiguous: keep the conservative
	// estimate consumed as OUTCOME_UNKNOWN.
	type row struct {
		id, state      string
		reservedCost   float64
		reservedTokens int
	}
	var rows2 []row
	for _, id := range ids {
		var st string
		var rc float64
		var rt int
		if err := db.QueryRow(`SELECT state,reserved_cost_usd,reserved_tokens FROM reservations WHERE id=?`, id).
			Scan(&st, &rc, &rt); err != nil {
			return ids, err
		}
		rows2 = append(rows2, row{id, st, rc, rt})
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, r := range rows2 {
		if r.state == ResNotDispatched {
			tx, err := db.Begin()
			if err != nil {
				return ids, err
			}
			if _, err := tx.Exec(`UPDATE reservations SET state=?, reconciled_at=?, note=? WHERE id=? AND state=?`,
				ResReconciled, now, "executor died before dispatch marker; request never sent, estimate released",
				r.id, ResNotDispatched); err != nil {
				tx.Rollback()
				return ids, err
			}
			if _, err := tx.Exec(`UPDATE authorizations SET estimated_cost_usd=MAX(0, estimated_cost_usd-?), estimated_tokens=MAX(0, estimated_tokens-?)
				WHERE project_id=? AND task_id=(SELECT task_id FROM reservations WHERE id=?) AND endpoint_id=(SELECT endpoint_id FROM reservations WHERE id=?)`,
				r.reservedCost, r.reservedTokens, projectID, r.id, r.id); err != nil {
				tx.Rollback()
				return ids, err
			}
			if err := tx.Commit(); err != nil {
				return ids, err
			}
			continue
		}
		if _, err := db.Exec(`UPDATE reservations SET state=?, reconciled_at=?, note=? WHERE id=? AND state=?`,
			ResOutcomeUnknown, now, "executor died with dispatched reservation; conservative estimate retained",
			r.id, ResDispatched); err != nil {
			return ids, err
		}
	}
	return ids, nil
}

// ListReservations returns reservations for a task (or all when empty),
// ordered chronologically.
func (e Experience) ListReservations(projectID, taskID string) ([]Reservation, error) {
	db, err := e.open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if err := ensureReservationSchema(db); err != nil {
		return nil, err
	}
	q := `SELECT id,project_id,task_id,execution_id,authorization_id,endpoint_id,attempt,request_id,model,billing_provider,state,
		est_input_tokens,est_output_tokens,est_total_tokens,est_cost_usd,reserved_cost_usd,reserved_tokens,
		reported_input_tokens,reported_output_tokens,reported_cost_usd,usage_reported,
		created_at,dispatched_at,completed_at,reconciled_at,note FROM reservations WHERE 1=1`
	var args []any
	if projectID != "" {
		q += " AND project_id=?"
		args = append(args, projectID)
	}
	if taskID != "" {
		q += " AND task_id=?"
		args = append(args, taskID)
	}
	q += " ORDER BY created_at, id"
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Reservation
	for rows.Next() {
		var r Reservation
		var created string
		var dispatched, completed, reconciled sql.NullString
		var usageRep int
		if err := rows.Scan(&r.ID, &r.ProjectID, &r.TaskID, &r.ExecutionID, &r.AuthorizationID, &r.EndpointID, &r.Attempt,
			&r.RequestID, &r.Model, &r.BillingProvider, &r.State,
			&r.EstInputTokens, &r.EstOutputTokens, &r.EstTotalTokens, &r.EstCostUSD, &r.ReservedCostUSD, &r.ReservedTokens,
			&r.ReportedInTokens, &r.ReportedOutTokens, &r.ReportedCostUSD, &usageRep,
			&created, &dispatched, &completed, &reconciled, &r.Note); err != nil {
			return nil, err
		}
		r.UsageReported = usageRep == 1
		r.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
		r.DispatchedAt = parseMaybeTime(dispatched)
		r.CompletedAt = parseMaybeTime(completed)
		r.ReconciledAt = parseMaybeTime(reconciled)
		out = append(out, r)
	}
	return out, rows.Err()
}

// SetReservationEndpointInfo records the endpoint model and billing provider
// on a reservation (provenance for the attempt; descriptive only, never
// modifies accounting).
func (e Experience) SetReservationEndpointInfo(id, model, provider string) error {
	db, err := e.open()
	if err != nil {
		return err
	}
	defer db.Close()
	if err := ensureReservationSchema(db); err != nil {
		return err
	}
	_, err = db.Exec(`UPDATE reservations SET model=?, billing_provider=? WHERE id=?`, model, provider, id)
	return err
}
