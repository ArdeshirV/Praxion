# Praxion

[![Go](https://img.shields.io/badge/Go-1.26%2B-00ADD8?logo=go&logoColor=white)](https://go.dev)
[![Version](https://img.shields.io/badge/version-0.22.52-4c1)](VERSION)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue)](LICENSE)
[![Platform](https://img.shields.io/badge/platform-Linux%20✓%20|%20Windows%20⏳%20|%20macOS%20⏳-8A2BE2)](#build)

> **Praxion** — Autonomous Project Engineering Framework
> Deterministic, evidence-driven project engineering: projects → requirements → tasks → execution → evidence → recovery → delivery.

## 🌟 Principles

| Principle | Meaning |
| --- | --- |
| 🧾 **UREP** | Universal Reliability Governance — no claim is verified merely because it was asserted. Evidence records level (E1–E6), outcome, and limitations. |
| 🔁 **Circular** | Continuous execution with an infrastructure-owned no-progress breaker. |
| 🧩 **PDP** | Project Decomposition & Parallelization — dependency DAGs, conflict detection, safe parallelism. |
| ⚖️ **Agent Failure ≠ Task Failure** | Executors are replaceable; the logical Task is preserved and recovered. |

Praxion turns a project objective into a structured, executable engineering process:
projects, requirements, subprojects, dependency-aware task graphs, real execution,
evidence records, recovery, and honest reporting.

### 🧭 Status legend

| Marker | Meaning |
| :---: | --- |
| ✅ | Verified by tests or reproducible evidence |
| 🟡 | Implemented / partially accepted |
| ⏳ | Not tested in this environment |
| 🚫 | Deferred / not implemented (not claimed) |


## 🔀 API-centric intelligent routing

Praxion routes model tasks by **API endpoint**, not only by model name.
Two endpoints exposing the same model keep independent performance profiles
(availability, latency, tokens, cost, task success, verified quality).

Configuration is dual-scope and resolved deterministically:

- Project-local `.praxion/apis.json` (if valid) **completely replaces** the
  system configuration.
- If absent, the system configuration is used (`$XDG_CONFIG_HOME/praxion/apis.json`;
  override with `PRAXION_SYSTEM_APIS`).
- An invalid local file is an explicit error, never a silent fallback.
- Credentials are referenced only by environment variable name
  (`api_key_env`) and never stored in `apis.json`.

Each endpoint declares `billing` (`FREE` or `PAID`). Free endpoints need no
per-task financial authorization; paid endpoints require an explicit
authorization per task and endpoint:

```
praxion api config inspect | validate [--scope system|project]
praxion api endpoints [--category C]
praxion api experience [--scope project|system] [--endpoint E] [--compare]
praxion api route [--task T] [--category C] [--capability X] [--max-cost USD]
praxion api authorize paid --project P --task T --endpoint E --max-cost USD --max-tokens N
praxion api decisions [--task T] [--limit N]
praxion api reservations [--task T]
praxion api authorizations [--task T]
```

Routing reads both project experience (`.praxion/experience/experience.db`)
and system experience (`$XDG_CONFIG_HOME/praxion/experience.db`), merged
without double counting. Missing metrics stay distinct from measured zero.
Endpoint selection prefers verified task-specific performance, is confidence-
aware for small samples, and returns an explainable decision with per-endpoint
rejection reasons. API endpoints mirror this at `/api/config`, `/api/endpoints`,
`/api/experience`, `/api/route`, `/api/authorize`, and `/api/decisions`, and `/api/authorizations`. Paid dispatches use durable per-attempt reservations (`NOT_DISPATCHED` →
`DISPATCHED` → reported/unknown outcome → reconciled): the conservative
estimate is reserved atomically before dispatch and reconciled exactly once;
unknown usage retains the estimate; crash recovery keeps outstanding
reservations conservatively accounted; failover requires its own authorization.

Task creation accepts `--category`, `--capability`, `--max-cost`, and
`--expected-tokens` (API: `category`, `capabilities`, `max_cost_usd`,
`expected_tokens`) for endpoint routing. Live provider smoke validation: a FREE OpenRouter endpoint completed a real
model task with reported tokens/latency recorded; paid endpoints without
balance returned HTTP 402 classified QUOTA without retry; a rate-limited free
endpoint returned 429 classified RATE_LIMITED with scheduled retry. Real
provider-side cache hits remain NOT_TESTED (reported `cached_tokens=0`).

## ✅ Status (v0.22.52) — what is actually implemented and verified

### ✅ Implemented and verified

- Project, requirement, subproject, and task management with deterministic,
  validated state transitions (DRAFT → READY → ASSIGNED → RUNNING →
  REVIEW_REQUIRED → INTEGRATION_REQUIRED → COMPLETED, plus WAITING/BLOCKED/
  FAILED/CANCELLED paths with bounded retries).
- **Agent Failure ≠ Task Failure:** a failed execution attempt is recorded as
  FAILED (with classification) on the execution history while the logical Task
  moves to `WAITING`; Praxion-owned recovery (not the model) decides retry
  (`WAITING → READY` with backoff/Retry-After), block on retry-budget
  exhaustion (`WAITING → BLOCKED`), or defer for durable resolution
  (`WAITING` with recorded requirement such as credential/config). The same
  logical Task resumes when the blocker is resolved; Tasks are never failed
  merely because an executor, model, provider, or verification attempt failed.
- Durable continuation packages (`core.Continuation` on the Task): every
  classified failure persists a bounded, machine-readable package (objective,
  completed work, remaining work, artifacts, acceptance criteria, partial
  output, evidence refs, next action) that survives process restarts; context
  and output-token exhaustion resume the same logical Task from the package
  with a rebuilt bounded prompt instead of resending an oversized prompt or
  accepting truncated output.
- Persistent provider circuit breaker and fallback: provider health
  (CLOSED/OPEN/HALF_OPEN, failure count, cooldown deadline, half-open probe) is
  stored in the authoritative state and shared by workers across restarts;
  `model_fallback` with optional `fallback_providers` allow-list switches to a
  capability-compatible authorized model/provider on transient/auth failures
  and records the transition in evidence; `praxion model health|reset` and
  `GET /providers/health` / `POST /providers/{id}/reset` expose operator state.
- Persistent state in SQLite (WAL, `synchronous=FULL`) with an append-only event
  journal (insert-only, enforced by triggers), checksummed snapshots, atomic
  revision-checked updates, and checkpoints.
- Dependency graph with cycle detection; planning and scheduling respect
  dependencies, priorities, and workspace/resource conflicts.
- A real local-process harness: argv execution (no shell), per-task isolated
  workspaces, minimal environment (credentials stripped), timeouts with
  process-tree kill, bounded output capture, and cancellation.
- Evidence engine: automatic E2 execution evidence, independent verification
  commands (completion is VERIFIED only when a verify command passes; otherwise
  INFERRED), manual evidence registration with source references.
- Risk governance: R2/R3 tasks require human approval of the exact task package;
  any task mutation invalidates the approval.
- Recovery: interrupted RUNNING tasks (dead executor) are detected and requeued
  with bounded retries; live executors are never force-requeued. Crash
  reconciliation inspects the actual workspace before deciding: work whose
  verify command already passes completes without repeating; partial artifacts
  are preserved; dead-worker ownership is released for reassignment
  (`Engine.ReassignTask`, REASSIGNED handoff history).
- Harness crash/timeout classification: abnormal process exits are TIMEOUT
  (retryable with backoff) or HARNESS_CRASH (workspace reconciliation required
  before retry); the Task stays WAITING preserved.
- Stream integrity: `[DONE]` marker required; sequence gaps and
  `finish_reason=length` fail classified with all received chunks preserved for
  continuation; truncated structured output never populates targets.
- Provider circuit breaker and fallback: persistent CLOSED/OPEN/HALF_OPEN
  provider health shared across workers and restarts; single half-open probe;
  Retry-After cooldown; `model_fallback` with `fallback_providers` allow-list
  records original/replacement model+provider and reason in evidence;
  `praxion model health|reset`, `GET /providers/health`,
  `POST /providers/{id}/reset`.
- No-progress termination owned by the store, not model memory.
- Project continuity (`.circular/`): human-readable context preserved across
  process boundaries; `praxion circular context|reconstruct|validate|update`
  for inspection, cross-process reconstruction, integrity validation, and
  state synchronization; interrupted execution detection and recovery.
- CLI (see below), `doctor` integrity validation, reports with explicit
  incomplete-work listings.
- Local REST API (`praxion serve`, default 127.0.0.1:7331; optional bearer
  token via PRAXION_API_TOKEN): projects, tasks, plan, executions, evidence,
  approvals, continue (with no-progress bookkeeping), journal, operating
  mode, integration/acceptance, health, and honest capabilities — all through
  the same journaled store and governance. Verified with httptest round-trips
  and live curl smoke tests.
- PDP structural decomposition analysis (`praxion project decompose`):
  derived subproject statuses from real task state, pairwise independence
  classification (dependent, resource-coupled, workspace-coupled,
  integration-coupled, independent), dependency-respecting integration order,
  parallel start groups, and honest findings (unassigned tasks, subprojects
  without tasks/contracts/acceptance). Deterministic: it analyzes existing
  structure and never invents subprojects.
- Skill manager (`praxion skill list|inspect`): Agent Skills-compatible
  discovery of `<workspace>/skills/<name>/SKILL.md` (and `.praxion/skills/`),
  strict name validation (lowercase, digits, hyphens), frontmatter parsing
  with explicit rejection of unsupported constructs, progressive disclosure
  (list reads frontmatter metadata only; inspect loads the body and lists
  scripts/references). Ships with the `praxion-workflow` example skill.
- Independent Model Router (`internal/models`, `praxion model list|inspect|route`):
  provider-agnostic profiles with capabilities, context window, cost;
  deterministic cost-aware selection with ordered fallbacks; OpenAI-compatible
  `/chat/completions` client with usage and cost accounting; secrets are read
  only from provider-configured environment variables and never stored,
  printed, or journaled. The HTTP client is verified against a simulated
  OpenAI-compatible server (httptest) — no live provider has been verified
  (no network/keys in the build environment).
- Model-mode tasks (`--mode model --prompt ... --model ... [--output path]`):
  executed through the model router; output written inside the task workspace;
  evidence recorded as E5 with token/cost accounting and explicit limitations
  (model output is never VERIFIED unless an independent verify command
  passes); project cost ceiling (`max_cost_usd`) blocks further model tasks
  with BLOCKED_BY_BUDGET.
- Provider failure classification and bounded recovery (`internal/models/failure.go`):
  router errors carry class/kind, HTTP status, parsed `Retry-After`, and
  preserved partial output. Permanent errors (auth, invalid request, policy,
  unknown model, missing credential) are never blindly retried; rate-limited and
  transient failures retry with exponential backoff and `Retry-After` cooldown
  (`next_retry_at`, shown as waiting by the planner); context-window and
  output-token exhaustion, malformed output, and budget exhaustion leave the
  task FAILED with a recovery-required reason instead of re-sending the same
  request. Verified with deterministic fake providers (httptest); live
  real-provider calls remain NOT_TESTED in this environment.
- MCP server (`praxion mcp serve`): stdio JSON-RPC 2.0 (MCP protocol
  version 2024-11-05) exposing read-only inspection tools — capabilities,
  project list, project status, task list, plan, decompose analysis,
  evidence list, journal — so external harnesses/agents can inspect Praxion
  with least privilege. No mutating operation is exposed over MCP. Verified
  by protocol-level tests and a live stdio session.
- Integration Coordinator and acceptance management (`internal/integration`,
  `praxion subproject integrate`, `praxion project validate|accept`,
  `GET /projects/{id}/validate`, `POST /projects/{id}/accept`,
  `POST /subprojects/{id}/integrate`): subproject integration requires all
  tasks completed/cancelled and PASS evidence for completed tasks, records
  E2 integration evidence; project acceptance requires every subproject
  integrated, records acceptance evidence, and stays distinct from task
  completion — never collapsed into it.
- Skill provisioning into model tasks (`--skill name[,name]`): discovered
  Agent Skills are injected verbatim into the model prompt; skill names are
  recorded in the evidence limitations (instruction delivery, not
  deterministic enforcement); a missing skill fails the task rather than
  silently running without it.
- Operating modes (§22): OBSERVE, PLAN, ASSISTED_EXECUTION,
  AUTONOMOUS_EXECUTION, RECOVERY, REVIEW, MAINTENANCE. Modes gate execution
  deterministically (OBSERVE/PLAN/REVIEW/RECOVERY permit no execution;
  ASSISTED_EXECUTION requires human approval for R1..R3; R2/R3 always need
  approval); they never weaken UREP, evidence, or risk policy. `praxion
  project mode --project P [--set MODE]`. Default: AUTONOMOUS_EXECUTION.
- Harness inspection CLI: `praxion harness list|inspect|test` reporting the
  adapter's verified capabilities and explicitly unsupported operations
  (pause, resume, streaming, persistent-session, background-execution).
- Subproject dependency gating: a task in a dependent subproject is not
  executable until all tasks of every required subproject are COMPLETED (or
  CANCELLED) — team-level prerequisites, not only task-level ones.
- Backup and restore (`praxion backup <file>`, `praxion restore <file>`):
  sqlite `.backup` to a temporary file, validated with Doctor, atomically
  renamed; restore validates the backup before use, keeps an automatic
  pre-restore copy of current state, drops stale WAL side files, and
  re-validates after the swap. Rejected backups never modify state.

- Embedded SQLite via `modernc.org/sqlite` (pure Go, no `sqlite3` binary at
  runtime): WAL, `synchronous=FULL`, busy timeout, optimistic revision-checked
  transactions, append-only journal with digest validation, validated
  `VACUUM INTO` backup/restore.
- Model-driven discovery, prioritization, decomposition and backlog
  (`internal/discovery`, `praxion discovery`, `praxion backlog`), worker
  profiles/assignments, and a model-driven Circular cycle (`praxion cycle run`).
- Project-scoped checkpoints with integrity validation and journaled atomic
  restore (`praxion checkpoint create|list|restore`, `/projects/{id}/checkpoints`,
  `/checkpoints/{id}/restore`); cross-project and corrupt checkpoints are rejected.
- Execution persistence (`executions` table) with truthful status, start/end
  timestamps preserved across updates, execution APIs (`/projects/{id}/executions`,
  `/executions/{id}`, `/executions/{id}/cancel` reaching the real task context),
  and INTERRUPTED reconciliation for dead executors.
- Concurrency-safe project budgets (`budget_usd`/`spent_usd`/`reserved_usd`):
  model tasks reserve an estimate before calling a provider and reconcile with
  provider-reported actual cost; `praxion project create --budget`,
  `praxion project budget --set`.
- Worker lifecycle: atomic load slots bounded by `max_load`, heartbeat
  staleness (`worker_stale_after`, default 10m) marking workers OFFLINE and
  releasing slots.
- Persistent problem/improvement backlog (`praxion problem add|list|get|status|update|promote|summary`,
  `/projects/{id}/problems`, `/problems/{id}`): lifecycle states with validated
  transitions, duplicate-open detection, verified-with-evidence requirement,
  reopen on regression, and per-project health summary. Model-driven discovery,
  prioritization and decomposition record provider cost into the project spend.
- Autonomous problem→task→fix: workspace inspection + allow-listed verification
  discover failing tests/markers as persistent problems; `praxion problem
  promote --autofix` (or the model-driven cycle) generates a validated
  model-proposed full-file fix (`fixer`: workspace bounds, size limit, revert
  on failed verification), verified in the workspace; Problem becomes VERIFIED.
- Backlog→task promotion (`praxion backlog promote --item ID --command ... --ready`)
  creates a dependency-linked executable task from a backlog item in one
  journaled transaction.
- Project health (`praxion project health --project P [--json]`,
  `GET /projects/{id}/health`): tasks, evidence, problems, budget posture and
  acceptance readiness; open CRITICAL problems block acceptance.

### 🚫 Not implemented (planned, not claimed)

- Remote/agent harnesses, MCP client (Praxion as client), mutating MCP tools
  (the MCP server is read-only by design), generative project decomposition
  (PDP provides manual subprojects, dependency-aware parallel scheduling, and
  deterministic structural decomposition analysis), multi-host workers.

## 🚀 Quick start

```sh
go build -o dist/praxion ./cmd/praxion   # requires Go 1.26+ (SQLite is embedded)
cd your-project-dir
praxion init
P=$(praxion project create --name myproj --objective "Ship the thing")
praxion requirement add --project $P --desc "..." --acceptance "..."
SUB=$(praxion subproject create --project $P --name backend --objective "...")
A=$(praxion task create --project $P --subproject $SUB --title "Build A" \
      --command "make build-a" --verify "make check-a" --priority 0 --ready)
B=$(praxion task create --project $P --title "Integrate B" --command "make b" --dep $A --ready)
praxion plan --project $P      # what can run now, what is blocked and why
praxion run --project $P        # execute all executable work (conflict-free, parallel)
praxion continue --project $P   # same, plus no-progress tracking
praxion report --project $P     # honest status incl. incomplete work
praxion doctor                  # storage + journal integrity
```

Commands accept the task risk class via `--risk R0..R3`; R2/R3 tasks require
`praxion task approve <id>` before they can run.

## 🖥️ CLI reference

```
praxion init [dir]                     create a workspace (.praxion/)
praxion project create|list|inspect|status|health|decompose|validate|accept|model|budget
praxion requirement add|list
praxion subproject create|list|inspect|integrate
praxion task create|list|inspect|state|approve
praxion dep add <task> --on <task>
praxion plan --project P [--json]
praxion run --project P [--dry-run] [--parallel N]
praxion continue --project P
praxion pause|stop|activate --project P
praxion recover --project P
praxion checkpoint create|list|restore [--project P] [--id ID]
praxion journal [--type T] [--n N]
praxion evidence add|list|inspect
praxion report --project P [--json]
praxion doctor
praxion circular context|reconstruct|validate|update --project P
praxion discovery run|list|prioritize|decompose --project P --model M
praxion backlog list|create|get|update|refresh|promote --project P [--budget] [--staleness] [--ttl T]
praxion workers list|create|get|heartbeat|assignments
praxion cycle run --project P [--dry-run]
praxion problem add|list|get|status|update|promote|summary --project P
praxion config validate
praxion serve [--addr 127.0.0.1:7331]
praxion skill list|inspect
praxion model list|inspect|route
praxion version
```

Task creation accepts `--mode process|model`; model tasks take `--prompt`,
`--model`, and optional `--output` (relative file inside the task workspace).
The model router is loaded from `.praxion/models.json` when present.
Model tasks accept `--skill name[,name]` to provision discovered skills into
the prompt.

Model configuration lives in `.praxion/models.json` (providers with
`base_url` + `api_key_env`, and model profiles with capabilities, context
window, and per-1K costs). Provider API keys are read from environment
variables named there; they are never stored in the workspace.

Prompt cache optimization: system/harness instructions and provisioned skills
are compiled into a deterministic stable system prefix (`prompt_stable_hash` in
evidence), separate from the dynamic user task prompt. Providers opt in to explicit
cache control with `"prompt_cache": "anthropic"` (adds `cache_control:
ephemeral` to the system block) or `"prompt_cache": "openai"` (automatic
prefix caching; no request field). Cached usage is read only when the provider
reports it (`prompt_tokens_details.cached_tokens`, or Anthropic cache-read/
creation fields); an optional `cache_cost_per_1k_in` profile price computes
cache savings. When no cache metrics are reported, none are invented. Live
provider-side cache hits are not verified without real provider credentials.

REST API (when `praxion serve` is running; set PRAXION_API_TOKEN to require
`Authorization: Bearer <token>`):

```
GET  /health                       GET  /capabilities
POST /projects                     GET  /projects
GET  /projects/{id}                GET  /projects/{id}/status
GET  /projects/{id}/tasks          GET  /projects/{id}/plan
GET  /projects/{id}/evidence
GET  /projects/{id}/decompose
GET  /projects/{id}/validate
POST /projects/{id}/accept
POST /subprojects/{id}/integrate
POST /projects/{id}/continue
GET  /projects/{id}/journal
PUT  /projects/{id}/mode
POST /evidence
POST /approvals/{id}/decision
POST /tasks                        GET  /tasks/{id}
POST /tasks/{id}/state             POST /tasks/{id}/approve
POST /executions                   GET  /evidence/{id}
```

Exit codes: `0` success, `1` error, `2` no-progress termination or usage error.

## 🏛️ Architecture

Modular monolith in Go (stdlib plus the embedded SQLite driver):

```text
Praxion/
├── cmd/praxion/            CLI entry point
├── internal/
│   ├── core/               domain types, SQLite store, journal, checkpoints, governance
│   ├── engine/             Circular execution, scheduling, evidence, recovery
│   ├── harness/            local process harness adapter
│   ├── cli/                command surface
│   ├── api/                local REST API over the same store and governance
│   ├── apirouter/          API-centric endpoint routing, dual-scope experience, paid auth
│   ├── models/             model router, prompt cache, OpenAI-compatible client
│   ├── discovery/          model-driven discovery, backlog, worker profiles
│   ├── decomposition/      PDP structural analysis (independence, order, groups)
│   ├── circular/           continuity context, reconstruction, validation
│   ├── integration/        subproject integration + project acceptance
│   ├── mcp/                MCP stdio server (read-only inspection tools)
│   ├── inspection/         workspace inspection and allow-listed verification
│   ├── fixer/              bounded model-proposed file fixes
│   └── skills/             Agent Skills discovery and provisioning
├── docs/                   architecture, governance, operations
├── circular/PLAN.md        canonical Circular engineering plan
├── skills/                 bundled example skills (praxion-workflow)
└── CHANGELOG.md · VERSION · LICENSE
```

- **Storage**: single SQLite database; state is a JSON document versioned by
  revision; every mutation appends a checksummed journal event in the same
  transaction (optimistic concurrency, retried on conflict). Journal is
  insert-only by trigger. Checkpoints snapshot state atomically.
- **Governance is deterministic**: a model (or user) can recommend transitions,
  but only the validated state machine, dependency graph, approval digests, and
  risk policy decide — and they decide in code, not in prose.

## 🧪 Verification

- `go test ./...` — unit and integration tests: state machine matrix, store
  roundtrip + journal integrity + doctor, cycle detection, readiness gating
  (dependency, approval, lifecycle), conflict detection, execution pipeline,
  bounded retry, dependency ordering, blocked-vs-independent execution,
  no-progress termination and reset, recovery (dead pid requeued, live pid
  preserved), harness (success/nonzero/timeout/output-cap/cancellation/env),
  and timing evidence that independent tasks really overlap (2×0.5s in
  <0.9s wall) while conflicting workspaces serialize (>=1.0s); harness
  adapter contract verified through a fake Harness implementation; store
  optimistic-concurrency stress test (24 concurrent writers, no lost
  updates, consistent journal).
- End-to-end CLI workflow verified on Linux/amd64 (see docs/operations/runbook.md).

## 📦 Build

```sh
make build      # dist/praxion
make test       # go test ./...
make vet        # go vet
make dist       # cross-build linux/windows (amd64, arm64) — see known limitations
```

Runtime dependency: none beyond the Go toolchain at build time — the SQLite
driver is embedded (`modernc.org/sqlite`). Windows support compiles but is
not verified on this machine.

## 📚 Documentation

- `README.md.fa` — Persian edition of this README.
- `docs/architecture/overview.md` — architecture and ADRs.
- `docs/architecture/api-router.md` — API-centric router configuration, experience, authorization, selection, interfaces.
- `docs/governance/urep.md` — evidence levels, classifications, acceptance states.
- `docs/governance/circular.md` — continuous execution, continuity, model-driven cycle.
- `docs/governance/pdp.md` — decomposition, parallel scheduling, recovery, worker lifecycle.
- `docs/operations/runbook.md` — operations, recovery, known limitations.

## ⚖️ License

Apache License 2.0 — see `LICENSE`.
