package core

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"praxion/internal/discovery"
)

// Store is a SQLite-backed state store using the embedded pure-Go modernc
// driver. No external sqlite3 binary is required at runtime.
type Store struct{ Path string }

const schema = `
CREATE TABLE IF NOT EXISTS state (id INTEGER PRIMARY KEY CHECK(id=1), revision INTEGER NOT NULL, data TEXT NOT NULL CHECK(json_valid(data)));
CREATE TABLE IF NOT EXISTS events (seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT UNIQUE NOT NULL, kind TEXT NOT NULL, at TEXT NOT NULL, snapshot TEXT NOT NULL, digest TEXT NOT NULL);
CREATE TRIGGER IF NOT EXISTS no_event_update BEFORE UPDATE ON events BEGIN SELECT RAISE(ABORT,'append-only journal'); END;
CREATE TRIGGER IF NOT EXISTS no_event_delete BEFORE DELETE ON events BEGIN SELECT RAISE(ABORT,'append-only journal'); END;
CREATE TABLE IF NOT EXISTS checkpoints (id TEXT PRIMARY KEY, revision INTEGER NOT NULL, data TEXT NOT NULL, digest TEXT NOT NULL, at TEXT NOT NULL, project_id TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS executions (id TEXT PRIMARY KEY, project_id TEXT NOT NULL, task_id TEXT NOT NULL, status TEXT NOT NULL, started_at TEXT NOT NULL, ended_at TEXT, result TEXT, error TEXT, evidence_id TEXT, command TEXT, output TEXT, exit_code INTEGER, created_at TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS idx_executions_project ON executions(project_id);
CREATE INDEX IF NOT EXISTS idx_executions_task ON executions(task_id);
PRAGMA user_version=1;
`

