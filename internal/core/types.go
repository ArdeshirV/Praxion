package core

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"praxion/internal/discovery"
)

const Version = "0.22.76"

type Project struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	Objective    string  `json:"objective"`
	Domain       string  `json:"domain"`
	CreatedAt    string  `json:"created_at"`
	Mode         string  `json:"mode"` // operating mode, see core.OperatingModes
	Mission      string  `json:"initial_mission"`
	Development  string  `json:"continuous_development"`
	Acceptance   string  `json:"project_acceptance"`
	Execution    string  `json:"execution_status"`
	Workspace    string  `json:"workspace,omitempty"`    // inspected project source directory
	Model        string  `json:"model,omitempty"`        // default model for model-driven operations
	BudgetUSD    float64 `json:"budget_usd,omitempty"`   // 0 = unbounded
	SpentUSD     float64 `json:"spent_usd,omitempty"`    // reconciled actual model cost
	ReservedUSD  float64 `json:"reserved_usd,omitempty"` // in-flight reservations
	NoProgress   int     `json:"no_progress"`
	Progress     int     `json:"progress"`
	LastProgress int     `json:"last_progress"`
	// No-progress termination provenance: exact stopping reason and a
	// deterministic fingerprint of project state at stop time. A later
	// Continue whose fingerprint differs (new requirement, problem, task,
	// evidence, changed workspace) reopens controlled execution and records
	// why it resumed. Unchanged state stays terminated.
	StopReason      string     `json:"stop_reason,omitempty"`
	StopFingerprint string     `json:"stop_fingerprint,omitempty"`
	ResumeReason    string     `json:"resume_reason,omitempty"`
	ResumedAt       *time.Time `json:"resumed_at,omitempty"`
	LastReassessAt  *time.Time `json:"last_reassess_at,omitempty"`
	ReassessResult  string     `json:"reassess_result,omitempty"`
}
type Requirement struct {
	ID          string   `json:"id"`
	ProjectID   string   `json:"project_id"`
	Description string   `json:"description"`
	Acceptance  string   `json:"acceptance"`
	Command     []string `json:"command,omitempty"`
	Verify      []string `json:"verify,omitempty"`
	TaskID      string   `json:"task_id,omitempty"`
}
type Subproject struct {
	ID           string   `json:"id"`
	ProjectID    string   `json:"project_id"`
	Name         string   `json:"name"`
	Objective    string   `json:"objective"`
	Scope        string   `json:"scope"`
	Exclusions   string   `json:"exclusions"`
	Contract     string   `json:"contract"`
	Acceptance   string   `json:"acceptance"`
	Dependencies []string `json:"dependencies"`
	Resources    []string `json:"resources"`
	Integration  string   `json:"integration"`
}
type Task struct {
	ID                   string        `json:"id"`
	ProjectID            string        `json:"project_id"`
	SubprojectID         string        `json:"subproject_id"`
	Title                string        `json:"title"`
	State                string        `json:"state"`
	Risk                 string        `json:"risk"`
	Workspace            string        `json:"workspace"`
	Reason               string        `json:"reason"`
	Worker               string        `json:"worker"`
	Model                string        `json:"model"`
	Category             string        `json:"category,omitempty"`
	Capabilities         []string      `json:"capabilities,omitempty"`
	MaxCostUSD           float64       `json:"max_cost_usd,omitempty"`
	ExpectedTokens       int           `json:"expected_tokens,omitempty"`
	Mode                 string        `json:"mode"` // process (default) or model
	Prompt               string        `json:"prompt"`
	SkillNames           []string      `json:"skill_names,omitempty"`
	OutputPath           string        `json:"output_path"`
	Command              []string      `json:"command"`
	Verify               []string      `json:"verify"`
	Dependencies         []string      `json:"dependencies"`
	EvidenceDependencies []string      `json:"evidence_dependencies,omitempty"`
	Resources            []string      `json:"resources"`
	Priority             int           `json:"priority"`
	TimeoutSeconds       int           `json:"timeout_seconds"`
	Retries              int           `json:"retries"`
	MaxRetries           int           `json:"max_retries"`
	FailureKind          string        `json:"failure_kind,omitempty"`
	RetryAfterSecs       int           `json:"retry_after_secs,omitempty"`
	NextRetryAt          *time.Time    `json:"next_retry_at,omitempty"`
	Continuation         *Continuation `json:"continuation,omitempty"`
	Pid                  int           `json:"pid"`
	Host                 string        `json:"host"`
	Heartbeat            string        `json:"heartbeat"`
	ApprovedDigest       string        `json:"approved_digest"`
}
type Evidence struct {
	ID             string    `json:"id"`
	ProjectID      string    `json:"project_id"`
	SubprojectID   string    `json:"subproject_id,omitempty"`
	TaskID         string    `json:"task_id"`
	Claim          string    `json:"claim"`
	Source         string    `json:"source"`
	Level          string    `json:"level"`
	Classification string    `json:"classification"`
	Outcome        string    `json:"outcome"`
	Output         string    `json:"output"`
	ExitCode       int       `json:"exit_code"`
	Environment    string    `json:"environment"`
	Limitations    string    `json:"limitations"`
	CostUSD        float64   `json:"cost_usd,omitempty"`
	Tokens         int       `json:"tokens,omitempty"`
	Digest         string    `json:"digest"`
	At             time.Time `json:"at"`
}

