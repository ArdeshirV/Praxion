# Changelog

## 0.22.9 — 2026-12-21

### Verified — live real-provider autonomous engineering acceptance
- Live model completion achieved with OpenRouter `recursive/flint-v1.1:free`
  (`praxion model chat`: "OK", tokens_in=7 tokens_out=42 latency ~20.9s).
- Real model-driven cycle on a disposable Go project with an undisclosed defect
  (`Mul(a,b) = a+b`, failing test, no seeded Problem/Task, fresh workspace via
  real CLI binary):
  - model discovery timed out (read response body context deadline exceeded)
    and was classified TIMEOUT; the cycle continued deterministically (0.21.8);
  - deterministic inspection + verification created Problem
    `Verification command fails: go test ./...` (HIGH, defect);
  - autofix Task generated autonomously, executed through the real Model Router
    against the live provider, validated edit applied to `calc.go`
    (`return a * b`), independent `go test ./...` verification PASSED
    (task COMPLETED VERIFIED), Problem VERIFIED;
  - a second real cycle made no changes and repeated no completed work
    (1 COMPLETED, problem VERIFIED open=0).
- No secrets were stored or printed: probe workspace used only `api_key_env`
  names; temporary configs removed from the repository workspace.

## 0.22.8 — 2026-12-21

### Fixed — HTTP 402 / insufficient balance classification
- HTTP 402 Payment Required and bodies containing `insufficient_balance`,
  `insufficient balance`, or `balance` are now classified QUOTA
  (non-retryable transient, recovery required) instead of INVALID_REQUEST.
  Found via a real provider call (DeepSeek returned HTTP 402
  `insufficient_balance_error` for a real chat request).
- Test `TestInsufficientBalanceClassifiedQuota`.

### Verified — live provider probing (real credentials from environment, values never stored/printed)
- `praxion model probe deepseek`: reachable, 2 models discovered (real chat
  returned HTTP 402 insufficient balance -> classified QUOTA after fix).
- `praxion model probe openrouter`: reachable, 451 models discovered; real chats
  exercised HTTP 400 (tool-only model -> INVALID_REQUEST), HTTP 429 (upstream
  rate limit -> RATE_LIMITED), HTTP 503 (provider overloaded ->
  PROVIDER_UNAVAILABLE), and output-token truncation detection
  (`maximum output tokens reached before completion`).
- `praxion model probe gemini`: reachable, 75 models discovered; real chat
  exercised HTTP 404 unknown/retired model -> UNKNOWN_MODEL and HTTP 503 high
  demand -> PROVIDER_UNAVAILABLE.
- No successful live model completion was obtained (DeepSeek balance empty,
  OpenRouter/Gemini free/selected models temporarily unavailable), so
  live model-driven end-to-end acceptance remains NOT_TESTED; error
  classification, discovery, and probe are VERIFIED against live endpoints.
- Probe config `.praxion/models.json` was temporary and removed (gitignored;
  contained only env var names, no secrets).

## 0.22.7 — 2026-12-21

### Added — worker disappearance acceptance (separate process, both directions)
- `TestSeparateProcessWorkerDiesBeforeMutation`: executor dies before the
  mutation completes; a new Praxion process detects the dead executor, sees
  verify fails in the workspace, resets the task for reassignment, and runs the
  mutation exactly once to completion.
- Existing `TestSeparateProcessRestartContinuity` covers the after-mutation
  case: verify already passes, task completes without repeating the mutation.
- Cross-compilation verified: `GOOS=windows` and `GOOS=darwin` both build
  (runtime still not verified on this machine).

## 0.22.6 — 2026-12-21

### Added — separate-process restart acceptance
- `TestSeparateProcessRestartContinuity` (cmd/praxion): builds the real praxion
  binary, runs process A which starts a task, SIGKILLs the Praxion process
  group mid-execution, starts process B on the same persisted workspace, and
  proves state reconstruction, completion, and that the mutating command ran
  exactly once (single side-effect line).
- Crash reconciliation now completes a task whose workspace verification
  already passes (completed-before-death): REVIEW_REQUIRED -> INTEGRATION_REQUIRED
  -> COMPLETED with truthful VERIFIED E2 evidence; the mutating command is not
  re-run and the task is advanced to a final state the cycle recognizes.
- Fixed missing state write in the crash-recovered completion transitions.

## 0.22.5 — 2026-12-21

### Verified
- Concurrent recovery (4 parallel Recover calls) requeues a crashed task
  exactly once via CAS state updates; recovery never executes task commands.
- Test TestConcurrentRecoverDoesNotDuplicateExecution.

## 0.22.4 — 2026-12-21

### Fixed — worker disappearance
- RunOnce marks stale workers OFFLINE before dispatch so cycles do not route
  work to disappeared workers.
- Stuck ASSIGNED tasks (transient state inside executeTask; crash between
  transitions or dead worker) are reconciled at cycle start: released via
  BLOCKED -> READY with ownership cleared for reassignment; foreign-host tasks
  are left untouched.
- Worker slot claim failure during dispatch releases the task from the dead
  worker instead of leaving it stuck ASSIGNED.
- Tests: worker disappearance releases task and proceeds via reassignment.

## 0.22.3 — 2026-12-21

### Added — remaining model-resilience acceptance coverage
- Connection loss before provider processing classified CONNECTION; malformed
  structured output classified MALFORMED non-retryable and never populates the
  target; truncated structured output keeps partial content.
- Tests cover acceptance matrix items 12, 13 (connection before/after
  processing), 17 (malformed structured output).

## 0.22.2 — 2026-12-21

### Added — harness crash reconciliation and continuation security fields
- Harness executions that die abnormally (ExitCode -1 with error) are classified
  TIMEOUT (retryable with backoff) or HARNESS_CRASH (non-retryable: workspace
  reconciliation required before retry); the Task stays WAITING preserved.
- Continuation packages carry security constraints and authorization
  requirements (risk class unchanged; approval digest invalidated by task
  change; no secrets in packages).
- Tests: harness crash preserves task without blind retry.