// open opens the database with WAL, synchronous=FULL, busy timeout and
// immediate write transactions.
func (s Store) open() (*sql.DB, error) {
	dsn := "file:" + s.Path +
		"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=foreign_keys(1)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(8)
	return db, nil
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func (s Store) Init() error {
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o700); err != nil {
		return err
	}
	db, err := s.open()
	if err != nil {
		return err
	}
	defer db.Close()
	// Create core tables idempotently.
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS state (id INTEGER PRIMARY KEY CHECK(id=1), revision INTEGER NOT NULL, data TEXT NOT NULL CHECK(json_valid(data)))`,
		`CREATE TABLE IF NOT EXISTS events (seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT UNIQUE NOT NULL, kind TEXT NOT NULL, at TEXT NOT NULL, snapshot TEXT NOT NULL, digest TEXT NOT NULL)`,
		`CREATE TRIGGER IF NOT EXISTS no_event_update BEFORE UPDATE ON events BEGIN SELECT RAISE(ABORT,'append-only journal'); END`,
		`CREATE TRIGGER IF NOT EXISTS no_event_delete BEFORE DELETE ON events BEGIN SELECT RAISE(ABORT,'append-only journal'); END`,
		`CREATE TABLE IF NOT EXISTS checkpoints (id TEXT PRIMARY KEY, revision INTEGER NOT NULL, data TEXT NOT NULL, digest TEXT NOT NULL, at TEXT NOT NULL, project_id TEXT NOT NULL DEFAULT '')`,
		`PRAGMA user_version=1`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("schema: %w", err)
		}
	}
	if err := ensureCheckpointOwner(db); err != nil {
		return fmt.Errorf("schema: %w", err)
	}
	b, _ := json.Marshal(NewState())
	if _, err := db.Exec("INSERT OR IGNORE INTO state(id,revision,data) VALUES(1,0,?)", string(b)); err != nil {
		return err
	}
	if err := os.Chmod(s.Path, 0o600); err != nil {
		return err
	}
	return nil
}

func checksum(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

func (s Store) Load() (State, int, error) {
	var st State
	if _, err := os.Stat(s.Path); err != nil {
		return st, 0, fmt.Errorf("workspace not initialized: %w", err)
	}
	db, err := s.open()
	if err != nil {
		return st, 0, err
	}
	defer db.Close()
	var rev int
	var data string
	if err := db.QueryRow("SELECT revision, data FROM state WHERE id=1").Scan(&rev, &data); err != nil {
		return st, 0, fmt.Errorf("load state: %w", err)
	}
	if err := json.Unmarshal([]byte(data), &st); err != nil {
		return st, 0, err
	}
	return st, rev, nil
}

// Update applies fn to the current state and commits it only if the state
// revision is unchanged since it was read (optimistic concurrency). The
// journal event and state update commit in one transaction; on contention
// (revision moved) the attempt is retried with small jittered backoff.
func (s Store) Update(kind string, fn func(*State) error) error {
	const maxAttempts = 64
	db, err := s.open()
	if err != nil {
		return err
	}
	defer db.Close()
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(1+attempt%5) * time.Millisecond)
		}
		var rev int
		var data string
		if err := db.QueryRow("SELECT revision, data FROM state WHERE id=1").Scan(&rev, &data); err != nil {
			return fmt.Errorf("load state: %w", err)
		}
		st := NewState()
		if err := json.Unmarshal([]byte(data), &st); err != nil {
			return err
		}
		if err := fn(&st); err != nil {
			return err
		}
		b, err := json.Marshal(st)
		if err != nil {
			return err
		}
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		now := time.Now().UTC().Format(time.RFC3339Nano)
		res, err := tx.Exec("INSERT INTO events(id,kind,at,snapshot,digest) SELECT ?,?,?,?,? WHERE (SELECT revision FROM state WHERE id=1)=?",
			ID("evt"), kind, now, string(b), checksum(b), rev)
		if err != nil {
			tx.Rollback()
			return err
		}
		inserted, _ := res.RowsAffected()
		res, err = tx.Exec("UPDATE state SET revision=revision+1, data=? WHERE id=1 AND revision=?", string(b), rev)
		if err != nil {
			tx.Rollback()
			return err
		}
		updated, _ := res.RowsAffected()
		if inserted == 0 || updated == 0 {
			tx.Rollback()
			continue // concurrent writer won; retry on fresh state
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		return nil
	}
	return errors.New("concurrent state changes: retry command")
}

// ensureCheckpointOwner adds the project_id column to databases created before
// checkpoint ownership was recorded (additive, idempotent migration).
func ensureCheckpointOwner(db *sql.DB) error {
	rows, err := db.Query(`PRAGMA table_info(checkpoints)`)
	if err != nil {
		return err
	}
	has := false
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return err
		}
		if name == "project_id" {
			has = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if has {
		return nil
	}
	_, err = db.Exec(`ALTER TABLE checkpoints ADD COLUMN project_id TEXT NOT NULL DEFAULT ''`)
	if err != nil && !strings.Contains(err.Error(), "duplicate column") {
		return err
	}
	return nil
}

func (s Store) Checkpoint() error {
	return s.CreateCheckpoint("")
}

// CreateCheckpoint snapshots the current state and records the project that
// owns it (empty projectID = workspace-wide checkpoint).
func (s Store) CreateCheckpoint(projectID string) error {
	db, err := s.open()
	if err != nil {
		return err
	}
	defer db.Close()
	if err := ensureCheckpointOwner(db); err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var rev int
	var data string
	if err := tx.QueryRow("SELECT revision, data FROM state WHERE id=1").Scan(&rev, &data); err != nil {
		return err
	}
	if _, err := tx.Exec("INSERT INTO checkpoints(id,revision,data,digest,at,project_id) VALUES(?,?,?,?,?,?)",
		ID("chk"), rev, data, checksum([]byte(data)), time.Now().UTC().Format(time.RFC3339Nano), projectID); err != nil {
		return err
	}
	return tx.Commit()
}

// CheckpointInfo is a checkpoint summary with its owning project.
type CheckpointInfo struct {
	ID        string `json:"id"`
	Revision  int    `json:"revision"`
	Digest    string `json:"digest"`
	At        string `json:"at"`
	ProjectID string `json:"project_id"`
}

// ListCheckpoints returns checkpoints newest-first, optionally filtered to a
// project. Checkpoints created before ownership was recorded have project_id
// == "" and are returned only for an empty filter.
func (s Store) ListCheckpoints(projectID string) ([]CheckpointInfo, error) {
	db, err := s.open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if err := ensureCheckpointOwner(db); err != nil {
		return nil, err
	}
	rows, err := db.Query("SELECT id, revision, digest, at, project_id FROM checkpoints ORDER BY revision DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CheckpointInfo
	for rows.Next() {
		var c CheckpointInfo
		if err := rows.Scan(&c.ID, &c.Revision, &c.Digest, &c.At, &c.ProjectID); err != nil {
			return nil, err
		}
		if projectID != "" && c.ProjectID != projectID {
			continue
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// CheckpointState loads and verifies the stored state of a checkpoint. It
// fails when the checkpoint is missing, its digest does not match its data, or
// its state is invalid. projectID, when non-empty, must own the checkpoint.
func (s Store) CheckpointState(id, projectID string) (State, error) {
	db, err := s.open()
	if err != nil {
		return State{}, err
	}
	defer db.Close()
	if err := ensureCheckpointOwner(db); err != nil {
		return State{}, err
	}
	var data, digest, owner string
	if err := db.QueryRow("SELECT data, digest, project_id FROM checkpoints WHERE id=?", id).Scan(&data, &digest, &owner); err != nil {
		return State{}, fmt.Errorf("checkpoint %s not found", id)
	}
	if projectID != "" && owner != projectID {
		return State{}, fmt.Errorf("checkpoint %s belongs to another project", id)
	}
	if checksum([]byte(data)) != digest {
		return State{}, fmt.Errorf("checkpoint %s failed its integrity check", id)
	}
	var st State
	if err := json.Unmarshal([]byte(data), &st); err != nil {
		return State{}, fmt.Errorf("checkpoint %s data is invalid: %w", id, err)
	}
	if projectID != "" {
		if _, ok := st.Projects[projectID]; !ok {
			return State{}, fmt.Errorf("checkpoint %s does not contain project %s", id, projectID)
		}
	}
	if err := Validate(st); err != nil {
		return State{}, fmt.Errorf("checkpoint %s state is invalid: %w", id, err)
	}
	return st, nil
}

// RestoreCheckpoint atomically replaces the state with the checkpoint's state
// and records the restoration in the journal. projectID, when non-empty, must
// own the checkpoint (cross-project restoration is rejected). The current state
// is copied to a pre-restore safety checkpoint before the transaction, so the
// operation is reversible. Failed verification never modifies the state.
func (s Store) RestoreCheckpoint(id, projectID string) (preRestore string, err error) {
	cp, err := s.CheckpointState(id, projectID)
	if err != nil {
		return "", err
	}
	if err := s.CreateCheckpoint(""); err != nil {
		return "", fmt.Errorf("pre-restore checkpoint failed: %w", err)
	}
	now := time.Now().UTC()
	if err := s.checkpointRestore(cp, id, projectID, now); err != nil {
		return "", err
	}
	return "pre-restore checkpoint created", nil
}

// checkpointRestore performs the journaled state replacement in one
// transaction: the state row is replaced and a CheckpointRestore event with
// the resulting snapshot is appended, keeping Doctor's state/journal revision
// invariant intact.
func (s Store) checkpointRestore(cp State, id, projectID string, now time.Time) error {
	db, err := s.open()
	if err != nil {
		return err
	}
	defer db.Close()
	for attempt := 0; attempt < 64; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(1+attempt%5) * time.Millisecond)
		}
		var rev int
		var curData string
		if err := db.QueryRow("SELECT revision, data FROM state WHERE id=1").Scan(&rev, &curData); err != nil {
			return fmt.Errorf("load state: %w", err)
		}
		// The financial ledger is monotonic and must not be rewound by a
		// state rollback: preserve current spent/reserved values for projects
		// that survive the restore so a checkpoint cannot erase recorded model
		// spend or in-flight reservations.
		merged := cp
		var cur State
		if err := json.Unmarshal([]byte(curData), &cur); err == nil {
			if merged.Projects == nil {
				merged.Projects = map[string]Project{}
			}
			for pid, cpProj := range merged.Projects {
				if curProj, ok := cur.Projects[pid]; ok {
					if curProj.SpentUSD > cpProj.SpentUSD {
						cpProj.SpentUSD = curProj.SpentUSD
					}
					if curProj.ReservedUSD > cpProj.ReservedUSD {
						cpProj.ReservedUSD = curProj.ReservedUSD
					}
					merged.Projects[pid] = cpProj
				}
			}
		}
		b, err := json.Marshal(merged)
		if err != nil {
			return err
		}
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		res, err := tx.Exec("INSERT INTO events(id,kind,at,snapshot,digest) SELECT ?,?,?,?,? WHERE (SELECT revision FROM state WHERE id=1)=?",
			ID("evt"), "CheckpointRestore", now.Format(time.RFC3339Nano), string(b), checksum(b), rev)
		if err != nil {
			tx.Rollback()
			return err
		}
		inserted, _ := res.RowsAffected()
		res, err = tx.Exec("UPDATE state SET revision=revision+1, data=? WHERE id=1 AND revision=?", string(b), rev)
		if err != nil {
			tx.Rollback()
			return err
		}
		updated, _ := res.RowsAffected()
		if inserted == 0 || updated == 0 {
			tx.Rollback()
			continue
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		return nil
	}
	return errors.New("concurrent state changes: retry restore")
}

// Journal returns newline-delimited JSON journal events (seq, id, kind, at,
// digest) in sequence order.
func (s Store) Journal() ([]byte, error) {
	db, err := s.open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.Query("SELECT seq, id, kind, at, digest FROM events ORDER BY seq")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var sb strings.Builder
	for rows.Next() {
		var seq int
		var id, kind, at, digest string
		if err := rows.Scan(&seq, &id, &kind, &at, &digest); err != nil {
			return nil, err
		}
		line, _ := json.Marshal(map[string]any{"seq": seq, "id": id, "kind": kind, "at": at, "digest": digest})
		sb.Write(line)
		sb.WriteByte('\n')
	}
	return []byte(sb.String()), rows.Err()
}

func (s Store) Doctor() error {
	if _, err := os.Stat(s.Path); err != nil {
		return err
	}
	db, err := s.open()
	if err != nil {
		return err
	}
	defer db.Close()
	var check string
	if err := db.QueryRow("PRAGMA quick_check").Scan(&check); err != nil {
		return err
	}
	if check != "ok" {
		return fmt.Errorf("quick_check failed: %s", check)
	}
	var mode string
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		return err
	}
	if !strings.EqualFold(mode, "wal") {
		return fmt.Errorf("journal_mode=%s (want wal)", mode)
	}
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version != 1 {
		return fmt.Errorf("schema user_version=%d (want 1)", version)
	}
	rows, err := db.Query("SELECT seq, snapshot, digest FROM events ORDER BY seq")
	if err != nil {
		return err
	}
	last := 0
	for rows.Next() {
		var seq int
		var snapshot, digest string
		if err := rows.Scan(&seq, &snapshot, &digest); err != nil {
			rows.Close()
			return err
		}
		if seq != last+1 || checksum([]byte(snapshot)) != digest {
			rows.Close()
			return errors.New("journal integrity failure")
		}
		last = seq
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	st, rev, err := s.Load()
	if err != nil {
		return err
	}
	if rev != last {
		return fmt.Errorf("state/journal revision mismatch: state=%d journal=%d", rev, last)
	}
	return Validate(st)
}

// Backup writes a consistent copy of the database with VACUUM INTO, validates
// the copy with Doctor, then atomically renames it into place.
func (s Store) Backup(dest string) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return err
	}
	tmp := dest + ".tmp"
	_ = os.Remove(tmp)
	db, err := s.open()
	if err != nil {
		return err
	}
	_, err = db.Exec("VACUUM INTO " + quote(tmp))
	db.Close()
	if err != nil {
		return err
	}
	if err := (Store{Path: tmp}).Doctor(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("backup validation failed: %w", err)
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, dest)
}

// OpenDB opens the database for direct queries (used by circular recovery).
func (s Store) OpenDB() (*sql.DB, error) {
	return s.open()
}

// Restore replaces the current database with a validated backup. A
// pre-restore backup of the current state is kept automatically so the
// operation is reversible. Invalid backups never touch state.
func (s Store) Restore(src string) (preRestore string, err error) {
	if err := (Store{Path: src}).Doctor(); err != nil {
		return "", fmt.Errorf("backup is not valid: %w", err)
	}
	preRestore = s.Path + ".pre-restore-" + time.Now().UTC().Format("20060102T150405Z")
	if err := s.Backup(preRestore); err != nil {
		return "", fmt.Errorf("pre-restore backup failed: %w", err)
	}
	tmp := s.Path + ".restore-tmp"
	in, err := os.ReadFile(src)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(tmp, in, 0o600); err != nil {
		return "", err
	}
	if err := (Store{Path: tmp}).Doctor(); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("restore verification failed: %w", err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		_ = os.Remove(s.Path + suffix)
	}
	if err := os.Rename(tmp, s.Path); err != nil {
		return "", err
	}
	if err := s.Doctor(); err != nil {
		return preRestore, fmt.Errorf("post-restore validation failed: %w", err)
	}
	return preRestore, nil
}

// Discovery and Backlog persistence methods

// SaveDiscoveryItems saves discovery items to state.
func (s Store) SaveDiscoveryItems(items []discovery.DiscoveryItem) error {
	for _, item := range items {
		if err := discovery.ValidateDiscoveryItem(item); err != nil {
			return fmt.Errorf("discovery item %s: %w", item.ID, err)
		}
	}
	return s.Update("DiscoveryItemsSaved", func(st *State) error {
		for _, item := range items {
			st.DiscoveryItems[item.ID] = item
		}
		return nil
	})
}

// GetDiscoveryItems returns all discovery items for a project.
func (s Store) GetDiscoveryItems(projectID string) ([]discovery.DiscoveryItem, error) {
	st, _, err := s.Load()
	if err != nil {
		return nil, err
	}
	var items []discovery.DiscoveryItem
	for _, item := range st.DiscoveryItems {
		if projectID == "" || item.ProjectID == projectID {
			items = append(items, item)
		}
	}
	return items, nil
}

// SaveBacklogItems saves backlog items to state after deterministic validation
// (valid state, priority and R-class risk), so malformed model or client data
// cannot become authoritative backlog state.
func (s Store) SaveBacklogItems(items []discovery.BacklogItem) error {
	for _, item := range items {
		if err := discovery.ValidateBacklogItem(item); err != nil {
			return fmt.Errorf("backlog item %s: %w", item.ID, err)
		}
	}
	return s.Update("BacklogItemsSaved", func(st *State) error {
		for _, item := range items {
			item.UpdatedAt = time.Now().UTC()
			st.BacklogItems[item.ID] = item
		}
		return nil
	})
}

// GetBacklogItems returns backlog items, optionally filtered by state.
func (s Store) GetBacklogItems(projectID string, states []string) ([]discovery.BacklogItem, error) {
	st, _, err := s.Load()
	if err != nil {
		return nil, err
	}
	var items []discovery.BacklogItem
	stateSet := map[string]bool{}
	for _, s := range states {
		stateSet[s] = true
	}
	for _, item := range st.BacklogItems {
		if projectID != "" && item.ProjectID != projectID {
			continue
		}
		if len(states) == 0 || stateSet[item.State] {
			items = append(items, item)
		}
	}
	return items, nil
}

// GetBacklogItem returns a single backlog item by ID.
func (s Store) GetBacklogItem(id string) (*discovery.BacklogItem, error) {
	st, _, err := s.Load()
	if err != nil {
		return nil, err
	}
	item, ok := st.BacklogItems[id]
	if !ok {
		return nil, fmt.Errorf("backlog item %s not found", id)
	}
	return &item, nil
}

// UpdateBacklogItem updates a single backlog item.
func (s Store) UpdateBacklogItem(item *discovery.BacklogItem) error {
	if err := discovery.ValidateBacklogItem(*item); err != nil {
		return err
	}
	return s.Update("BacklogItemUpdated", func(st *State) error {
		item.UpdatedAt = time.Now().UTC()
		st.BacklogItems[item.ID] = *item
		return nil
	})
}

// SaveWorkerProfile saves a worker profile.
func (s Store) SaveWorkerProfile(w *discovery.WorkerProfile) error {
	if w.Status == "" {
		w.Status = "AVAILABLE"
	}
	if w.MaxLoad == 0 {
		w.MaxLoad = 2
	}
	if err := discovery.ValidateWorkerProfile(*w); err != nil {
		return err
	}
	return s.Update("WorkerProfileSaved", func(st *State) error {
		st.WorkerProfiles[w.ID] = *w
		return nil
	})
}

// GetWorkerProfile returns a worker profile.
func (s Store) GetWorkerProfile(id string) (*discovery.WorkerProfile, error) {
	st, _, err := s.Load()
	if err != nil {
		return nil, err
	}
	w, ok := st.WorkerProfiles[id]
	if !ok {
		return nil, fmt.Errorf("worker %s not found", id)
	}
	return &w, nil
}

// ListWorkerProfiles returns all worker profiles.
func (s Store) ListWorkerProfiles() ([]discovery.WorkerProfile, error) {
	st, _, err := s.Load()
	if err != nil {
		return nil, err
	}
	var workers []discovery.WorkerProfile
	for _, w := range st.WorkerProfiles {
		workers = append(workers, w)
	}
	return workers, nil
}

// SaveAssignment saves a worker assignment.
func (s Store) SaveAssignment(a *discovery.Assignment) error {
	return s.Update("AssignmentSaved", func(st *State) error {
		st.Assignments[a.ID] = *a
		return nil
	})
}

// GetAssignment returns an assignment.
func (s Store) GetAssignment(id string) (*discovery.Assignment, error) {
	st, _, err := s.Load()
	if err != nil {
		return nil, err
	}
	a, ok := st.Assignments[id]
	if !ok {
		return nil, fmt.Errorf("assignment %s not found", id)
	}
	return &a, nil
}

// ListAssignments returns assignments for a worker.
func (s Store) ListAssignments(workerID string) ([]discovery.Assignment, error) {
	st, _, err := s.Load()
	if err != nil {
		return nil, err
	}
	var assigns []discovery.Assignment
	for _, a := range st.Assignments {
		if a.WorkerID == workerID {
			assigns = append(assigns, a)
		}
	}
	return assigns, nil
}

// ensureExecutionsTable creates the executions table if it doesn't exist.
func (s Store) ensureExecutionsTable() error {
	db, err := s.open()
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS executions (
		id TEXT PRIMARY KEY,
		project_id TEXT NOT NULL,
		task_id TEXT NOT NULL,
		status TEXT NOT NULL,
		started_at TEXT NOT NULL,
		ended_at TEXT,
		result TEXT,
		error TEXT,
		evidence_id TEXT,
		command TEXT,
		output TEXT,
		exit_code INTEGER,
		created_at TEXT NOT NULL,
		worker_id TEXT,
		harness_id TEXT,
		model_id TEXT,
		failure_kind TEXT
	)`)
	if err != nil {
		return err
	}
	for _, col := range []struct{ name, typ string }{
		{"worker_id", "TEXT"}, {"harness_id", "TEXT"}, {"model_id", "TEXT"}, {"failure_kind", "TEXT"},
	} {
		if err := addColumnIfMissing(db, "executions", col.name, col.typ); err != nil {
			return err
		}
	}
	_, err = db.Exec(`CREATE INDEX IF NOT EXISTS idx_executions_project ON executions(project_id)`)
	if err != nil {
		return err
	}
	_, err = db.Exec(`CREATE INDEX IF NOT EXISTS idx_executions_task ON executions(task_id)`)
	return err
}

