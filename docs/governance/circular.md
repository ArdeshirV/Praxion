# 🔁 Circular — Continuous Execution

> Implementation notes. One `praxion continue` = one persisted execution cycle.

## 📋 Contents

- [Cycle](#-cycle)
- [No-progress termination](#-no-progress-termination)
- [Lifecycle states](#-lifecycle-states-per-project)
- [Project continuity](#-project-continuity-circular)
- [Model-driven Circular](#-model-driven-circular)
- [Limits](#-what-remains-outside-the-deterministic-core)


## 🌀 Cycle

One `praxion continue` = one execution cycle:

1. Load persisted state (never rely on conversational memory).
2. Compute the deterministic plan: executable tasks (lifecycle ACTIVE, command
   present, dependencies COMPLETED, approval satisfied for R2/R3), in priority
   order; blocked/waiting tasks with reasons.
3. Dispatch a conflict-free batch (up to `--parallel`, default 2) — independent
   work continues even while other tasks are blocked or failed.
4. Record evidence and state transitions in the journal.
5. Repeat until nothing is executable.

## 🛑 No-progress termination

Termination is recorded with `stop_reason` and a deterministic
`stop_fingerprint` over the project's meaningful state (requirements, problems,
tasks, evidence, subprojects, workspace, model, progress). An unchanged
`continue` stays stopped and bounded. If the fingerprint changes (new
requirement/problem/task/evidence, workspace or model change), the next
`continue` reopens the project (`ACTIVE`, counter reset) and records
`resume_reason` and `resumed_at`; `praxion activate --project P` remains an
explicit manual reset. Provenance persists across restarts.


The counter lives in the store (`no_progress` on the project), incremented only
by `praxion continue` when a cycle produced no meaningful progress (no task
completion). It resets when:

- a cycle completes tasks (progress increased), or
- the user issues any other praxion command (per the Circular specification,
  any command other than the exact continuation).

After `no_progress_threshold` (default 10) consecutive no-progress continues,
the lifecycle stops itself: development → STOPPED, execution → TERMINATED, with
all state preserved and a report printed. `continue` on a STOPPED project is
refused until a different command resets the counter. External interruptions
(crashes, power loss) are handled by `praxion recover`, not by the counter.

## 🔄 Lifecycle states (per project)

- `continuous_development`: ACTIVE / PAUSED / STOPPED (`pause`, `stop`, `activate`)
- `execution_status`: WAITING / TERMINATED
- progress counters: `progress` (completed work units), `no_progress`,
  `last_progress`.

## 💾 Project Continuity (`.circular/`)

Since v0.16.0, Praxion maintains a human-readable continuity context in
`.circular/context.json` that preserves project state across process boundaries.
This enables recovery and continuation without depending on conversational memory.

### 📦 Continuity Context

The context stores:
- Project objective, status, current milestone
- Architectural decisions with rationale
- Plan summary (task counts, priorities)
- Blockers and risks
- Evidence references (last 50)
- Recovery information (checkpoint revision, journal sequence, interrupted tasks)

### 🔍 Context Reconstruction

A new process reconstructs full project context by:
1. Loading circular context (`.circular/context.json`)
2. Loading authoritative SQLite state
3. Reading journal tail (last 20 entries)
4. Loading checkpoints
5. Inspecting actual workspace state
6. Reconciling all sources and detecting inconsistencies
7. Determining next actionable step

### 🖥️ CLI Commands

- `praxion circular context` — display current continuity context
- `praxion circular reconstruct --project <id> [--save]` — full reconstruction
- `praxion circular validate --project <id>` — integrity check across layers
- `praxion circular update --project <id>` — sync context from current state

### ♻️ Interrupted Execution Recovery

- `praxion recover --project <id>` detects RUNNING tasks whose executor
  process no longer exists and requeues them for bounded retry
- Tasks with live executors or foreign hosts are preserved
- Recovery is deterministic, idempotent, and auditable

### ✅ Consistency Validation

`praxion circular validate` reconciles:
- Circular context ↔ SQLite state (project ID, task counts)
- Journal sequence continuity and digest integrity
- State/journal revision match
- Checkpoint availability
- Interrupted task detection

Reports all inconsistencies explicitly; never silently selects one source.

## 🤖 Model-driven Circular

`praxion discovery run|list|prioritize|decompose` and `praxion cycle run`
connect the Model Router to the deterministic backbone: discovery items are
proposed by a model, validated and reconciled (lexical/word-overlap dedup
against existing tasks and backlog), persisted with project identity, given
priorities, and converted to backlog items. `RunModelDrivenCycle` reconstructs
state, triggers discovery when the backlog is empty or stale (TTL), prioritizes,
runs the normal conflict-aware execution cycle, and updates the circular
context. Models propose; the store remains authoritative.

## 🚫 What remains outside the deterministic core

Remote/multi-host harness adapters and generative project decomposition beyond
the structural PDP analysis are not implemented and are not claimed. Product
reassessment is driven by the operator through `discovery`/`backlog`/`report`
and is not an autonomous background loop.


## Resumption and reassessment (0.22.67)

A changed stop fingerprint triggers `ReassessProject`:
- requirements/problems with an explicit execution command are materialized
  once into linked READY Tasks;
- eligibility is evaluated as if execution were resumed;
- if no task is actionable the project stays STOPPED with the reassessment
  reason; only actionable work reopens execution (`resumed` + reason).
The persisted `reassess_result`, `stop_reason`, `resume_reason` and
`last_reassess_at` are visible in `praxion project status` / `health` and
`POST /projects/{id}/reassess`. ACCEPTED projects short-circuit Continue.
The fingerprint is semantic: executor runtime fields and repeated identical
evidence do not count as progress.