## 0.22.1 — 2026-12-21

### Added — worker reassignment and handoff history
- Crash recovery releases dead-worker ownership (`task.Worker = ""`) so the
  scheduler dispatches to another compatible worker instead of reusing it.
- `Engine.ReassignTask` moves one logical Task's ownership to the lowest-load
  compatible available worker, records the handoff as a REASSIGNED execution
  with from/to and reason, and never creates a duplicate logical Task. When no
  compatible worker exists the Task is preserved unchanged with the error.
- Tests: ownership transfer without duplicate; no-worker failure preserves task.

## 0.22.0 — 2026-12-21

### Added — crash reconciliation with workspace evidence
- `Engine.Recover` now reconciles actual workspace evidence before deciding the
  fate of a RUNNING task whose executor died: when the task's verify command
  already passes (work completed before the crash), the task completes via
  REVIEW_REQUIRED without re-running non-idempotent work; otherwise the task is
  preserved with its partial artifacts, uncertain side effects recorded in the
  reason, and recovered BLOCKED -> READY for bounded retry.
- Partial workspace artifacts are never discarded; reconciliation only
  observes (read-only verify) and never re-runs mutating work.
- Tests: partial work preserved across crash; completed-before-crash detected
  without repeat.

## 0.21.9 — 2026-12-21

### Added — stream integrity and completeness verification
- `ChatStream` tracks the final `[DONE]` marker, per-choice sequence indexes and
  received chunks. A stream that ends without `[DONE]` fails classified
  TRUNCATED/UNKNOWN with all received chunks preserved on `Failure.Partial`; a
  sequence gap (missing or repeated indexes) fails classified even when
  `[DONE]` and a terminal finish_reason arrived; `finish_reason=length` carries
  the assembled partial content for continuation. Completion is only accepted
  when the marker, no gap, and no output-limit truncation all hold.
- Tests: missing final marker preserves partial; sequence gap detection.

## 0.21.8 — 2026-12-21

### Fixed
- `RunModelDrivenCycle` aborted the whole cycle when model discovery failed.
  A model/provider failure no longer terminates the cycle: deterministic
  workspace inspection, verification, problem promotion and execution proceed
  with a logged warning, so independent authorized work continues.

### Added
- End-to-end acceptance test
  `TestAutonomousDefectFixWithFailureAndRestartRecovery`: fresh Go project with
  an undisclosed logic defect, no seeded Problem/Task; provider unavailable ->
  discovery continues deterministically, Problem and autofix Task generated
  autonomously, Task preserved `WAITING` with `PROVIDER_UNAVAILABLE`; restart
  with a fresh Engine on the same persisted state, circuit reset, same logical
  Task completes, fix independently verified, Problem VERIFIED, no duplicate
  Task, later cycle does not repeat completed work.
- Architecture and operations docs updated for Agent Failure ≠ Task Failure,
  WAITING/continuation states, provider circuit breaker and recovery runbook.

## 0.21.7 — 2026-12-21

### Added — persistent provider circuit breaker and model/provider fallback
- `core.ProviderHealth` persisted in state (`providers`): CLOSED/OPEN/HALF_OPEN,
  consecutive failures, cooldown deadline, opened/half-open timestamps, last
  failure kind, last success; survives process restarts and is shared by all
  workers.
- `internal/engine/breaker.go`: `StoreBreaker` implements `models.Breaker` via
  atomic CAS state updates (concurrent workers cannot bypass a cooldown or both
  claim a half-open probe); exponential cooldown extended by Retry-After;
  auth/credential/quota failures open immediately; success closes the circuit;
  `Engine.ResetProviderHealth` closes after an external blocker is resolved.
- `Models.Breaker` port and `MemoryBreaker` default; `Router.Chat` and
  `Router.StructuredOutput` check the breaker before dispatch and record
  success/failure; circuit-denied calls fail as PROVIDER_UNAVAILABLE without a
  network request.
- `Router.Compatible` selects deterministic fallback models (capability
  superset, context window >= original, different model, provider allowed by
  caller, circuit permitting). `runModelTask` with `model_fallback` enabled
  switches to an authorized compatible model/provider on rate-limit, 5xx,
  connection/timeout, auth/credential missing, malformed or unknown-model
  failures; request/policy/context failures are never routed around. The
  provider/model transition is recorded in evidence (`model_requested`,
  `model_used`, `fallback: original=... reason=... replacement=... provider=...`).
- `model_fallback` / `fallback_providers` config fields (config.json).
- CLI `praxion model health [provider]`, `praxion model reset <provider>`;
  REST `GET /providers/health`, `POST /providers/{id}/reset`.
- Tests: persistent breaker across restart, half-open single probe, threshold
  opening, provider fallback transition evidence, fallback authorization
  allow-list rejection, auth failure falling back to an authorized provider.

## 0.21.6 — 2026-12-21

### Added — durable continuation and context/output recovery
- `core.Continuation` persisted on the Task (`continuation` JSON): objective,
  mode, workspace, acceptance criteria, completed evidence claims, remaining
  work, workspace artifacts, evidence refs, attempts, failure kind, bounded
  partial output (max 2000 chars), uncertainty, budget spent, next action,
  updated_at. Secrets are never included.
- `internal/engine/continuation.go`: builds the continuation package from
  persisted state on every classified failure; `continuationPrompt` rebuilds a
  bounded prompt from the package; model tasks resume from the continuation
  package (not the oversized original prompt) after CONTEXT_EXHAUSTED,
  OUTPUT_LIMIT, or TRUNCATED and when a task previously produced partial output.
- Truncated output is never written as a deliverable; partial content is
  preserved for continuation.
- Tests: `TestContextExhaustionRecoversViaContinuationPackage`,
  `TestOutputTruncationRecoversFromPreservedPartial`.

## 0.21.5 — 2026-12-21

### Changed — Agent Failure ≠ Task Failure (architectural correction)
- A failed execution attempt no longer transitions the logical Task to terminal
  `FAILED`. The attempt is recorded as FAILED (with its classification) and the
  Task moves to `WAITING` (new state, transitions `WAITING -> READY | BLOCKED |
  CANCELLED`), preserving identity, progress, retry count and evidence.