// addColumnIfMissing adds a column to an existing table when absent.
func addColumnIfMissing(db *sql.DB, table, column, typ string) error {
	rows, err := db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return err
	}
	has := false
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return err
		}
		if name == column {
			has = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if has {
		return nil
	}
	_, err = db.Exec("ALTER TABLE " + table + " ADD COLUMN " + column + " " + typ)
	if err != nil && !strings.Contains(err.Error(), "duplicate column") {
		return err
	}
	return nil
}

// SaveExecution persists an execution record. On update it preserves fields
// the caller did not supply (StartedAt, worker/harness/model identity, command
// and creation time), so a completion record cannot erase when the execution
// actually started.
func (s Store) SaveExecution(exec *Execution) error {
	if err := s.ensureExecutionsTable(); err != nil {
		return err
	}
	db, err := s.open()
	if err != nil {
		return err
	}
	defer db.Close()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	command := ""
	if len(exec.Command) > 0 {
		if b, jerr := json.Marshal(exec.Command); jerr == nil {
			command = string(b)
		}
	}
	var prevStart, prevWorker, prevHarness, prevModel, prevCommand, prevCreated, prevFailureKind, prevOutput, prevResult string
	prevStart, prevWorker, prevHarness, prevModel, prevCommand, prevCreated, prevFailureKind, prevOutput, prevResult = "", "", "", "", "", "", "", "", ""
	row := db.QueryRow(`SELECT started_at, COALESCE(worker_id,''), COALESCE(harness_id,''), COALESCE(model_id,''), COALESCE(command,''), COALESCE(created_at,''), COALESCE(failure_kind,''), COALESCE(output,''), COALESCE(result,'') FROM executions WHERE id=?`, exec.ID)
	exists := row.Scan(&prevStart, &prevWorker, &prevHarness, &prevModel, &prevCommand, &prevCreated, &prevFailureKind, &prevOutput, &prevResult) == nil
	startedAt := exec.StartedAt.Format(time.RFC3339Nano)
	if exec.StartedAt.IsZero() {
		if exists && prevStart != "" {
			startedAt = prevStart
		} else {
			startedAt = now
		}
	}
	worker, harness, model := exec.WorkerID, exec.HarnessID, exec.ModelID
	if worker == "" {
		worker = prevWorker
	}
	if harness == "" {
		harness = prevHarness
	}
	if model == "" {
		model = prevModel
	}
	if len(exec.Command) == 0 && prevCommand != "" {
		command = prevCommand
	}
	failureKind := exec.FailureKind
	if failureKind == "" {
		failureKind = prevFailureKind
	}
	// A partial update (e.g. crash reconciliation marking INTERRUPTED) must not
	// erase already-recorded output or result text.
	output := exec.Output
	if output == "" {
		output = prevOutput
	}
	result := exec.Result
	if result == "" {
		result = prevResult
	}
	createdAt := now
	if exists && prevCreated != "" {
		createdAt = prevCreated
	}
	_, err = db.Exec(`INSERT INTO executions(id,project_id,task_id,status,started_at,ended_at,result,error,evidence_id,command,output,exit_code,created_at,worker_id,harness_id,model_id,failure_kind)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET
			status=excluded.status, ended_at=excluded.ended_at, result=excluded.result,
			error=excluded.error, evidence_id=excluded.evidence_id, output=excluded.output,
			exit_code=excluded.exit_code, worker_id=excluded.worker_id,
			harness_id=excluded.harness_id, model_id=excluded.model_id,
			failure_kind=excluded.failure_kind`,
		exec.ID, exec.ProjectID, exec.TaskID, exec.Status, startedAt,
		timeFormatPtr(exec.EndedAt), result, exec.Error, exec.EvidenceID, command, output, exec.ExitCode, createdAt, worker, harness, model, failureKind)
	return err
}