type Execution struct {
	ID          string     `json:"id"`
	ProjectID   string     `json:"project_id"`
	TaskID      string     `json:"task_id"`
	WorkerID    string     `json:"worker_id,omitempty"`
	HarnessID   string     `json:"harness_id,omitempty"`
	ModelID     string     `json:"model_id,omitempty"`
	Status      string     `json:"status"` // READY, RUNNING, COMPLETED, FAILED, CANCELLED, INTERRUPTED, RECOVERING
	StartedAt   time.Time  `json:"started_at"`
	EndedAt     *time.Time `json:"ended_at,omitempty"`
	Result      string     `json:"result,omitempty"`
	Error       string     `json:"error,omitempty"`
	FailureKind string     `json:"failure_kind,omitempty"` // classified attempt failure (AUTH, RATE_LIMITED, ...)
	EvidenceID  string     `json:"evidence_id,omitempty"`
	Command     []string   `json:"command,omitempty"`
	Output      string     `json:"output,omitempty"`
	ExitCode    int        `json:"exit_code,omitempty"`
}

// Continuation is the bounded, machine-readable package that lets another
// Agent or a restarted Praxion process resume the same logical Task without
// the previous Agent's conversational memory. It never contains secrets.
type Continuation struct {
	TaskID                    string    `json:"task_id"`
	ProjectID                 string    `json:"project_id"`
	Objective                 string    `json:"objective"`
	Mode                      string    `json:"mode,omitempty"`
	Workspace                 string    `json:"workspace,omitempty"`
	Acceptance                []string  `json:"acceptance,omitempty"`
	Completed                 []string  `json:"completed,omitempty"`
	Remaining                 []string  `json:"remaining,omitempty"`
	Artifacts                 []string  `json:"artifacts,omitempty"`
	EvidenceRefs              []string  `json:"evidence_refs,omitempty"`
	Attempts                  int       `json:"attempts"`
	FailureKind               string    `json:"failure_kind,omitempty"`
	PartialOutput             string    `json:"partial_output,omitempty"`
	Uncertainty               string    `json:"uncertainty,omitempty"`
	BudgetSpentUSD            float64   `json:"budget_spent_usd,omitempty"`
	SecurityConstraints       string    `json:"security_constraints,omitempty"`
	AuthorizationRequirements string    `json:"authorization_requirements,omitempty"`
	NextAction                string    `json:"next_action"`
	UpdatedAt                 time.Time `json:"updated_at"`
}

// Problem is a persistent, structured problem/improvement record. It is the
// authoritative backlog of defects, missing functionality, risks and
// improvements; it survives process restarts and is not owned by model context.
type Problem struct {
	ID             string     `json:"id"`
	ProjectID      string     `json:"project_id"`
	Title          string     `json:"title"`
	Description    string     `json:"description,omitempty"`
	Category       string     `json:"category,omitempty"` // defect, missing_feature, risk, improvement, performance, documentation, security
	Origin         string     `json:"origin,omitempty"`   // manual, discovery, review, crash, test
	Component      string     `json:"component,omitempty"`
	Severity       string     `json:"severity,omitempty"` // LOW, MEDIUM, HIGH, CRITICAL
	Priority       int        `json:"priority,omitempty"`
	Risk           string     `json:"risk,omitempty"` // R0..R3
	EvidenceRefs   []string   `json:"evidence_refs,omitempty"`
	Reproducible   string     `json:"reproducible,omitempty"`
	RootCause      string     `json:"root_cause,omitempty"`
	Resolution     string     `json:"resolution,omitempty"`
	Acceptance     string     `json:"acceptance,omitempty"`
	TaskID         string     `json:"task_id,omitempty"`
	Command        []string   `json:"command,omitempty"`
	Verify         []string   `json:"verify,omitempty"`
	AssignedWorker string     `json:"assigned_worker,omitempty"`
	Status         string     `json:"status"` // DISCOVERED, ASSESSED, READY, IN_PROGRESS, BLOCKED, RESOLVED, VERIFIED, REJECTED, DEFERRED, WONT_FIX
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
	ResolvedAt     *time.Time `json:"resolved_at,omitempty"`
}

const (
	ProblemDiscovered = "DISCOVERED"
	ProblemAssessed   = "ASSESSED"
	ProblemReady      = "READY"
	ProblemInProgress = "IN_PROGRESS"
	ProblemBlocked    = "BLOCKED"
	ProblemResolved   = "RESOLVED"
	ProblemVerified   = "VERIFIED"
	ProblemRejected   = "REJECTED"
	ProblemDeferred   = "DEFERRED"
	ProblemWontFix    = "WONT_FIX"
	ProblemSuperseded = "SUPERSEDED"
)

