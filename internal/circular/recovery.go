// Package circular implements project continuity and recovery.
package circular

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"praxion/internal/core"
)

// Reconstruction is the result of reconstructing project context for a new session.
type Reconstruction struct {
	Context         *Context         `json:"context"`
	State           core.State       `json:"state"`
	Revision        int              `json:"revision"`
	JournalTail     []JournalEntry   `json:"journal_tail"`
	Checkpoints     []CheckpointInfo `json:"checkpoints"`
	WorkspaceState  WorkspaceState   `json:"workspace_state"`
	Inconsistencies []string         `json:"inconsistencies,omitempty"`
	NextAction      string           `json:"next_action,omitempty"`
}

// JournalEntry is a simplified journal entry for context.
type JournalEntry struct {
	Seq    int    `json:"seq"`
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	At     string `json:"at"`
	Digest string `json:"digest"`
}

// CheckpointInfo summarizes a checkpoint.
type CheckpointInfo struct {
	ID       string `json:"id"`
	Revision int    `json:"revision"`
	Digest   string `json:"digest"`
	At       string `json:"at"`
}

// WorkspaceState captures the actual filesystem state.
type WorkspaceState struct {
	HasWorkspace   bool     `json:"has_workspace"`
	DBExists       bool     `json:"db_exists"`
	DBSize         int64    `json:"db_size"`
	ConfigFiles    []string `json:"config_files"`
	ModifiedFiles  []string `json:"modified_files,omitempty"`
	UntrackedFiles []string `json:"untracked_files,omitempty"`
	GitStatus      string   `json:"git_status,omitempty"`
	GitHead        string   `json:"git_head,omitempty"`
}

// ReconstructContext loads and reconciles all continuity sources for a new session.
func ReconstructContext(workspaceRoot, projectID string) (*Reconstruction, error) {
	rec := &Reconstruction{}

	// 1. Load circular context
	ctx, err := LoadContext(workspaceRoot)
	if err != nil {
		return nil, fmt.Errorf("load circular context: %w", err)
	}
	if ctx == nil {
		// Create a minimal context from state if available
		ctx = &Context{Version: "1.0"}
	}
	rec.Context = ctx

	// 2. Load authoritative SQLite state
	store := core.Store{Path: filepath.Join(workspaceRoot, ".praxion", "praxion.db")}
	st, rev, err := store.Load()
	if err != nil {
		rec.Inconsistencies = append(rec.Inconsistencies, fmt.Sprintf("SQLite load failed: %v", err))
	} else {
		rec.State = st
		rec.Revision = rev
		// Update context from state if we have a valid project
		if rec.Context != nil && st.Projects != nil {
			rec.Context.UpdateFromState(st, projectID)
		}
	}

	// 3. Load journal tail (last 20 entries)
	journalData, err := store.Journal()
	if err != nil {
		rec.Inconsistencies = append(rec.Inconsistencies, fmt.Sprintf("journal load failed: %v", err))
	} else {
		rec.JournalTail = parseJournalTail(journalData, 20)
	}

	// 4. Load checkpoints
	rec.Checkpoints, err = loadCheckpoints(store)
	if err != nil {
		rec.Inconsistencies = append(rec.Inconsistencies, fmt.Sprintf("checkpoints load failed: %v", err))
	}

	// 5. Inspect actual workspace
	rec.WorkspaceState = inspectWorkspace(workspaceRoot)

	// 6. Reconcile and detect inconsistencies
	reconcile(rec, projectID, workspaceRoot)

	// 7. Determine next action
	rec.NextAction = determineNextAction(rec, projectID)

	return rec, nil
}

// parseJournalTail parses the last N journal entries.
func parseJournalTail(data []byte, n int) []JournalEntry {
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	var entries []JournalEntry
	for _, l := range lines {
		if l == "" {
			continue
		}
		var e JournalEntry
		if err := json.Unmarshal([]byte(l), &e); err == nil {
			entries = append(entries, e)
		}
	}
	return entries
}