// decodeCommand reads the persisted argv. New records store a JSON array;
// legacy space-joined rows fall back to whitespace splitting.
func decodeCommand(s string) []string {
	if s == "" {
		return nil
	}
	if strings.HasPrefix(s, "[") {
		var argv []string
		if json.Unmarshal([]byte(s), &argv) == nil {
			return argv
		}
	}
	return strings.Split(s, " ")
}

func timeFormatPtr(t *time.Time) interface{} {
	if t == nil {
		return nil
	}
	return t.Format(time.RFC3339Nano)
}

// GetExecution returns a single execution by ID.
func (s Store) GetExecution(id string) (*Execution, error) {
	if err := s.ensureExecutionsTable(); err != nil {
		return nil, err
	}
	db, err := s.open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	var exec Execution
	var endedAt *string
	var exitCode sql.NullInt64
	var commandStr, startedAtStr string
	var worker, harness, model, failureKind sql.NullString
	err = db.QueryRow(`SELECT id,project_id,task_id,status,started_at,ended_at,result,error,evidence_id,command,output,exit_code,worker_id,harness_id,model_id,failure_kind FROM executions WHERE id=?`, id).
		Scan(&exec.ID, &exec.ProjectID, &exec.TaskID, &exec.Status, &startedAtStr, &endedAt, &exec.Result, &exec.Error, &exec.EvidenceID, &commandStr, &exec.Output, &exitCode, &worker, &harness, &model, &failureKind)
	if err != nil {
		return nil, err
	}
	exec.StartedAt, _ = time.Parse(time.RFC3339Nano, startedAtStr)
	exec.WorkerID = worker.String
	exec.HarnessID = harness.String
	exec.ModelID = model.String
	exec.FailureKind = failureKind.String
	if endedAt != nil {
		t, _ := time.Parse(time.RFC3339Nano, *endedAt)
		exec.EndedAt = &t
	}
	if exitCode.Valid {
		exec.ExitCode = int(exitCode.Int64)
	}
	exec.Command = decodeCommand(commandStr)
	return &exec, nil
}