var problemTransitions = map[string][]string{
	ProblemDiscovered: {ProblemAssessed, ProblemReady, ProblemRejected, ProblemDeferred, ProblemWontFix, ProblemSuperseded},
	ProblemAssessed:   {ProblemReady, ProblemInProgress, ProblemBlocked, ProblemRejected, ProblemDeferred, ProblemWontFix, ProblemSuperseded},
	ProblemReady:      {ProblemInProgress, ProblemBlocked, ProblemDeferred, ProblemWontFix, ProblemSuperseded},
	ProblemInProgress: {ProblemResolved, ProblemBlocked, ProblemDeferred, ProblemSuperseded},
	ProblemBlocked:    {ProblemReady, ProblemInProgress, ProblemDeferred, ProblemWontFix, ProblemSuperseded},
	ProblemResolved:   {ProblemVerified, ProblemReopened()},
	ProblemVerified:   {ProblemReopened()},
	ProblemDeferred:   {ProblemReady, ProblemInProgress, ProblemWontFix},
	ProblemRejected:   {ProblemReady},
	ProblemWontFix:    {ProblemReady},
	ProblemSuperseded: {ProblemReady},
}

// ProblemReopened is the state used when a resolved/verified problem regresses.
func ProblemReopened() string { return "READY" }

// ValidateProblem normalizes and checks problem risk and severity so a
// malformed risk string cannot bypass R2/R3 approval when promoted to a task.
func ValidateProblem(p *Problem) error {
	p.Risk = strings.ToUpper(strings.TrimSpace(p.Risk))
	if p.Risk == "" {
		p.Risk = "R1"
	}
	if !ValidRisk(p.Risk) {
		return fmt.Errorf("invalid problem risk %q (expected R0..R3)", p.Risk)
	}
	p.Severity = strings.ToUpper(strings.TrimSpace(p.Severity))
	if p.Severity == "" {
		p.Severity = "MEDIUM"
	}
	switch p.Severity {
	case "LOW", "MEDIUM", "HIGH", "CRITICAL":
	default:
		return fmt.Errorf("invalid problem severity %q (expected LOW, MEDIUM, HIGH, CRITICAL)", p.Severity)
	}
	return nil
}

// TransitionProblem moves a problem to a new status when the transition is
// allowed by the lifecycle. RESOLVED requires the problem to have been
// in-progress; VERIFIED is only reachable from RESOLVED (acceptance evidence is
// recorded by the caller).
func TransitionProblem(p *Problem, to string) error {
	for _, allowed := range problemTransitions[p.Status] {
		if allowed == to {
			p.Status = to
			return nil
		}
	}
	return fmt.Errorf("invalid problem transition %s to %s", p.Status, to)
}

type State struct {
	Projects       map[string]Project
	Requirements   map[string]Requirement
	Subprojects    map[string]Subproject
	Tasks          map[string]Task
	Evidence       map[string]Evidence
	DiscoveryItems map[string]discovery.DiscoveryItem
	BacklogItems   map[string]discovery.BacklogItem
	WorkerProfiles map[string]discovery.WorkerProfile
	Assignments    map[string]discovery.Assignment
	Executions     map[string]Execution
	Problems       map[string]Problem
	Providers      map[string]ProviderHealth
}

// ProviderHealth is the persisted circuit-breaker state for one model
// provider. It survives process restarts and is shared by all workers through
// the authoritative state store.
type ProviderHealth struct {
	Provider            string     `json:"provider"`
	State               string     `json:"state"` // CLOSED, OPEN, HALF_OPEN
	ConsecutiveFailures int        `json:"consecutive_failures"`
	CooldownUntil       *time.Time `json:"cooldown_until,omitempty"`
	OpenedAt            *time.Time `json:"opened_at,omitempty"`
	HalfOpenProbeAt     *time.Time `json:"half_open_probe_at,omitempty"`
	LastFailureKind     string     `json:"last_failure_kind,omitempty"`
	LastFailureAt       *time.Time `json:"last_failure_at,omitempty"`
	LastSuccessAt       *time.Time `json:"last_success_at,omitempty"`
}

func NewState() State {
	return State{
		Projects:       map[string]Project{},
		Requirements:   map[string]Requirement{},
		Subprojects:    map[string]Subproject{},
		Tasks:          map[string]Task{},
		Evidence:       map[string]Evidence{},
		DiscoveryItems: map[string]discovery.DiscoveryItem{},
		BacklogItems:   map[string]discovery.BacklogItem{},
		WorkerProfiles: map[string]discovery.WorkerProfile{},
		Assignments:    map[string]discovery.Assignment{},
		Executions:     map[string]Execution{},
		Problems:       map[string]Problem{},
		Providers:      map[string]ProviderHealth{},
	}
}
func ID(prefix string) string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return prefix + "_" + hex.EncodeToString(b)
}