// loadCheckpoints loads all checkpoints from the store.
func loadCheckpoints(store core.Store) ([]CheckpointInfo, error) {
	db, err := store.OpenDB()
	if err != nil {
		return nil, err
	}
	defer db.Close()

	rows, err := db.Query("SELECT id, revision, digest, at FROM checkpoints ORDER BY revision DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var checkpoints []CheckpointInfo
	for rows.Next() {
		var c CheckpointInfo
		if err := rows.Scan(&c.ID, &c.Revision, &c.Digest, &c.At); err != nil {
			continue
		}
		checkpoints = append(checkpoints, c)
	}
	return checkpoints, rows.Err()
}

// inspectWorkspace inspects the actual filesystem state.
func inspectWorkspace(workspaceRoot string) WorkspaceState {
	ws := WorkspaceState{}
	praxionDir := filepath.Join(workspaceRoot, ".praxion")

	if fi, err := os.Stat(praxionDir); err == nil && fi.IsDir() {
		ws.HasWorkspace = true
		dbPath := filepath.Join(praxionDir, "praxion.db")
		if fi, err := os.Stat(dbPath); err == nil {
			ws.DBExists = true
			ws.DBSize = fi.Size()
		}
		// List config files
		files, _ := os.ReadDir(praxionDir)
		for _, f := range files {
			if !f.IsDir() {
				ws.ConfigFiles = append(ws.ConfigFiles, f.Name())
			}
		}
	}

	// Check git status if available
	gitDir := filepath.Join(workspaceRoot, ".git")
	if fi, err := os.Stat(gitDir); err == nil && fi.IsDir() {
		// Could run git status here but keep it simple
		ws.GitStatus = "available"
	}

	return ws
}

// reconcile compares all sources and identifies inconsistencies.
func reconcile(rec *Reconstruction, projectID, workspaceRoot string) {
	if rec.Context == nil || rec.State.Projects == nil {
		return
	}

	p, ok := rec.State.Projects[projectID]
	if !ok {
		rec.Inconsistencies = append(rec.Inconsistencies, fmt.Sprintf("project %s not found in SQLite state", projectID))
		return
	}

	// Check context project ID matches
	if rec.Context.ProjectID != "" && rec.Context.ProjectID != p.ID {
		rec.Inconsistencies = append(rec.Inconsistencies,
			fmt.Sprintf("circular context project_id (%s) != SQLite project ID (%s)", rec.Context.ProjectID, p.ID))
	}

	// Check no-progress counter
	if rec.Context.Recovery.LastKnownState != "" {
		// Could parse and compare but keep simple for now
	}

	// Check for interrupted tasks (RUNNING state)
	var interrupted []string
	for _, t := range rec.State.Tasks {
		if t.ProjectID == projectID && t.State == "RUNNING" {
			interrupted = append(interrupted, t.ID)
		}
	}
	if len(interrupted) > 0 {
		rec.Inconsistencies = append(rec.Inconsistencies,
			fmt.Sprintf("%d task(s) in RUNNING state (may be interrupted): %v", len(interrupted), interrupted))
		rec.Context.Recovery.InterruptedTasks = interrupted
	}

	// Update recovery info
	rec.Context.Recovery.LastCheckpointRevision = rec.Revision
	if len(rec.JournalTail) > 0 {
		rec.Context.Recovery.LastJournalSeq = rec.JournalTail[len(rec.JournalTail)-1].Seq
	}
	rec.Context.Recovery.LastKnownState = fmt.Sprintf("rev=%d tasks=%d evidence=%d",
		rec.Revision, len(rec.State.Tasks), len(rec.State.Evidence))
	// Read-only reconstruction: callers persist explicitly (circular update
	// or --save). validate/reconstruct must not mutate continuity files.
}

// determineNextAction analyzes the reconstruction and suggests the next action.
func determineNextAction(rec *Reconstruction, projectID string) string {
	if rec.Context == nil {
		return "initialize: run 'praxion init' and create project"
	}

	p, ok := rec.State.Projects[projectID]
	if !ok {
		return "create project: run 'praxion project create ...'"
	}

	if p.Development == "STOPPED" {
		return "resume: run 'praxion activate --project <id>' to reset no-progress counter"
	}

	// Check for interrupted tasks
	if len(rec.Context.Recovery.InterruptedTasks) > 0 {
		return "recover: run 'praxion recover --project <id>' to reconcile interrupted executions"
	}

	// Check for blocked tasks
	// Use a simple heuristic: if there are READY tasks, we can continue
	hasReady := false
	for _, t := range rec.State.Tasks {
		if t.ProjectID == projectID && t.State == "READY" {
			hasReady = true
			break
		}
	}
	if hasReady {
		return "continue: run 'praxion continue --project <id>' to execute next tasks"
	}

	// Check for blocked tasks
	hasBlocked := false
	for _, t := range rec.State.Tasks {
		if t.ProjectID == projectID && (t.State == "BLOCKED" || t.State == "FAILED") {
			hasBlocked = true
			break
		}
	}
	if hasBlocked {
		return "inspect: run 'praxion plan --project <id>' to see blocked tasks and reasons"
	}

	// No executable work: surface the persistent problem backlog, critical
	// problems first, so continuation addresses real defects rather than idling.
	var critical, open int
	for _, pb := range rec.State.Problems {
		if pb.ProjectID != projectID {
			continue
		}
		if pb.Status == core.ProblemResolved || pb.Status == core.ProblemVerified || pb.Status == core.ProblemRejected || pb.Status == core.ProblemWontFix {
			continue
		}
		open++
		if strings.EqualFold(pb.Severity, "CRITICAL") {
			critical++
		}
	}
	if critical > 0 {
		return fmt.Sprintf("problems: %d critical open problem(s); run 'praxion problem list --project %s --open'", critical, projectID)
	}
	if open > 0 {
		return fmt.Sprintf("problems: %d open problem(s); run 'praxion problem list --project %s --open'", open, projectID)
	}

	return "plan: run 'praxion plan --project <id>' to see current status"
}

// FormatReconstruction returns a human-readable reconstruction summary.
func FormatReconstruction(rec *Reconstruction) string {
	var sb strings.Builder
	sb.WriteString("=== PRAXION CONTINUITY RECONSTRUCTION ===\n")
	sb.WriteString(fmt.Sprintf("Workspace: %v\n", rec.WorkspaceState.HasWorkspace))
	if rec.WorkspaceState.DBExists {
		sb.WriteString(fmt.Sprintf("DB Size: %d bytes\n", rec.WorkspaceState.DBSize))
	}
	sb.WriteString(fmt.Sprintf("Revision: %d\n", rec.Revision))
	sb.WriteString(fmt.Sprintf("Journal entries (tail): %d\n", len(rec.JournalTail)))
	sb.WriteString(fmt.Sprintf("Checkpoints: %d\n", len(rec.Checkpoints)))

	if rec.Context != nil {
		sb.WriteString("\n--- Circular Context ---\n")
		sb.WriteString(rec.Context.Format())
	}

	if len(rec.Inconsistencies) > 0 {
		sb.WriteString("\n--- INCONSISTENCIES ---\n")
		for _, inc := range rec.Inconsistencies {
			sb.WriteString(fmt.Sprintf("  ! %s\n", inc))
		}
	}

	sb.WriteString(fmt.Sprintf("\nNext Action: %s\n", rec.NextAction))
	return sb.String()
}

// SaveReconstruction saves the reconstruction for debugging/auditing.
func SaveReconstruction(workspaceRoot string, rec *Reconstruction) error {
	dir := filepath.Join(workspaceRoot, DirName, "reconstructions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	filename := fmt.Sprintf("reconstruction_%s.json", time.Now().UTC().Format("20060102T150405Z"))
	path := filepath.Join(dir, filename)
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}