// ListExecutions returns executions for a project, optionally filtered by status.
func (s Store) ListExecutions(projectID string, status string) ([]Execution, error) {
	if err := s.ensureExecutionsTable(); err != nil {
		return nil, err
	}
	db, err := s.open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	var query string
	var args []any
	if status != "" {
		query = `SELECT id,project_id,task_id,status,started_at,ended_at,result,error,evidence_id,command,output,exit_code,worker_id,harness_id,model_id,failure_kind FROM executions WHERE project_id=? AND status=? ORDER BY started_at DESC`
		args = []any{projectID, status}
	} else {
		query = `SELECT id,project_id,task_id,status,started_at,ended_at,result,error,evidence_id,command,output,exit_code,worker_id,harness_id,model_id,failure_kind FROM executions WHERE project_id=? ORDER BY started_at DESC`
		args = []any{projectID}
	}
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var executions []Execution
	for rows.Next() {
		var exec Execution
		var endedAt *string
		var exitCode sql.NullInt64
		var commandStr, startedAtStr string
		var worker, harness, model, failureKind sql.NullString
		if err := rows.Scan(&exec.ID, &exec.ProjectID, &exec.TaskID, &exec.Status, &startedAtStr, &endedAt, &exec.Result, &exec.Error, &exec.EvidenceID, &commandStr, &exec.Output, &exitCode, &worker, &harness, &model, &failureKind); err != nil {
			return nil, err
		}
		exec.StartedAt, _ = time.Parse(time.RFC3339Nano, startedAtStr)
		exec.WorkerID = worker.String
		exec.HarnessID = harness.String
		exec.ModelID = model.String
		exec.FailureKind = failureKind.String
		if endedAt != nil {
			t, _ := time.Parse(time.RFC3339Nano, *endedAt)
			exec.EndedAt = &t
		}
		if exitCode.Valid {
			exec.ExitCode = int(exitCode.Int64)
		}
		exec.Command = decodeCommand(commandStr)
		executions = append(executions, exec)
	}
	return executions, rows.Err()
}

// ReserveBudget atomically reserves estimate against a project's budget. It
// fails when the project has no budget set or when spent+reserved+estimate
// would exceed the budget, so concurrent workers cannot overspend the same
// project budget. The reservation is committed with the journaled state.
func (s Store) ReserveBudget(projectID string, estimate float64) error {
	return s.Update("BudgetReserved", func(st *State) error {
		p, ok := st.Projects[projectID]
		if !ok {
			return fmt.Errorf("project %s not found", projectID)
		}
		if p.BudgetUSD <= 0 {
			return fmt.Errorf("BLOCKED_BY_BUDGET: project %s has no budget set", projectID)
		}
		if p.SpentUSD+p.ReservedUSD+estimate > p.BudgetUSD+1e-9 {
			return fmt.Errorf("BLOCKED_BY_BUDGET: project %s budget $%.4f would be exceeded (spent $%.4f reserved $%.4f estimate $%.4f)",
				projectID, p.BudgetUSD, p.SpentUSD, p.ReservedUSD, estimate)
		}
		p.ReservedUSD += estimate
		st.Projects[projectID] = p
		return nil
	})
}

// ReconcileBudget releases a reservation and records the actual cost, including
// the difference between the estimate and the provider-reported cost.
func (s Store) ReconcileBudget(projectID string, estimate, actual float64) error {
	return s.Update("BudgetReconciled", func(st *State) error {
		p, ok := st.Projects[projectID]
		if !ok {
			return fmt.Errorf("project %s not found", projectID)
		}
		if estimate > 0 {
			p.ReservedUSD -= estimate
			if p.ReservedUSD < 0 {
				p.ReservedUSD = 0
			}
		}
		if actual > 0 {
			p.SpentUSD += actual
		}
		st.Projects[projectID] = p
		return nil
	})
}

// ProjectBudget returns the budget, spent and reserved amounts for a project.
func (s Store) ProjectBudget(projectID string) (budget, spent, reserved float64, err error) {
	st, _, lerr := s.Load()
	if lerr != nil {
		return 0, 0, 0, lerr
	}
	p, ok := st.Projects[projectID]
	if !ok {
		return 0, 0, 0, fmt.Errorf("project %s not found", projectID)
	}
	return p.BudgetUSD, p.SpentUSD, p.ReservedUSD, nil
}

// RecordProjectSpend adds actual cost to a project's spent total.
func (s Store) RecordProjectSpend(projectID string, actual float64) error {
	return s.Update("ProjectSpendRecorded", func(st *State) error {
		p, ok := st.Projects[projectID]
		if !ok {
			return fmt.Errorf("project %s not found", projectID)
		}
		p.SpentUSD += actual
		st.Projects[projectID] = p
		return nil
	})
}

// ClaimWorkerSlot atomically reserves one load slot on a worker: it refuses
// when the worker is missing, offline, stale, or at max load. This prevents
// concurrent dispatches from exceeding a worker's MaxLoad.
func (s Store) ClaimWorkerSlot(workerID string, staleAfter time.Duration) error {
	return s.Update("WorkerSlotClaimed", func(st *State) error {
		w, ok := st.WorkerProfiles[workerID]
		if !ok {
			return fmt.Errorf("worker %s not found", workerID)
		}
		if w.Status == "OFFLINE" {
			return fmt.Errorf("worker %s is offline", workerID)
		}
		if staleAfter > 0 && !w.LastHeartbeat.IsZero() && time.Since(w.LastHeartbeat) > staleAfter {
			return fmt.Errorf("worker %s is stale (no heartbeat for %s)", workerID, time.Since(w.LastHeartbeat).Round(time.Second))
		}
		if w.MaxLoad <= 0 {
			w.MaxLoad = 1
		}
		if w.CurrentLoad >= w.MaxLoad {
			return fmt.Errorf("worker %s at max load (%d/%d)", workerID, w.CurrentLoad, w.MaxLoad)
		}
		w.CurrentLoad++
		w.Status = "BUSY"
		w.LastHeartbeat = time.Now().UTC()
		st.WorkerProfiles[workerID] = w
		return nil
	})
}

