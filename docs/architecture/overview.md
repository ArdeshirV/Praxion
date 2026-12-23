# 🏛️ Architecture Overview

> **Praxion** is a modular monolith in Go: deterministic governance + evidence-first execution.
> Legend: ✅ verified · 🟡 implemented/partial · ⏳ not tested · 🚫 deferred

## 🗺️ Contents

- [ADRs](#-decisions-adrs-condensed)
- [Execution pipeline](#-execution-pipeline)
- [Recovery](#-recovery)
- [Extension points](#-extension-points)
- [Prompt cache](#-prompt-cache-optimization)
- [API-centric router](#-api-centric-intelligent-router)


## 📐 Decisions (ADRs, condensed)

**ADR-001 — Modular monolith in Go.**
Logical subsystems (core, engine, harness, models, discovery, decomposition,
circular, integration, mcp, skills, api, cli) are separate packages with
explicit ownership boundaries; the only external module dependency is the
embedded SQLite driver. No microservices.

**ADR-002 — Embedded SQLite via `modernc.org/sqlite` (pure Go).**
The store uses the modernc embedded driver through `database/sql`, with WAL,
`synchronous=FULL`, a busy timeout and immediate write transactions. No
`sqlite3` binary is required at runtime. Every state mutation is a single
transaction that appends a checksummed journal event and advances a revision
counter (optimistic concurrency; conflicts retried). The journal is
insert-only, enforced by SQLite triggers. The schema is applied idempotently
(at `Init` and on executions access) with additive column migrations for
existing databases.

**ADR-003 — State as a versioned document + append-only journal.**
State (projects, requirements, subprojects, tasks, evidence, discovery
items, backlog items, worker profiles, assignments) is one JSON document keyed
by revision. Each journal event stores the post-change snapshot
and its SHA-256 digest. `doctor` replays the journal, verifies digests and
sequence continuity, and confirms the state revision equals the journal length.
Checkpoints atomically snapshot state rows inside a transaction.

**ADR-004 — Local process harness first.**
The first harness executes real argv commands (no shell) in per-task isolated
workspaces with a minimal environment (PATH/HOME/TMPDIR only; credentials
stripped), timeouts enforced by process-group kill, bounded (64 KiB) combined
output capture, and cooperative cancellation. Capabilities are reported as
verified only; pause/resume/streaming are absent and never assumed.

**ADR-005 — Deterministic governance in code.**
Task state transitions go through a fixed state machine; the dependency graph is
validated (cycle detection) on every mutation; readiness requires lifecycle
ACTIVE, a command, completed dependencies, and (for R2/R3) a human approval
digest over the exact task package. Concurrency safety requires mutually
conflict-free workspaces/resources, enforced by the scheduler's batch selection.

## ⚙️ Execution pipeline

READY → ASSIGNED → RUNNING → (execute via harness) → evidence recorded (E2,
PASS/FAIL, output, exit code, limitations) → REVIEW_REQUIRED →
INTEGRATION_REQUIRED (independent verify command if provided; completion is
VERIFIED only on verify PASS, else INFERRED) → COMPLETED.

**Agent Failure ≠ Task Failure.** A failed execution attempt never marks the
logical Task `FAILED`. The attempt is recorded as FAILED with its classified
failure kind on the execution history, and the Task moves to `WAITING` (or
`BLOCKED` when the retry budget is exhausted). Praxion-owned recovery decides:
transient retryable failures requeue `WAITING → READY` with exponential
backoff and `Retry-After` cooldown (`next_retry_at`, shown as waiting by the
planner); permanent failures (AUTH, CREDENTIAL_MISSING, INVALID_REQUEST,
POLICY, UNKNOWN_MODEL) stay `WAITING` with the exact recovery requirement and
are never blind-retried; non-retryable transient failures (CONTEXT_EXHAUSTED,
OUTPUT_LIMIT, TRUNCATED, MALFORMED, QUOTA/budget) stay `WAITING` for recovery.
A durable `Continuation` package is persisted on the Task for every classified
failure; context/output exhaustion resumes the same Task from that package with
a rebuilt bounded prompt. Verification failure also moves to `WAITING`.

**Provider resilience.** Provider health (CLOSED/OPEN/HALF_OPEN, failure count,
cooldown, half-open probe) is persisted in state and shared by workers across
restarts. `model_fallback` selects a capability-compatible authorized
alternative model/provider and records the transition in evidence.

## 🛠️ Recovery

Executors stamp host+pid on RUNNING. `praxion recover` probes actual process
liveness: dead executors are requeued (BLOCKED → READY, retries incremented,
BLOCKED preserved for human review when retries are exhausted); live executors
and foreign hosts are never force-requeued.

## 🔌 Extension points

- Harness: implement the `harness.Harness` interface for remote/agent adapters.
- Storage: replace `core.Store` transport with an embedded SQLite driver when
  module access is available; the transactional/journal semantics stay.
- Model routing, MCP, skills, PDP auto-decomposition: to be added as adapters
  around the deterministic core; none are claimed today.


## 🧠 Prompt cache optimization

`internal/models/prompt.go` compiles stable system/harness/skill components
into a deterministic prefix (sorted, deduplicated, hashed) separate from the
dynamic task prompt. `Provider.PromptCache` selects explicit Anthropic
`cache_control` or OpenAI automatic prefix caching; usage parsing records
provider-reported cached tokens and computes cache-adjusted cost only when
metrics and `cache_cost_per_1k_in` are present. Unreported metrics stay zero. Anthropic usage totals input as uncached +
cache creation + cache read; only cache reads receive the discounted
`cache_cost_per_1k_in` price.

## 🔀 API-centric intelligent router

`internal/apirouter` evaluates API endpoints independently of model names and
uses an OpenAI-compatible call per endpoint. `config.go` resolves project
`.praxion/apis.json` over system `apis.json` (hard error on invalid local
config). `store.go` persists append-only per-endpoint observations and paid
authorizations in separate project and system SQLite stores with
`UNIQUE(scope, execution_id, endpoint_id)` duplicate protection.
`router.go` filters deterministically (capabilities, context, category, cost
ceiling, paid authorization), merges project and system experience without
double counting, applies confidence-aware scoring over verified task-specific
performance, and returns explainable candidates. The engine records HTTP,
latency, token, cost and outcome observations to both scopes and supports
bounded failover across eligible endpoints without repeating completed work.
Recent outcomes are tracked separately in a rolling window; degradation versus
the historical rate lowers the score and is reported in candidate reasons.
Paid authorizations enforce both cost and estimated-token limits at selection
and immediately before dispatch.


## Inspection findings lifecycle

Workspace inspection is a bounded lexical scanner (not a language parser) over
product source files, skipping docs/tests/vendored/build/secret paths. It
tracks quoted strings, escaped quotes, backtick raw strings (including
multi-line) and block comments; unsupported constructs are treated
conservatively. Historical marker findings can be re-evaluated against current
content with `praxion inspect reeval --project P` (or
`POST /projects/{id}/inspect/reeval`). Demonstrated false positives transition
to the `SUPERSEDED` state with an explicit reason and evidence reference;
genuine findings stay active; unreproducible locations remain unchanged
(absence of reproduction is not evidence of false positive). Re-evaluation is
idempotent and preserves original records.


## Execution containment and evidence dependencies

`validateTaskWorkspace` runs at the execution boundary: task workspaces are
rejected when empty, the filesystem root, or outside an explicitly configured
project workspace after symlink canonicalization; nothing executes there.
Tasks support `evidence_dependencies`: readiness requires the referenced
same-project task to have verified PASS evidence, not merely COMPLETED state.
Requirement/problem materialization creates the task and links the source in
one journaled transaction, so concurrent or interrupted runs create at most
one task.
