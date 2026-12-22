# 🧩 PDP — Project Decomposition & Parallelization

> **Agent Failure ≠ Task Failure.** Executors are replaceable; the logical Task and its state are authoritative.

## 🧱 Structure

| Concept | Meaning |
| :--- | :--- |
| Project | Objective, lifecycle, budget, acceptance |
| Requirement | Described need with acceptance criteria |
| Subproject | Scoped work package with contract, dependencies, integration state (`NOT_INTEGRATED`/`INTEGRATED`) |
| Task | Persistent unit of work with risk class `R0..R3`, dependencies, command or model mode |
| Evidence | Versioned, digest-fingerprinted observation attached to project/task/subproject |

## 🔗 Scheduling rules

- Readiness: project lifecycle ACTIVE, dependencies COMPLETED/CANCELLED, approval digest valid for R2/R3 (and R1..R3 in `ASSISTED_EXECUTION`).
- Tasks in a dependent subproject wait until all tasks of required subprojects complete.
- Parallel batch selection picks up to `parallelism` mutually conflict-free tasks (workspace overlap via `filepath.Separator`, resource conflicts, dependencies).
- A blocked task never blocks unrelated tasks.
- Subproject integration requires dependency integration first and PASS evidence; project acceptance requires all subprojects integrated and freezes further integration.

## 🛠️ Recovery and reliability

- Executors stamp host + pid on RUNNING.
- `praxion recover` probes liveness; dead executors are requeued with bounded retries, live executors and foreign hosts are preserved.
- Crash reconciliation checks workspace verification before deciding: verified work completes without repeating mutations.
- Retry exhaustion → `BLOCKED`, never `FAILED` for executor failures.
- Every classified failure persists a `Continuation` package on the Task.
- Worker/backlog assignment and completion are atomic journaled transactions; heartbeats are targeted updates.

## 🔍 Structural analysis

`praxion project decompose` derives subproject status from actual task state,
classifies pairwise independence (dependent, resource-coupled, workspace-coupled,
integration-coupled, independent), computes dependency-respecting integration
order and parallel start groups, and reports honest findings without inventing
subprojects.

## ✅ Acceptance

- ✅ Dependency DAG, cycle detection, conflict-aware parallel timing tests (E2)
- ✅ Crash/recovery/reassignment without duplicate mutations (E2, separate-process tests)
- ✅ Integration order, acceptance freeze, evidence requirements (E2)
- ⏳ Multi-host remote workers — 🚫 deferred, not claimed