// ReleaseWorkerSlot atomically returns a load slot after an execution ends.
func (s Store) ReleaseWorkerSlot(workerID string) error {
	return s.Update("WorkerSlotReleased", func(st *State) error {
		w, ok := st.WorkerProfiles[workerID]
		if !ok {
			return nil
		}
		if w.CurrentLoad > 0 {
			w.CurrentLoad--
		}
		if w.CurrentLoad == 0 && w.Status == "BUSY" {
			w.Status = "AVAILABLE"
		}
		w.LastHeartbeat = time.Now().UTC()
		st.WorkerProfiles[workerID] = w
		return nil
	})
}

// TouchWorkerHeartbeat updates only the heartbeat timestamp of a worker inside
// the journaled transaction, so a heartbeat cannot overwrite concurrent load
// or status changes made by slot claims/releases.
func (s Store) TouchWorkerHeartbeat(workerID string) error {
	return s.Update("WorkerHeartbeat", func(st *State) error {
		w, ok := st.WorkerProfiles[workerID]
		if !ok {
			return fmt.Errorf("worker %s not found", workerID)
		}
		w.LastHeartbeat = time.Now().UTC()
		st.WorkerProfiles[workerID] = w
		return nil
	})
}

// MarkStaleWorkers marks workers whose heartbeat is older than staleAfter as
// OFFLINE and releases their load slots. It returns the affected worker IDs
// so their assignments can be reconciled.
func (s Store) MarkStaleWorkers(staleAfter time.Duration) ([]string, error) {
	var stale []string
	err := s.Update("WorkersMarkedStale", func(st *State) error {
		now := time.Now().UTC()
		for id, w := range st.WorkerProfiles {
			if w.Status == "OFFLINE" || w.LastHeartbeat.IsZero() {
				continue
			}
			if now.Sub(w.LastHeartbeat) > staleAfter {
				w.Status = "OFFLINE"
				w.CurrentLoad = 0
				st.WorkerProfiles[id] = w
				stale = append(stale, id)
			}
		}
		return nil
	})
	return stale, err
}