- New Praxion-owned recovery decision (`internal/engine/recovery.go`):
  - Permanent failures (AUTH, CREDENTIAL_MISSING, INVALID_REQUEST, POLICY,
    UNKNOWN_MODEL, CANCELLED) are not blind-retried; the Task stays `WAITING`
    with the exact recovery requirement recorded (e.g. "waiting for valid
    credential or authorized provider") and resumes via `WAITING -> READY`
    when the blocker is resolved.
  - Non-retryable transient failures (CONTEXT_EXHAUSTED, OUTPUT_LIMIT,
    TRUNCATED, MALFORMED, QUOTA/budget) stay `WAITING` with
    "recovery required before retry"; the same request is not resent.
  - Retryable transient failures (RATE_LIMITED, SERVER_ERROR,
    PROVIDER_UNAVAILABLE, CONNECTION, TIMEOUT, NO_CHOICES) are requeued
    `WAITING -> READY` with backoff and Retry-After cooldown while retry
    budget remains.
  - Retry budget exhaustion moves the Task to `BLOCKED` (preserved for
    intervention), never `FAILED`.
- Verification failure after independent verify command also moves the Task
  to `WAITING` (Task-level evidence, not proof of impossibility).
- `core.Execution` gains persisted `failure_kind` (schema migration via
  `addColumnIfMissing`); each attempt keeps its classification and history.
- CLI project status and Circular/discovery/decomposition summaries include
  `WAITING` tasks; `TaskReport` outcomes are now `WAITING`/`RETRYING`/
  `BLOCKED`/`COMPLETED` (FAILED no longer emitted for attempt failures).
- Tests: `TestAuthFailurePreservesTaskAndRecoversAfterCredentialFix`,
  `TestInvalidRequestDoesNotBlindRetryTaskRemainsRecoverable`,
  `TestContextExhaustionKeepsTaskRecoverable`; existing retry/exhaustion
  tests updated to assert BLOCKED/WAITING preservation instead of FAILED.

## 0.21.4 — 2026-12-21

### Added
- Provider failure classification in the Model Router (`internal/models/failure.go`):
  structured `*Failure` errors carrying class (PERMANENT/TRANSIENT/UNKNOWN),
  kind (AUTH, INVALID_REQUEST, POLICY, UNKNOWN_MODEL, RATE_LIMITED, QUOTA,
  SERVER_ERROR, PROVIDER_UNAVAILABLE, CONNECTION, TIMEOUT, CONTEXT_EXHAUSTED,
  OUTPUT_LIMIT, TRUNCATED, MALFORMED, NO_CHOICES, CANCELLED, CREDENTIAL_MISSING,
  UNKNOWN), HTTP status, `Retry-After`, and preserved partial content. Accessible
  through `models.AsFailure(err)`; existing error text formats are unchanged.
- HTTP 401/403/404/400/422 are classified permanent; 429/408/5xx transient with
  `Retry-After` captured from headers; provider error bodies override kind
  (`context_length_exceeded`, `rate_limit`, `insufficient_quota`, `policy`,
  `invalid_api_key`).
- Request-side context-window pre-check in `Chat` (refuses a payload over the
  model context window with CONTEXT_EXHAUSTED instead of dispatching it).
- Truncation detection: `finish_reason=length` in `Chat`/`StructuredOutput`
  fails as OUTPUT_LIMIT with partial content preserved; `ChatStream` surfaces
  TRUNCATED after delivering valid chunks; interrupted streams surface
  CONNECTION with `Retryable=false`.
- Task fields `failure_kind`, `retry_after_secs`, `next_retry_at` persisted on
  the task record; `ComputePlan` lists cooldown tasks as waiting (not executable).

### Fixed
- Harness/task retry loop blind-retried permanent provider failures (e.g. invalid
  API key) up to `max_retries`. Permanent kinds are now recorded FAILED without
  requeue; non-retryable transient kinds (context/output exhaustion, truncated,
  malformed, quota/budget) leave the task FAILED with a recovery-required reason
  instead of repeating the same request.
- Rate-limited tasks honour `Retry-After` and exponential backoff before the
  next attempt; budget exhaustion (`BLOCKED_BY_BUDGET`) is classified QUOTA and
  not retried.
- Tests: `internal/models/failure_test.go` (status/body classification,
  Retry-After, partial preservation, stream truncation, connection loss),
  `internal/engine/resilience_test.go` (permanent no-retry, rate-limit cooldown,
  budget no-retry).

## 0.21.3 — 2026-12-20

### Fixed
- `RunModelDrivenCycle` with `dry_run` was not read-only: it still called the
  model (spending budget) and persisted discovery/backlog problems. A dry run
  is now a true read-only preview (no model calls, no state mutation) that
  reports the currently executable tasks; `praxion cycle run --dry-run` and
  `POST /projects/{id}/cycle {"dry_run":true}` are now safe to run repeatedly.
- Test `TestModelDrivenDryRunIsReadOnly`.

## 0.21.2 — 2026-12-20

### Added
- Autofix recovery precheck: before calling the model, an autofix task runs
  its verification command in the workspace. If it already passes (a previous
  interrupted attempt left the fix applied), the task completes VERIFIED
  without a new model call and without reverting the partial fix.
- Test `TestAutofixPrecheckAcceptsAlreadyFixedWorkspace`.

## 0.21.1 — 2026-12-20

### Fixed
- Autofix could edit test files (or `tests/`/`testdata`/`__tests__`) to make
  verification pass — test gaming. `fixer.Validate` now rejects edits whose
  target is a test file.
- Autonomous auto-promotion (`AutoPromoteProblems`) now only promotes
  evidence-backed defects or HIGH/CRITICAL findings; LOW technical-debt TODO
  markers are no longer turned into automatic source edits.

### Added
- Tests: test-file edit rejection; auto-promotion skips low markers and
  promotes HIGH defects.

## 0.21.0 — 2026-12-20

### Added
- Autonomous problem → task generation and model-proposed fixes:
  - `internal/fixer`: validated full-file edit applier (workspace boundary,
    existing text targets, size/count limits, no secrets, atomic write with
    in-memory revert).
  - `models.Router.ProposeFix` (structured `{rationale, edits[]}` proposal).
  - `Task.Mode = "autofix"`: the engine asks the model for full-file edits,
    validates/applies them via `fixer`, runs the task's verification command in
    the workspace, reverts all edits when verification fails, and records E2
    PASS evidence (VERIFIED) on success. Risk/approval rules unchanged.
  - `Engine.AutoPromoteProblems`: unresolved inspection-origin problems become
    READY autofix tasks using an allow-listed workspace verification command,
    when the project has a workspace and model.
  - `RunModelDrivenCycle` now runs deterministic inspection + allow-listed
    verification and promotes findings autonomously before executing.
  - CLI `praxion problem promote --autofix [--model M] [--prompt P] [--verify V]`;
    API `POST /problems/{id}/promote` accepts `autofix`, `model`, `prompt`.
- Core acceptance test `TestAutonomousUndisclosedDefectEndToEnd`: undisclosed
  Go defect (no TODO marker, no seeded Problem/Task) → failing-test detection
  → persisted Problem → generated Task → model fix validated/applied/verified →
  Problem VERIFIED → second cycle does not repeat completed work.
- Tests: autofix apply/verify, autofix revert on failed verification, fixer
  workspace safety.

### Verified
- Live CLI with a deterministic fake provider: `cycle run` on a Go project with
  `Mul` returning `a+b` → task COMPLETED VERIFIED, `calc.go` fixed to `a*b`,
  problem VERIFIED, `go test ./...` PASS; new-process reconstruction and
  continue confirmed no repeated work.
- `go test ./... -count=1` PASS (13 packages).

## 0.20.9 — 2026-12-20

### Added
- `praxion run|continue --verify` and `Config.VerifyWorkspace`: at cycle start
  the workspace is inspected and the allow-listed verification command is run;
  failing verification becomes a HIGH defect problem. Live verified: failing Go
  test discovered by `run --verify` and visible in circular context.

## 0.20.8 — 2026-12-20

### Added
- Verification-driven defect discovery: `inspection.Verify` runs an
  allow-listed suggested command (`go test ./...`, `go build ./...`,
  `make test`) in the workspace with bounded timeout/output; `Engine.VerifyWorkspace`
  records a HIGH defect problem when it fails.
- CLI `praxion project verify-workspace --project P [--json]`; API
  `POST /projects/{id}/verify-workspace`.
- Live verified: sample Go project with a failing test → `FAIL go test ./...`,
  problem `Verification command fails: go test ./...` (HIGH) persisted.

## 0.20.7 — 2026-12-20

### Fixed
- `praxion continue` printed the project's stale progress value; it now prints
  the progress after the cycle (`ContinueResult.Progress`).
- `praxion continue --dry-run` incremented the persistent no-progress counter
  and could terminate the project; a dry run now only previews and does not
  touch the counter.

## 0.20.6 — 2026-12-20

### Fixed
- Plain `RunOnce` (used by `praxion run`, `praxion continue`, API
  `/executions`, `/continue`) now refreshes `.circular/context.json` from the
  resulting state on every non-dry-run cycle; previously only the model-driven
  cycle updated it, so plain runs left `.circular/` stale. The model-driven
  cycle no longer double-updates.

## 0.20.5 — 2026-12-20

### Added
- `praxion serve` handles SIGINT/SIGTERM with `http.Server.Shutdown` (5s
  timeout) and reports "praxion API stopped"; live verified, process exits
  cleanly after `health=200`.

## 0.20.4 — 2026-12-20

### Added
- CLI `run` and `continue` now handle SIGINT/SIGTERM via `signal.NotifyContext`:
  the running task context is cancelled, the local harness terminates its
  process group, and the task/execution are recorded truthfully as CANCELLED
  (no retry). Live verified: SIGINT during `praxion run` → task CANCELLED
  "cancelled by user", `doctor` healthy.

## 0.20.3 — 2026-12-20

### Added
- Deterministic workspace inspection now runs automatically at the start of
  every `RunOnce` cycle when the project has a configured workspace: new
  findings are persisted as deduplicated persistent problems. Problem discovery
  therefore works without a model.
- Test `TestRunOnceInspectsWorkspaceWithoutModel` (persist + no duplicates).

## 0.20.2 — 2026-12-20

### Added
- Test `TestDecomposeBacklogItemPersistsGraph` verifying a model decomposition
  recommendation is persisted as subprojects with their dependency graph.

## 0.20.1 — 2026-12-20

### Added
- Generative decomposition validation: a model's subproject recommendation is
  validated before persistence (non-empty unique names, dependency targets
  exist, no self-dependencies, no dependency cycles) and all subprojects plus
  their dependency graph are persisted in one journaled transaction. Invalid
  recommendations are rejected without partial writes; dependencies from the
  recommendation are stored as subproject IDs.

## 0.20.0 — 2026-12-20

### Added
- Real workspace inspection (`internal/inspection`): bounded deterministic scan
  of a project's source directory — file inventory, languages, build files,
  test files, TODO/FIXME/HACK/XXX/BUG markers, suggested verification
  commands, and derived findings. Never reads secret files, dependency caches
  or binaries; bounded file count/size.
- `Project.Workspace`; `praxion project create --workspace DIR`;
  `praxion project inspect-workspace --project P [--json]`;
  `POST /projects/{id}/inspect`; `PUT /projects/{id}` (objective, model,
  budget_usd, workspace).
- Engine `InspectWorkspace` persists new findings as persistent problems
  (`origin=inspection`, deduplicated against open problems).
- Model-driven discovery now includes workspace inspection observations.
- End-to-end real demonstration: a Go project with a genuine defect
  (`Add` returned `a-b`) → project created with `--workspace` → inspection →
  problem persisted → task executed via local harness → `go test ./...` PASS →
  problem VERIFIED with evidence → new-process reconstruction and continue
  confirmed completed work was not repeated.

### Changed
- Version 0.20.0.

## 0.19.17 — 2026-12-20

### Fixed
- Fresh-workspace model bootstrap: `praxion model key <ENV>` and
  `praxion model setup-local` failed with "no model configuration" because the
  router was loaded before dispatching them (chicken-and-egg on a new
  workspace). Both now run before the router is loaded; `setup-local` then
  writes models.json and reports discovered models.

### Added
- Test `TestCapabilitiesIncludesCycle`.

### Notes
- Real-provider model-driven cycle could not be re-verified this session: the
  local OpenAI-compatible gateway at 127.0.0.1:4000 returned HTTP 503
  (all providers cooling down / exhausted) — external provider state, not a
  Praxion defect; earlier cycles were verified against fake providers.

## 0.19.16 — 2026-12-20

### Added
- REST parity for the model-driven cycle: `POST /projects/{id}/cycle`
  (`{"dry_run": bool}`) runs `RunModelDrivenCycle` — discovery when the
  backlog is empty/stale, prioritization, execution, circular context update.
  Advertised in `/capabilities` as `cycle`.

### Fixed
- `RunModelDrivenCycle` no longer fails with "requires Router" for projects
  that have no default model configured: it falls back to an ordinary
  `RunOnce` cycle. A router is required only when a project model is set.

## 0.19.15 — 2026-12-20

### Fixed
- Project/global model budget is now enforced **before** discovery,
  prioritization and decomposition model calls (`checkModelBudget`), not only
  in the model-driven cycle: an exhausted budget refuses the call with
  `BLOCKED_BY_BUDGET` instead of spending first and recording cost afterwards.

## 0.19.14 — 2026-12-20

### Fixed
- Model cost was double-counted: discovery/prioritize/decompose recorded
  provider cost both into `Project.SpentUSD` and per-item `ModelCostUSD`, and
  `getTotalModelCost` summed items plus spent. `SpentUSD` is now the single
  authoritative spend ledger; per-item cost is attribution only. Model tasks
  without a project budget now also record actual spend in the ledger.
- `runModelTask` global ceiling compares against project spent (was comparing
  the budget value to the ceiling).

### Removed
- Dead `projectCost` helper (superseded by the project spend ledger).

## 0.19.13 — 2026-12-20

### Fixed
- `RunModelDrivenCycle` no longer creates duplicate backlog items: it ran
  `DiscoverAndPersist` (which already reconciles and persists accepted items as
  backlog with the stale TTL and model cost) and then reconciled/converted the
  same items again. The cycle now relies on `DiscoverAndPersist` for persistence
  and proceeds to prioritization and execution.
- Discovery items now have their provider cost attributed before they are
  persisted (previously saved with zero cost and updated only in memory).
- Discovery backlog items now carry `LastDiscoveryAt`, `DiscoveryTTL=24h`,
  `ModelCostUSD` and `ModelTokens`.

### Added
- Integration test `TestRunModelDrivenCycleDiscoveryToExecution` covering
  discovery → reconcile → backlog → prioritization → problem mirroring.

## 0.19.12 — 2026-12-20

### Added
- MCP read-only `praxion_project_status` now includes the persistent problem
  summary alongside task states, evidence outcomes and incomplete work, so an
  external agent can see open/critical problems through MCP.

## 0.19.11 — 2026-12-20

### Fixed
- A project with no recorded tasks is no longer considered ready for
  acceptance and cannot be accepted. `ValidateProject` adds the finding
  "project has no recorded tasks; acceptance requires completed, evidenced
  work". Previously an empty brand-new project validated as ready and could be
  ACCEPTED.

## 0.19.10 — 2026-12-20

### Security
- Bearer-token auth comparison now uses `crypto/subtle.ConstantTimeCompare`
  to avoid a timing oracle on the API token.

## 0.19.9 — 2026-12-20

### Added
- Project status now exposes the persistent problem summary in both API
  (`GET /projects/{id}/status` → `problems`) and CLI (`praxion project status`).

### Verified
- `go test -race ./internal/core/... ./internal/engine/...` passes (no data races).

## 0.19.8 — 2026-12-20

### Added
- Circular reconstruction's next-action now surfaces the persistent problem
  backlog when no executable work remains: open CRITICAL problems are reported
  first with the `praxion problem list --open` command hint.

## 0.19.7 — 2026-12-20

### Added
- Accepted model discoveries are mirrored into the persistent problem backlog
  (`Origin=discovery`, severity from impact, risk class mapped LOW→R1/MEDIUM→R2/HIGH→R3,
  acceptance criteria joined, evidence refs preserved); the generated backlog
  item links back via `problem_id`.
- `DiscoverAndPersist` updates the Circular continuity context (milestone
  reflects added backlog items) instead of a no-op.

### Fixed
- Discovery reconciliation no longer rejects every item when an existing task
  or backlog item has an empty title (substring match with `""` matched all);
  empty titles are never similar to a non-empty title.

## 0.19.6 — 2026-12-20

### Fixed
- A problem whose promoted task fails terminally (retries exhausted or
  verification failure) is moved to BLOCKED with the failure reason recorded
  in its root cause; terminal or already-blocked problems are untouched and
  repeated syncs do not duplicate the reason.

## 0.19.5 — 2026-12-20

### Fixed
- A problem promoted to a task now advances with the task's outcome:
  `Store.SyncProblemForTask` moves a linked open problem through the allowed
  lifecycle to RESOLVED (INFERRED completion) or VERIFIED with the linked
  evidence reference (VERIFIED completion). Cancelled tasks leave the problem
  open; already-terminal problems are untouched.

## 0.19.4 — 2026-12-20

### Added
- Circular continuity context now carries the persistent problem summary
  (`Problems: total/open/critical-open/by-status`), rendered in
  `praxion circular context` and reconstructed output so problems survive
  cross-process recovery as portable human-readable context.

## 0.19.3 — 2026-12-20

### Fixed
- Backlog items promoted to tasks now move to READY (when `--ready`) and their
  state is synced from the linked task: COMPLETED/CANCELLED on task
  completion/cancellation, BLOCKED when a task exhausts retries in FAILED.
  Previously a promoted backlog item stayed BACKLOG after the task completed.
- `Store.SyncBacklogForTask(taskID, state)` mirrors terminal task state onto the
  linked backlog item (no-op when no backlog item is linked).

## 0.19.2 — 2026-12-20

### Added
- Backlog→task promotion (`Store.PromoteBacklogItem`, `praxion backlog promote
  --project P --item ID --command ... --verify ... [--subproject S] [--ready]`,
  `POST /projects/{id}/backlog/{item_id}/promote`): one journaled transaction
  creates a linked task inheriting title/priority/risk, resolves backlog
  dependencies to the linked task IDs (rejecting dependencies without a linked
  task), refuses double promotion and completed/cancelled items, and records
  `task_id` on the backlog item.

## 0.19.1 — 2026-12-20

### Added
- Project health summary `integration.ComputeHealth`: task states, incomplete
  and blocked tasks, evidence outcomes, persistent problem summary, budget
  posture (budget/spent/reserved/remaining/exhausted) and acceptance readiness.
- CLI `praxion project health --project P [--json]`; API
  `GET /projects/{id}/health`.

### Fixed
- Open CRITICAL problems now block acceptance readiness/acceptance
  (`ValidateProject`), preventing a project with a known critical defect from
  being accepted.

## 0.19.0 — 2026-12-20

### Added
- Persistent problem/improvement entity (`core.Problem`) with lifecycle
  states DISCOVERED→ASSESSED→READY→IN_PROGRESS→BLOCKED/DEFERRED→RESOLVED→VERIFIED
  plus REJECTED/WONT_FIX, reopen of resolved/verified regressions, dedup of
  duplicate open problems (case-insensitive title per project), required
  acceptance evidence for VERIFIED, and resolution timestamps.
- CLI `praxion problem add|list|get|status|update|promote|summary --project P`.
- REST API: `GET/POST /projects/{id}/problems`, `GET /projects/{id}/problems/summary`,
  `GET/PUT /problems/{id}`, `POST /problems/{id}/status`.
- Store: `CreateProblem`, `ListProblems`, `GetProblem`, `UpdateProblem`,
  `TransitionProblemStatus`, `ProblemsSummary`, `PromoteProblem` (problem →
  linked task in one journaled transaction; inherits title/risk/priority,
  refuses double promotion).
- MCP read-only tool `praxion_problem_list` (problems + summary); `praxion
  report` includes the problem summary (CLI and JSON).
- Model-driven discovery, prioritization and decomposition now record provider
  cost into `Project.SpentUSD`; `RunModelDrivenCycle` checks the project
  budget (and the global ceiling) before discovery and includes project spent
  in the total cost.

### Changed
- `RunModelDrivenCycle` budget check honours the project-level budget.
- Version 0.19.0.

## 0.18.0 — 2026-12-20

### Added
- Checkpoint ownership and integrity: `project_id` on checkpoints (additive migration), `CreateCheckpoint`, `ListCheckpoints`, `CheckpointState`, `RestoreCheckpoint`; cross-project and corrupt restores rejected; restore is a journaled atomic state replacement with a pre-restore safety checkpoint.
- Concurrency-safe project budgets: `Project.BudgetUSD/SpentUSD/ReservedUSD`; `ReserveBudget`/`ReconcileBudget`/`ProjectBudget`; model tasks reserve an estimate before calling a provider and reconcile with provider-reported actual cost; `praxion project create --budget`, `praxion project budget --set`.
- Worker lifecycle: `ClaimWorkerSlot`/`ReleaseWorkerSlot` (atomic load accounting bounded by `MaxLoad`), `MarkStaleWorkers` (heartbeat staleness -> OFFLINE), dispatch claims/releases slots, `Recover` releases stale slots.
- Truthful execution cancellation: `POST /executions/{id}/cancel` cancels the real task context and reports CANCELLED only after the executor stopped; non-running executions return `cannot_cancel`; task transition CANCELLED allowed for ASSIGNED/RUNNING.
- Interrupted execution reconciliation: dead executor's RUNNING execution recorded INTERRUPTED by `Recover`.
- `GET /projects/{id}/checkpoints` and `POST /projects/{id}/checkpoints` are project-scoped.

### Fixed
- Execution records no longer lose `started_at`, worker/harness/model identity, command, or creation time when updated at completion.
- `executions` stores worker_id/harness_id/model_id columns (additive migration).
- CLI `checkpoint create|list|restore` wired to project-owned checkpoints and real restore (was a placeholder).
- API `/capabilities` no longer lists implemented mcp/skill-provisioning as not implemented.

## 0.17.0 — 2026-12-19

### Added
- Model-driven discovery: `Router.DiscoverWork()`, `Router.PrioritizeItems()`, `Router.DecomposeWork()` with structured JSON output via OpenAI-compatible `response_format`.
- Discovery package: `DiscoveryItem`, `DiscoveryResult`, `BacklogItem`, `WorkerProfile`, `Assignment` types with validation, reconciliation, and persistence.
- Engine integration: `DiscoverAndPersist()`, `PrioritizeBacklog()`, `DecomposeBacklogItem()`, worker registration (`RegisterWorker`), assignment (`AssignBacklogItem`, `CompleteAssignment`), heartbeat.
- Backlog management: priority ordering, state transitions (BACKLOG→READY→ASSIGNED→IN_PROGRESS→COMPLETED), filtering.
- CLI: `praxion discovery run|list|prioritize|decompose`, `praxion backlog list|create|get|update`, `praxion workers list|create|get|heartbeat|assignments`.
- REST API: `/projects/{id}/circular/*`, `/projects/{id}/discovery*`, `/projects/{id}/backlog*`, `/workers*`, `/assignments*`.
- Circular context integration: `DiscoverySummary` with discovered/backlog/worker counts, auto-updated via `circular update`.
- Core State extended: `DiscoveryItems`, `BacklogItems`, `WorkerProfiles`, `Assignments` maps with full Store persistence.
- Structured output support in Model Router using `response_format: json_object`.

### Changed
- Core Version constant updated to 0.17.0.
- Store: added `GetBacklogItem`, `SaveDiscoveryItems`, `SaveBacklogItems`, `UpdateBacklogItem`, `SaveWorkerProfile`, `GetWorkerProfile`, `ListWorkerProfiles`, `SaveAssignment`, `GetAssignment`, `ListAssignments`.
- Model Router: removed `models.` package prefix from internal types, added `StructuredOutputRequest/StructuredOutput`.

## 0.16.0 — 2026-12-19

### Added
- Circular continuity context (`.circular/`): human-readable project state
  preservation across process boundaries (`context.json`).
- Context reconstruction: loads SQLite state, journal tail, checkpoints,
  workspace inspection, and circular context in one operation.
- CLI: `praxion circular context|reconstruct|validate|update` for
  continuity inspection, cross-process reconstruction, integrity validation,
  and state synchronization.
- Interrupted execution detection: identifies RUNNING tasks that may be
  interrupted, with automatic recovery via `praxion recover`.
- Consistency validation: reconciles circular context, SQLite state, journal,
  and checkpoints; reports inconsistencies explicitly.
- Recovery info tracking: last checkpoint revision, journal sequence,
  interrupted tasks, uncertain operations, recovery count.
- Progressive context loading: minimal context from state when `.circular/`
  is missing or damaged; graceful degradation.
- End-to-end cross-process continuity demonstrated: completed tasks not
  re-executed, unfinished tasks preserved, interrupted tasks recovered.
- Comprehensive tests for context save/load, reconstruction, validation,
  and recovery scenarios.

### Changed
- Core Version constant updated to 0.16.0.
- Store.OpenDB() exposed for circular recovery package access.

## 0.15.0 — 2026-12-19

### Added
- Model Router streaming chat: `ChatStream` method with SSE parsing,
  `data: [DONE]` support, bounded scanner (64 KiB initial, 1 MiB max),
  context cancellation, and error handling without credential exposure.
- CLI: `praxion model chat --stream` for streaming output.
- Comprehensive httptest coverage for streaming: success, multiple chunks,
  `[DONE]`, invalid JSON, auth failure, provider error, context cancellation,
  unexpected termination, missing model, missing API key.
- SQLite migration to embedded modernc.org/sqlite driver (pure Go):
  WAL mode, synchronous=FULL, busy timeout, foreign keys, immediate transactions.
  No external sqlite3 binary required at runtime.
- Store improvements: VACUUM INTO for atomic backup, journal integrity
  verification, concurrent optimistic updates with 64-attempt jittered backoff.
- Doctor validates quick_check, WAL mode, user_version=1, journal sequence
  and digest continuity, state/journal revision match.

### Fixed
- Removed unused `bufio` and `strings` imports from router.go (now used by sseScanner).
- Build passes cleanly with Go 1.26+.

## 0.14.0 — 2026-12-18

### Added
- REST API parity with CLI governance operations: `POST /projects/{id}/continue`
  (Circular no-progress bookkeeping), `GET /projects/{id}/journal`,
  `PUT /projects/{id}/mode`, `POST /evidence`, `POST /approvals/{id}/decision`
  (spec path alias).
- JSON tags on ContinueResult.
- Tests and live curl smoke verification of the new endpoints.

## 0.13.0 — 2026-12-18

## 0.13.0 — 2026-12-18

### Added
- Engine now depends on the harness.Harness adapter interface (defaults to
  the local process harness); adapter contract test with a fake harness.
- Store optimistic-concurrency stress test (8 writers x 3 updates): no lost
  updates, revision/journal consistent.

### Fixed
- Store.Update retry budget raised from 8 to 64 attempts with jittered
  backoff; 24 concurrent writers previously exhausted 8 attempts.

## 0.12.0 — 2026-12-18

## 0.12.0 — 2026-12-18

### Added
- Timing test proving real parallel execution of independent tasks and
  serialization of workspace-conflicting tasks (PDP acceptance criteria 5-6).

## 0.11.0 — 2026-12-18

## 0.11.0 — 2026-12-18

### Added
- Subproject dependency gating in scheduling (core.Ready): tasks in a
  dependent subproject stay blocked until all tasks of required subprojects
  are COMPLETED/CANCELLED.
- Backup/restore with validation: `praxion backup <file>`,
  `praxion restore <file>`; restore is reversible (automatic pre-restore
  copy), rejects invalid backups, removes stale WAL side files, re-validates
  after swap.
- Tests: subproject gate; backup/restore roundtrip, rejected invalid
  backup leaves state intact, pre-restore copy valid.

## 0.10.0 — 2026-12-18

## 0.10.0 — 2026-12-18

### Added
- Operating modes (§22): OBSERVE, PLAN, ASSISTED_EXECUTION,
  AUTONOMOUS_EXECUTION, RECOVERY, REVIEW, MAINTENANCE. Deterministic
  execution gating in core.Ready (non-executing modes block READY tasks;
  ASSISTED_EXECUTION requires approval for R1..R3); modes never weaken
  UREP/evidence/risk policy. CLI: `project mode --project P [--set MODE]`.
- Harness CLI: `harness list|inspect|test` with verified capabilities and
  explicit unsupported-operation list.

### Changed
- New projects record mode=AUTONOMOUS_EXECUTION explicitly; missing mode on
  older records defaults to AUTONOMOUS_EXECUTION.

## 0.9.0 — 2026-12-18

## 0.9.0 — 2026-12-18

### Added
- Skill provisioning into model tasks: `--skill` (comma-separated names);
  discovered skill bodies injected verbatim before the task prompt; injected
  skill names recorded in evidence limitations; missing skill fails the task
  (never silently runs without the requested skill).
- Engine gains SkillRoots; tests cover injection, recording, missing skill.

## 0.8.0 — 2026-12-18

## 0.8.0 — 2026-12-18

### Added
- Integration Coordinator: subproject integration requires all tasks
  completed/cancelled with PASS evidence; records E2 integration evidence.
- Acceptance management: project validation (ready_for_acceptance with
  findings) and project acceptance (requires full validation; records
  acceptance evidence; distinct from task completion). CLI: `project
  validate|accept`, `subproject integrate`; API: GET validate, POST accept,
  POST /subprojects/{id}/integrate.
- Evidence gains SubprojectID.
- Tests: validation, integration, acceptance, incomplete-work rejection,
  missing-evidence rejection, API endpoints.

## 0.7.0 — 2026-12-18

## 0.7.0 — 2026-12-18

### Added
- MCP server (`praxion mcp serve`): stdio JSON-RPC 2.0, protocol version
  2024-11-05; `initialize`, `ping`, `tools/list`, `tools/call`; eight
  read-only inspection tools (capabilities, project list/status, task list,
  plan, decompose, evidence list, journal). Least privilege: no mutating
  tool is exposed. Tests cover protocol handshake, notifications,
  read-only tool calls, tool errors, unknown method/parse errors; live
  stdio session verified.

### Not implemented
- MCP client (Praxion connecting to external MCP servers).

## 0.6.0 — 2026-12-18

## 0.6.0 — 2026-12-18

### Added
- Model-mode tasks: `--mode model --prompt ... --model ... [--output ...]`;
  executed via the model router, output saved inside the task workspace
  (path-traversal rejected), evidence recorded as E5 with token/cost
  accounting and explicit limitations; completion VERIFIED only when an
  independent verify command passes, otherwise INFERRED.
- Project cost ceiling (`max_cost_usd` in config): once accumulated model
  cost reaches the limit, further model tasks fail with BLOCKED_BY_BUDGET.
- Tests: model task completion/inferred evidence/file output, verified via
  command, provider error retry, budget blocking (httptest fake provider).

## 0.5.0 — 2026-12-18

## 0.5.0 — 2026-12-18

### Added
- Independent Model Router (`internal/models`): provider-agnostic profiles,
  capability/context/cost requirements, deterministic cost-aware selection
  with ordered fallbacks, request validation.
- OpenAI-compatible `/chat/completions` client with token usage and cost
  accounting; provider keys resolved from configured environment variables
  only (never persisted or printed).
- CLI: `praxion model list|inspect|route`; `.praxion/models.json`.
- Tests: routing order, validation, chat success/cost/usage, provider error
  handling, missing key, invalid response (via httptest-provided fake
  OpenAI-compatible endpoint).

### Limitations
- No live model provider verified (offline build environment); client
  behavior verified only against a simulated OpenAI-compatible server.
- No execution path calls a model yet (tasks run via the local harness).

## 0.4.0 — 2026-12-18

## 0.4.0 — 2026-12-18

### Added
- Skill manager: Agent Skills-compatible discovery (`praxion skill list`),
  on-demand full load (`praxion skill inspect <name>`), strict name
  validation, frontmatter parser that rejects unsupported constructs
  explicitly, progressive disclosure (metadata-only listing), scripts and
  references inventory.
- Bundled `skills/praxion-workflow/SKILL.md` example skill.
- `internal/skills` focused tests: parsing, folded/quoted values, invalid
  names, invalid frontmatter, discovery ordering, duplicate rejection,
  metadata-only reads.

### Not yet
- Skill provisioning into execution contexts requires the model router
  (not implemented); skills are discovered and validated only.

## 0.3.0 — 2026-12-18

## 0.3.0 — 2026-12-18

### Added
- PDP deterministic decomposition analysis: `praxion project decompose`
  and `GET /projects/{id}/decompose`. Subproject statuses derived from task
  state, pairwise independence classification, dependency-respecting
  integration order, parallel start groups, honest structural findings.
- `internal/decomposition` package with focused tests (classification,
  ordering, cycle reporting, derived statuses, findings).
- `subproject list|inspect` accepts `--project` (and positional name/id).

### Changed
- Noted: 0.2.0 changed persisted JSON field names; workspaces created by
  0.1.0 are not migrated — re-initialize a fresh workspace.

## 0.2.0 — 2026-12-18

## 0.2.0 — 2026-12-18

### Added
- Local REST API (`praxion serve`, default 127.0.0.1:7331) with optional
  bearer-token auth (PRAXION_API_TOKEN): projects, tasks, task state
  transitions, R2/R3 approval decisions, plan, executions (incl. dry-run),
  evidence, health, honest capabilities. httptest-verified and smoke-tested
  live via curl.
- JSON wire tags for all domain types; deterministic plan/report JSON.

### Fixed
- API task creation: DRAFT baseline before READY transition.

## 0.1.0 — 2026-12-18

## 0.1.0 — 2026-12-18

First functional release: deterministic core + real local execution.

### Added
- Project, requirement, subproject, task management; validated task state
  machine; bounded retries.
- SQLite (WAL, synchronous=FULL) persistence via the sqlite3 CLI; append-only
  checksummed event journal (insert-only via triggers); revision-checked
  optimistic updates; atomic checkpoints; `doctor` integrity validation.
- Dependency DAG with cycle detection; deterministic planning; priority and
  conflict-aware parallel execution; blocked tasks never stop independent work.
- Local process harness: argv execution without shell, per-task isolated
  workspaces, minimal environment, timeout with process-tree kill, bounded
  output, cancellation.
- Evidence engine: automatic E2 execution evidence; independent verification
  commands (VERIFIED vs INFERRED completion); manual evidence registration.
- Risk governance: R2/R3 human approval of exact task packages with digest
  invalidation on mutation.
- Recovery of interrupted executions via executor liveness probing.
- Circular no-progress counter and lifecycle termination, owned by the store.
- CLI: init, project/requirement/subproject/task/dep/plan/run/continue/
  pause/stop/activate/recover/checkpoint/journal/evidence/report/doctor/
  config validate/version.

### Known limitations
- Requires sqlite3 on PATH (embedded driver pending module access).
- Windows/macOS binaries compile but are not runtime-verified on this machine.