// AssignBacklogToWorker atomically validates worker availability/capacity and
// backlog state, claims one worker slot, links the backlog item, and records
// the assignment in a single journaled transaction.
func (s Store) AssignBacklogToWorker(workerID, backlogID, subprojectID string, staleAfter time.Duration) (*discovery.Assignment, error) {
	var out discovery.Assignment
	err := s.Update("BacklogAssigned", func(st *State) error {
		w, ok := st.WorkerProfiles[workerID]
		if !ok {
			return fmt.Errorf("worker %s not found", workerID)
		}
		if w.Status == "OFFLINE" {
			return fmt.Errorf("worker %s is offline", workerID)
		}
		if staleAfter > 0 && !w.LastHeartbeat.IsZero() && time.Since(w.LastHeartbeat) > staleAfter {
			return fmt.Errorf("worker %s is stale (no heartbeat for %s)", workerID, time.Since(w.LastHeartbeat).Round(time.Second))
		}
		if w.MaxLoad <= 0 {
			w.MaxLoad = 1
		}
		if w.CurrentLoad >= w.MaxLoad {
			return fmt.Errorf("worker %s at max load (%d/%d)", workerID, w.CurrentLoad, w.MaxLoad)
		}
		b, ok := st.BacklogItems[backlogID]
		if !ok {
			return fmt.Errorf("backlog item %s not found", backlogID)
		}
		if b.State != discovery.BacklogStateBacklog && b.State != discovery.BacklogStateReady {
			return fmt.Errorf("backlog item not assignable: state=%s", b.State)
		}
		if subprojectID != "" {
			sp, ok := st.Subprojects[subprojectID]
			if !ok || (b.ProjectID != "" && sp.ProjectID != b.ProjectID) {
				return fmt.Errorf("subproject %s not in backlog item project", subprojectID)
			}
		}
		now := time.Now().UTC()
		w.CurrentLoad++
		w.Status = "BUSY"
		st.WorkerProfiles[workerID] = w
		b.State = discovery.BacklogStateAssigned
		b.AssignedWorker = workerID
		b.AssignedSubproject = subprojectID
		b.UpdatedAt = now
		st.BacklogItems[backlogID] = b
		out = discovery.Assignment{
			ID: ID("asg"), WorkerID: workerID, BacklogItemID: backlogID,
			SubprojectID: subprojectID, AssignedAt: now, Status: "ASSIGNED",
		}
		st.Assignments[out.ID] = out
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// CompleteAssignmentAtomically marks an assignment COMPLETED, releases the
// worker slot, and marks the linked backlog item completed in one transaction.
// Double completion is refused; a supplied evidence id must reference an
// existing evidence record.
func (s Store) CompleteAssignmentAtomically(assignmentID, evidenceID string) error {
	return s.Update("AssignmentCompleted", func(st *State) error {
		a, ok := st.Assignments[assignmentID]
		if !ok {
			return fmt.Errorf("assignment %s not found", assignmentID)
		}
		if a.Status == "COMPLETED" || a.Status == "CANCELLED" {
			return fmt.Errorf("assignment %s already %s", assignmentID, a.Status)
		}
		if evidenceID != "" {
			if _, ok := st.Evidence[evidenceID]; !ok {
				return fmt.Errorf("evidence %s not found", evidenceID)
			}
		}
		now := time.Now().UTC()
		a.Status = "COMPLETED"
		a.CompletedAt = &now
		a.EvidenceID = evidenceID
		st.Assignments[assignmentID] = a
		if w, ok := st.WorkerProfiles[a.WorkerID]; ok {
			if w.CurrentLoad > 0 {
				w.CurrentLoad--
			}
			if w.CurrentLoad == 0 && w.Status == "BUSY" {
				w.Status = "AVAILABLE"
			}
			st.WorkerProfiles[a.WorkerID] = w
		}
		if b, ok := st.BacklogItems[a.BacklogItemID]; ok {
			b.State = discovery.BacklogStateCompleted
			b.CompletedAt = &now
			b.UpdatedAt = now
			st.BacklogItems[a.BacklogItemID] = b
		}
		return nil
	})
}

// Problem persistence.

// CreateProblem persists a new problem (status defaults to DISCOVERED). It
// refuses a duplicate of an existing OPEN problem with the same title in the
// same project (case-insensitive) and returns the existing ID instead.
func (s Store) CreateProblem(p Problem) (Problem, error) {
	if strings.TrimSpace(p.Title) == "" {
		return Problem{}, errors.New("problem title is required")
	}
	if err := ValidateProblem(&p); err != nil {
		return Problem{}, err
	}
	var created Problem
	err := s.Update("ProblemCreated", func(st *State) error {
		if p.ProjectID != "" {
			if _, ok := st.Projects[p.ProjectID]; !ok {
				return fmt.Errorf("project %s not found", p.ProjectID)
			}
		}
		for _, existing := range st.Problems {
			if existing.ProjectID == p.ProjectID && strings.EqualFold(strings.TrimSpace(existing.Title), strings.TrimSpace(p.Title)) &&
				existing.Status != ProblemResolved && existing.Status != ProblemVerified && existing.Status != ProblemRejected && existing.Status != ProblemWontFix && existing.Status != ProblemSuperseded {
				return fmt.Errorf("duplicate open problem: %s", existing.ID)
			}
		}
		now := time.Now().UTC()
		if p.ID == "" {
			p.ID = ID("prb")
		}
		if p.Status == "" {
			p.Status = ProblemDiscovered
		}
		p.CreatedAt, p.UpdatedAt = now, now
		st.Problems[p.ID] = p
		created = p
		return nil
	})
	return created, err
}

// ListProblems returns problems for a project (empty = all), optionally
// filtered by status and category. Sorted by priority then creation time.
func (s Store) ListProblems(projectID, status, category string) ([]Problem, error) {
	st, _, err := s.Load()
	if err != nil {
		return nil, err
	}
	var out []Problem
	for _, p := range st.Problems {
		if projectID != "" && p.ProjectID != projectID {
			continue
		}
		if status != "" && p.Status != status {
			continue
		}
		if category != "" && p.Category != category {
			continue
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Priority != out[j].Priority {
			return out[i].Priority < out[j].Priority
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out, nil
}

// GetProblem returns a problem by ID.
func (s Store) GetProblem(id string) (*Problem, error) {
	st, _, err := s.Load()
	if err != nil {
		return nil, err
	}
	p, ok := st.Problems[id]
	if !ok {
		return nil, fmt.Errorf("problem %s not found", id)
	}
	return &p, nil
}

// UpdateProblem applies fn to a stored problem inside a journaled transaction.
func (s Store) UpdateProblem(id string, kind string, fn func(*Problem) error) error {
	return s.Update(kind, func(st *State) error {
		p, ok := st.Problems[id]
		if !ok {
			return fmt.Errorf("problem %s not found", id)
		}
		if err := fn(&p); err != nil {
			return err
		}
		p.UpdatedAt = time.Now().UTC()
		st.Problems[id] = p
		return nil
	})
}

// TransitionProblemStatus moves a problem through the lifecycle with
// validation. RESOLVED sets ResolvedAt and may record resolution text; VERIFIED
// requires acceptance evidence in evidenceRefs.
func (s Store) TransitionProblemStatus(id, to, resolution string, evidenceRefs []string) (*Problem, error) {
	var out Problem
	err := s.Update("ProblemStatusChanged", func(st *State) error {
		p, ok := st.Problems[id]
		if !ok {
			return fmt.Errorf("problem %s not found", id)
		}
		if err := TransitionProblem(&p, to); err != nil {
			return err
		}
		if to == ProblemVerified && len(evidenceRefs) == 0 && len(p.EvidenceRefs) == 0 {
			return errors.New("VERIFIED requires acceptance evidence")
		}
		if to == ProblemResolved || to == ProblemSuperseded {
			now := time.Now().UTC()
			p.ResolvedAt = &now
			if resolution != "" {
				p.Resolution = resolution
			}
		}
		if to == ProblemSuperseded && resolution == "" {
			return errors.New("SUPERSEDED requires a re-evaluation reason")
		}
		p.EvidenceRefs = append(p.EvidenceRefs, evidenceRefs...)
		st.Problems[id] = p
		out = p
		return nil
	})
	return &out, err
}

// ProblemSummary is a per-project health summary of persistent problems.
type ProblemSummary struct {
	ProjectID    string         `json:"project_id"`
	Total        int            `json:"total"`
	Open         int            `json:"open"` // not RESOLVED/VERIFIED/REJECTED/WONT_FIX
	ByStatus     map[string]int `json:"by_status"`
	BySeverity   map[string]int `json:"by_severity"`
	CriticalOpen int            `json:"critical_open"`
}

// ProblemsSummary computes the persistent problem health summary for a project.
func (s Store) ProblemsSummary(projectID string) (ProblemSummary, error) {
	items, err := s.ListProblems(projectID, "", "")
	if err != nil {
		return ProblemSummary{}, err
	}
	sum := ProblemSummary{ProjectID: projectID, ByStatus: map[string]int{}, BySeverity: map[string]int{}}
	for _, p := range items {
		sum.Total++
		sum.ByStatus[p.Status]++
		sum.BySeverity[p.Severity]++
		if p.Status != ProblemResolved && p.Status != ProblemVerified && p.Status != ProblemRejected && p.Status != ProblemWontFix {
			sum.Open++
			if strings.EqualFold(p.Severity, "CRITICAL") {
				sum.CriticalOpen++
			}
		}
	}
	return sum, nil
}

// PromoteProblem creates a Task from a problem (linked via TaskID) in one
// journaled transaction. The task inherits the problem's title, risk class and
// priority; the problem moves to READY (from DISCOVERED/ASSESSED) and keeps
// the task link. A problem already linked to a task is not promoted twice.
func (s Store) PromoteProblem(problemID string, task Task, workspaceRoot string, ready bool) (Task, error) {
	var created Task
	err := s.Update("ProblemPromoted", func(st *State) error {
		p, ok := st.Problems[problemID]
		if !ok {
			return fmt.Errorf("problem %s not found", problemID)
		}
		if p.TaskID != "" {
			return fmt.Errorf("problem %s is already linked to task %s", problemID, p.TaskID)
		}
		if p.ProjectID == "" {
			return errors.New("problem has no project")
		}
		if _, ok := st.Projects[p.ProjectID]; !ok {
			return fmt.Errorf("project %s not found", p.ProjectID)
		}
		if task.ID == "" {
			task.ID = ID("task")
		}
		task.ProjectID = p.ProjectID
		if task.Title == "" {
			task.Title = p.Title
		}
		if task.Risk == "" {
			task.Risk = p.Risk
		}
		if task.Risk == "" {
			task.Risk = "R1"
		}
		if !ValidRisk(task.Risk) {
			return fmt.Errorf("invalid task risk %q", task.Risk)
		}
		if task.Priority == 0 {
			task.Priority = p.Priority
		}
		if task.State == "" {
			task.State = "DRAFT"
		}
		if task.Workspace == "" && workspaceRoot != "" {
			task.Workspace = filepath.Join(workspaceRoot, ".praxion", "workspaces", task.ID)
		}
		if task.MaxRetries == 0 {
			task.MaxRetries = 2
		}
		if ready {
			if err := Transition(&task, "READY"); err != nil {
				return err
			}
		}
		st.Tasks[task.ID] = task
		p.TaskID = task.ID
		if p.Status == ProblemDiscovered || p.Status == ProblemAssessed {
			p.Status = ProblemReady
		}
		p.UpdatedAt = time.Now().UTC()
		st.Problems[problemID] = p
		created = task
		return nil
	})
	return created, err
}

// PromoteBacklogItem creates a Task from a backlog item (linked via TaskID) in
// one journaled transaction. The task inherits title, priority and risk; the
// backlog item moves to READY (or stays READY) with the task link. A backlog
// item already linked to a task is not promoted twice; dependencies on other
// backlog items are rejected until those items have linked tasks.
func (s Store) PromoteBacklogItem(backlogID string, task Task, workspaceRoot string, ready bool) (Task, error) {
	var created Task
	err := s.Update("BacklogPromoted", func(st *State) error {
		b, ok := st.BacklogItems[backlogID]
		if !ok {
			return fmt.Errorf("backlog item %s not found", backlogID)
		}
		if b.TaskID != "" {
			return fmt.Errorf("backlog item %s is already linked to task %s", backlogID, b.TaskID)
		}
		if b.ProjectID == "" {
			return errors.New("backlog item has no project")
		}
		if _, ok := st.Projects[b.ProjectID]; !ok {
			return fmt.Errorf("project %s not found", b.ProjectID)
		}
		if b.State == discovery.BacklogStateCompleted || b.State == discovery.BacklogStateCancelled {
			return fmt.Errorf("backlog item %s is %s and cannot be promoted", backlogID, b.State)
		}
		for _, depID := range b.Dependencies {
			dep, ok := st.BacklogItems[depID]
			if !ok {
				return fmt.Errorf("unknown backlog dependency %s", depID)
			}
			if dep.TaskID == "" {
				return fmt.Errorf("backlog dependency %s has no linked task yet", depID)
			}
			task.Dependencies = append(task.Dependencies, dep.TaskID)
		}
		if task.ID == "" {
			task.ID = ID("task")
		}
		task.ProjectID = b.ProjectID
		if task.Title == "" {
			task.Title = b.Title
		}
		if task.Risk == "" {
			task.Risk = b.Risk
		}
		if task.Risk == "" {
			task.Risk = "R1"
		}
		if !ValidRisk(task.Risk) {
			return fmt.Errorf("invalid task risk %q", task.Risk)
		}
		if task.Priority == 0 {
			task.Priority = b.Priority
		}
		if task.SubprojectID == "" {
			task.SubprojectID = b.AssignedSubproject
		}
		if task.Worker == "" {
			task.Worker = b.AssignedWorker
		}
		if task.Workspace == "" && workspaceRoot != "" {
			task.Workspace = filepath.Join(workspaceRoot, ".praxion", "workspaces", task.ID)
		}
		if task.State == "" {
			task.State = "DRAFT"
		}
		if task.MaxRetries == 0 {
			task.MaxRetries = 2
		}
		if ready {
			if err := Transition(&task, "READY"); err != nil {
				return err
			}
		}
		st.Tasks[task.ID] = task
		b.TaskID = task.ID
		if ready {
			b.State = discovery.BacklogStateReady
		}
		b.UpdatedAt = time.Now().UTC()
		st.BacklogItems[backlogID] = b
		created = task
		return nil
	})
	return created, err
}

// SyncBacklogForTask mirrors a linked task's terminal state onto the backlog
// item that was promoted into it (backlog item TaskID == taskID). The
// backlog item becomes COMPLETED or CANCELLED to match the task; no-op when
// no backlog item is linked to the task.
func (s Store) SyncBacklogForTask(taskID, state string) error {
	if taskID == "" {
		return nil
	}
	return s.Update("BacklogSyncedFromTask", func(st *State) error {
		now := time.Now().UTC()
		for id, b := range st.BacklogItems {
			if b.TaskID != taskID {
				continue
			}
			b.State = state
			b.UpdatedAt = now
			if state == discovery.BacklogStateCompleted {
				b.CompletedAt = &now
			}
			st.BacklogItems[id] = b
		}
		return nil
	})
}

// SyncProblemForTask mirrors a completed task outcome onto problems whose
// TaskID links them. A task that completed VERIFIED moves a linked open
// problem through the allowed lifecycle to VERIFIED (recording the linked
// evidence); an INFERRED completion moves it to RESOLVED only. A cancelled
// task leaves the problem open. Problems already terminal are untouched.
func (s Store) SyncProblemForTask(taskID, classification, evidenceID string) error {
	if taskID == "" || classification == "" {
		return nil
	}
	return s.Update("ProblemSyncedFromTask", func(st *State) error {
		now := time.Now().UTC()
		for id, pb := range st.Problems {
			if pb.TaskID != taskID {
				continue
			}
			if pb.Status == ProblemVerified || pb.Status == ProblemResolved || pb.Status == ProblemRejected || pb.Status == ProblemWontFix {
				continue
			}
			// walk the allowed lifecycle to RESOLVED (then VERIFIED if verified)
			for pb.Status != ProblemResolved {
				next := ""
				switch pb.Status {
				case ProblemDiscovered:
					next = ProblemAssessed
				case ProblemAssessed:
					next = ProblemReady
				case ProblemReady:
					next = ProblemInProgress
				case ProblemInProgress:
					next = ProblemResolved
				case ProblemBlocked:
					next = ProblemReady
				case ProblemDeferred:
					next = ProblemReady
				default:
					next = ProblemResolved
				}
				if err := TransitionProblem(&pb, next); err != nil {
					break
				}
			}
			if pb.Status == ProblemResolved {
				if pb.Resolution == "" {
					pb.Resolution = "resolved by task " + taskID
				}
				pb.ResolvedAt = &now
				if classification == "VERIFIED" && evidenceID != "" {
					pb.EvidenceRefs = append(pb.EvidenceRefs, evidenceID)
					_ = TransitionProblem(&pb, ProblemVerified)
				}
			}
			pb.UpdatedAt = now
			st.Problems[id] = pb
		}
		return nil
	})
}

// SyncProblemBlockedForTask marks a linked open problem BLOCKED when its task
// terminally fails (retries exhausted or verification failure), recording the
// failure reason. Terminal or already-blocked problems are untouched.
func (s Store) SyncProblemBlockedForTask(taskID, reason string) error {
	if taskID == "" {
		return nil
	}
	return s.Update("ProblemBlockedFromTask", func(st *State) error {
		now := time.Now().UTC()
		for id, pb := range st.Problems {
			if pb.TaskID != taskID {
				continue
			}
			if pb.Status == ProblemBlocked || pb.Status == ProblemResolved || pb.Status == ProblemVerified ||
				pb.Status == ProblemRejected || pb.Status == ProblemWontFix {
				continue
			}
			// walk to BLOCKED along allowed transitions
			for pb.Status != ProblemBlocked {
				next := ""
				switch pb.Status {
				case ProblemDiscovered:
					next = ProblemAssessed
				case ProblemAssessed:
					next = ProblemBlocked
				case ProblemReady:
					next = ProblemBlocked
				case ProblemInProgress:
					next = ProblemBlocked
				case ProblemDeferred:
					next = ProblemReady
				default:
					next = ""
				}
				if next == "" {
					break
				}
				if err := TransitionProblem(&pb, next); err != nil {
					break
				}
			}
			if pb.Status == ProblemBlocked {
				if reason != "" {
					if pb.RootCause == "" {
						pb.RootCause = reason
					} else if !strings.Contains(pb.RootCause, reason) {
						pb.RootCause = strings.TrimSpace(pb.RootCause) + "; " + reason
					}
				}
				pb.UpdatedAt = now
				st.Problems[id] = pb
			}
		}
		return nil
	})
}
