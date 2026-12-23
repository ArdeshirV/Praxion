# 📜 Changelog

## 0.22.77 — 2026-12-22

### Fixed — API task creation validates evidence-dependency ownership
- `POST /tasks` rejects unknown or cross-project `evidence_dependencies`
  before persisting (parity with CLI). Test
  `TestCreateTaskValidatesEvidenceDependencyOwnership`.


## 0.22.76 — 2026-12-22

### Fixed — CLI validation for evidence dependencies
- `task create --evidence-dep` validates every referenced task exists in the
  same project before persisting (unknown IDs rejected explicitly). Test
  `TestE2EUnknownEvidenceDependencyRejected`.


## 0.22.75 — 2026-12-22

### Fixed — reassessment honors operating modes
- `ReassessProject` no longer materializes requirement/problem tasks in
  OBSERVE/PLAN/REVIEW/RECOVERY modes; it stays read-only for reporting there.
  Test `TestReassessHonorsOperatingMode`.


## 0.22.74 — 2026-12-22

### Verified — post-approval mutation invalidates readiness
- Test `TestApprovalInvalidatedByPostApprovalMutation`: changing command,
  verify command or workspace after approval makes the task require
  re-approval (`Ready` returns an approval reason); unchanged approved task
  stays ready.

### Final reliability/security completion state
- Command execution containment, evidence-gated dependencies, transactional
  materialization, manual-evidence forgery rejection, problem linkage/client
  status clearing, and approval digest coverage all verified; full suite,
  race, cross-compile, doctor and Circular validation PASS.


## 0.22.73 — 2026-12-22

### Security — problem creation cannot assert task linkage or lifecycle status
- `POST /projects/{id}/problems` clears client-supplied `task_id`, `status`
  and `resolved_at`; problems always start `DISCOVERED` and task linkage is
  set only by Praxion materialization/promotion. Test
  `TestCreateProblemCannotForgeTaskLinkOrStatus`.


## 0.22.72 — 2026-12-22

### Security — manual evidence cannot forge VERIFIED task evidence
- Manual evidence registration via CLI/API rejects `classification=VERIFIED`
  with `outcome=PASS` for a task; engine-produced verification evidence is the
  only path to VERIFIED task evidence. Weaker manual observations are still
  accepted and do not unlock COMPLETED. API test updated.

### Verified — materialization workspace and transaction integrity
- Reassessment is idempotent for materialized tasks: repeated reassessment and
  database reopen keep the same task ID, link and workspace; exactly one task
  exists with no orphan. Tests
  `TestMaterializedWorkspaceStableAcrossReassessmentAndRestart`,
  `TestMaterializationIsSingleTransaction`.


## 0.22.71 — 2026-12-22

### Verified — approval digest covers every security-relevant task property
- Test `TestDigestCoversWorkspaceVerifyRiskAndEvidenceDeps` asserts that
  changes to verify command, workspace, risk class, mode, timeout, evidence
  dependencies, resources, prompt and model invalidate the approval digest,
  while runtime/attempt fields do not, and hashing is deterministic.


## 0.22.70 — 2026-12-22

### Security — workspace containment at the execution boundary
- `validateTaskWorkspace` rejects empty/root workspaces and any task workspace
  that resolves outside an explicitly configured project workspace, including
  symlink escape (canonical path resolution for existing and not-yet-created
  paths). Rejected tasks move to WAITING with an explicit reason; the command
  never runs (tests with traversal, symlink and root cases).

### Added — evidence-gated task dependencies
- Task `evidence_dependencies` (CLI `--evidence-dep`): a task is ready only
  when the referenced same-project task has verified PASS evidence
  (`classification VERIFIED` or `source verification`). Completion alone,
  unverified/inferred evidence, wrong project or missing task do not unlock it.
  Validated for project ownership and cycle detection.
- E2E scenario confirms producer runs first and consumer executes only after
  verified evidence exists.

### Verified — transactional and concurrent materialization
- Requirement/problem materialization persists task creation and source
  linkage in a single journaled `Store.Update` transaction (crash-safe, no
  orphan task); concurrent reassessment creates exactly one task and converges
  on the same linkage (test added).


## 0.22.69 — 2026-12-22

### Fixed — materialized problem transitions and stable workspaces
- Materialized problems now transition through the validated lifecycle
  (`DISCOVERED/ASSESSED/READY` -> `READY`) instead of assigning status
  directly; R2/R3 problems materialize with their risk class and remain
  gated by the existing approval digest (test added).
- Materialized tasks use the generated task ID in their default workspace path
  (no separate random workspace id); resume reason text covers both
  requirements and problems.


## 0.22.68 — 2026-12-22

### Verified — dependency ordering and completion short-circuit end-to-end
- E2E dependency scenario confirms the dependency executes before the
  dependent and the dependent completes after the dependency.
- Engine test confirms an ACCEPTED project short-circuits Continue with an
  explicit completion message and executes nothing.


## 0.22.67 — 2026-12-22

### Added — controlled resumption, reassessment and backlog reconciliation
- No-progress resumption is no longer a state flip: a fingerprint change
  triggers `Engine.ReassessProject`, which reconciles requirements, problems,
  tasks, dependencies and evidence, materializes requirements/problems that
  declare an execution command into linked READY Tasks exactly once, and
  evaluates eligibility as if execution were resumed. If nothing is actionable
  the project stays STOPPED with the reassessment reason recorded; only
  actionable work reopens execution (`resumed` + reason).
- Semantic fingerprint: runtime task fields (pid/host/heartbeat/worker/
  retries/reason) and long evidence text are excluded so executor noise and
  repeated identical evidence are not mistaken for meaningful progress;
  requirements/problems/commands/evidence identity remain meaningful.
- `Requirement` carries optional `command`/`verify` and `task_id` linkage;
  `Problem` carries optional `command`/`verify`; CLI `requirement add
  --command/--verify`, `problem add --command/--verify`; REST accepts fields;
  client-supplied task linkage cleared on requirement creation.
- Reassessment persisted on the project (`last_reassess_at`,
  `reassess_result`) and exposed in `project status`, `project health --json`,
  `praxion project reassess`, and `POST /projects/{id}/reassess`; Continue
  output reports resumed reason and next recommendation.
- ACCEPTED projects short-circuit Continue with an explicit completion message.
- End-to-end CLI acceptance scenarios (`cmd/praxion/lifecycle_e2e_test.go`):
  no-progress stop, bounded unchanged continue, new requirement resumes and
  materializes/executes to COMPLETED, new actionable problem same, independent
  task not blocked, no fabricated resumption on no-work completion.
- Engine tests: non-actionable change stays stopped with reassessment reason;
  fingerprint ignores executor runtime noise.


## 0.22.66 — 2026-12-22

### Fixed — inspection marker precision and out-of-scope re-evaluation
- Comment-marker detection now requires the marker to begin the comment
  content (after optional spaces/simple punctuation), so prose such as
  "a TODO/FIXME marker" in explanatory comments is not reported.
- Historical finding re-evaluation marks findings from files outside the
  current product-source marker scope (docs/tests/config scanned by the former
  scanner) as superseded with a scope reason; line-shifted historical records
  whose marker word is no longer at the recorded line remain inconclusive and
  are preserved.
- Praxion self-project re-evaluation result: 31 superseded, 9 historical
  records preserved as inconclusive (stale line numbers after source edits).
- Tests: `TestMarkerInProseCommentNotReported`.


## 0.22.65 — 2026-12-22

### Added — historical inspection finding re-evaluation (INSPECT-1)
- New problem lifecycle state `SUPERSEDED` (with explicit reason and evidence
  required), reachable from open states and reopenable to `READY`.
- `inspection.RecheckMarker` / `RecheckMarker` + `Engine.ReevaluateInspectionFindings`:
  re-checks historical marker findings against current file content with the
  corrected lexical scanner. Demonstrated false positives transition to
  `SUPERSEDED` with a resolution reason and evidence reference; genuine findings
  stay active; unavailable/unreproducible locations are preserved unchanged
  (absence of reproduction is not proof of false positive). Re-running is
  idempotent and appends no duplicate evidence.
- CLI `praxion inspect reeval --project P`, REST `POST /projects/{id}/inspect/reeval`
  (operating-mode gated).
- Applied to Praxion's own project: 40 historical findings re-evaluated,
  10 quoted-string false positives superseded, 30 preserved.

### Improved — workspace inspection precision (INSPECT-2)
- Lexical scanner tracks cross-line backtick raw strings and block comments
  (`advanceLexicalState`, `markerIsInComment`) so markers inside multi-line raw
  strings are not reported. Lexical scanning only, not parser-level; ambiguous
  constructs are handled conservatively.
- Documented supported syntax and limits remain lexical.

### Added — reliable resumption after no progress (CIRCULAR-1)
- No-progress termination now records `stop_reason` and a deterministic
  `stop_fingerprint` of project meaningful state. `Continue` on unchanged state
  stays bounded and stopped; a changed state (new requirement, problem, task,
  evidence, workspace, progress) reopens execution, resets the counter, and
  records `resume_reason`/`resumed_at`. Provenance survives restarts.
- Tests: `TestNoProgressStopAndResumeOnNewRequirement`,
  `TestReevaluateInspectionFindingsPreservesHistory`,
  `TestMarkerInsideMultilineRawStringNotReported`.


## 0.22.64 — 2026-12-22

### Fixed — marker scanner false positives from quoted strings
- `markerInComment` now skips quoted string literals when locating comment
  delimiters, so markers inside `"http://..."`, `"#tag"`, or the scanner's own
  marker-word list are no longer reported as TODO/FIXME problems by
  workspace inspection. Test `TestMarkerInsideQuotedStringNotReported`.


## 0.22.63 — 2026-12-22

### Improved — doctor reports API router configuration health
- `praxion doctor` now validates the active API router configuration and
  reports the resolved scope, failing loudly on an invalid project
  `apis.json` instead of leaving it undetected. Test `TestAPIConfigHealth`.


## 0.22.62 — 2026-12-22

### Fixed — minor estimates and CLI validation
- Discovery/decomposition cost estimate prompts no longer concatenate the
  project context twice; prioritization estimate separates objective and
  constraints with a space.
- `praxion api experience --scope` rejects values other than `project` or
  `system` instead of silently returning an empty result.


## 0.22.61 — 2026-12-22

### Fixed — secrets file safety
- `SecretsFile.Set` refuses to overwrite a corrupt/unparseable secrets file
  (previously a parse error was ignored and the file was rewritten from an
  empty map, erasing every stored credential); validates the path and secret
  name and creates the file with 0600 permissions. Test
  `TestSecretsFileSetRefusesCorruptFile`.


## 0.22.60 — 2026-12-22

### Fixed — authorization audit references the real authorization ID
- `AuthorizePaid` resolves the existing authorization ID on update (and only
  treats a genuinely absent row as a create, propagating query errors), so
  `authorization_events.authorization_id` always references the stored
  authorization instead of a synthetic composite string; duplicate-event
  column handling remains correct.


## 0.22.59 — 2026-12-22

### Fixed — unified budget pre-check in model paths
- Legacy model execution and model-driven cycle now use the single
  `checkModelBudget` gate (counts `spent + reserved` against both the engine
  cost ceiling and the project budget) instead of duplicated checks that
  ignored in-flight reservations.


## 0.22.58 — 2026-12-22

### Fixed — no reservation leak on project budget rejection
- When the project budget refuses an estimate after a paid attempt was
  reserved (nothing dispatched), the paid reservation is finalized
  `RECONCILED` (estimate released) and, if the dispatch marker fails, the
  project budget reservation is also released. Previously a budget rejection
  leaked the paid estimate against the authorization.
- Test `TestBudgetRejectionReleasesPaidReservation`.


## 0.22.57 — 2026-12-22

### Fixed — reservation provenance and SQLite busy resilience
- New reservations carry a unique `request_id` plus `model` and
  `billing_provider` provenance columns (additive migration for existing
  databases); the engine populates model/provider from the endpoint config.
- Observation inserts retry on `SQLITE_BUSY`/locked with bounded backoff so
  concurrent observation writers do not drop samples.


## 0.22.56 — 2026-12-22

### Fixed — observation ID collision and overrun precedence
- Observation IDs are now random rather than timestamp-derived: concurrent
  observations for the same endpoint/scope could previously collide on the
  primary key and be silently ignored by `INSERT OR IGNORE`; execution-level
  duplicate protection remains enforced by `UNIQUE(scope, execution_id,
  endpoint_id)`. Test `TestConcurrentObservationsSameEndpointNotDropped`.
- `ReserveAttempt` reports an authorization overrun with the dedicated
  "re-authorization required" error before generic exhaustion.


## 0.22.55 — 2026-12-22

### Fixed — per-task retry budget honored
- Retry exhaustion now respects the Task's own `max_retries` when set positive,
  falling back to the engine configuration default only when the task leaves it
  unset; previously the engine default always overrode a task's explicit retry
  budget. Test `TestEffectiveMaxRetriesHonorsTaskOverride`; retry test updated
  to clear the task-level budget when exercising the engine default.


## 0.22.54 — 2026-12-22

### Fixed — failed task outcomes feed endpoint experience
- Failed attempts whose result did not satisfy acceptance (verification
  failure, output limit, truncation, context exhaustion, malformed/no-choices
  result) now record `task_success=false` on the endpoint observation, while
  HTTP-level/provider transport faults keep `task_success` unset and HTTP
  status recorded separately. This closes the gap where verify failures never
  degraded an endpoint's routing statistics.
- Test `TestAPIRouterVerifyFailureRecordsFailedTaskOutcome`.


## 0.22.53 — 2026-12-22

### Fixed — conservative budget accounting for failed dispatched paid calls
- A dispatched API-router call that fails ambiguously (timeout, connection
  loss, 5xx, malformed body, cancellation) now charges the conservative
  estimate to the project budget ledger (when the endpoint has a cost) while
  reserving it; only proven pre-dispatch failures release the reservation
  without charge. Reported success usage continues to charge actual cost.
- Test `TestFailedDispatchedAPICallChargesConservativeBudgetEstimate`.


## 0.22.52 — 2026-12-22

### Fixed — checkpoint restore preserves the financial ledger
- `RestoreCheckpoint` no longer rewinds project `spent_usd` / `reserved_usd`:
  the monotonic accounting totals are preserved across a state rollback so a
  checkpoint cannot erase recorded model spend or in-flight reservations
  (restoring old task state still works).
- Test `TestCheckpointRestorePreservesFinancialLedger`.


## 0.22.51 — 2026-12-22

### Fixed — interrupted reservation reconciliation distinguishes never-dispatched
- `ReconcileInterruptedReservations` now releases the estimate for
  `NOT_DISPATCHED` reservations (dispatch marker is persisted before the call,
  so a missing marker is authoritative proof the request was never sent) and
  keeps the estimate consumed as `OUTCOME_UNKNOWN` only for `DISPATCHED`
  reservations.
- Reservations in `MarkReservationDispatched` failure paths stay
  `NOT_DISPATCHED` and are released on recovery.
- Tests: `TestInterruptedNotDispatchedReservationReleasesEstimate`;
  dispatched-case reconciliation test updated to mark dispatch first.


## 0.22.50 — 2026-12-22

### Fixed — budget checks include in-flight reservations
- `checkModelBudget` and the model-driven cycle budget pre-check now count
  `spent + reserved` against both the per-engine `max_cost_usd` ceiling and
  the project budget, closing a window where concurrent/in-flight reservations
  were ignored by the global ceiling check.


## 0.22.49 — 2026-12-22

### Verified — crash recovery and paid reservation continuity
- `praxion recover` on a dead executor with an outstanding paid reservation
  marks the reservation `OUTCOME_UNKNOWN`, keeps the conservative estimate
  consumed, and reduces the remaining authorized ceiling accordingly; the
  logical Task is requeued without repeating completed work.
- Test `TestCrashRecoveryReconcilesPaidReservationConservatively`.


## 0.22.48 — 2026-12-22

### Added — paid authorization inspection interface
- `praxion api authorizations [--task T]` and `GET /api/authorizations` list
  paid authorizations with used, estimated, unknown-usage-call counts and
  remaining ceilings, ordered deterministically by endpoint id.
- Test `TestListAuthorizationsDeterministic`.


## 0.22.47 — 2026-12-22

### Improved — capability reporting and live verification
- `/capabilities` now advertises the implemented API-router operations
  (`api-router`, `paid-authorizations`, `routing-decisions`,
  `paid-reservations`) and explicitly lists `llm-routing-advisor` and
  `advanced-statistics` as not implemented.
- Real live provider re-validation (OpenRouter free endpoint, no credentials
  printed): task `COMPLETED` INFERRED, decision audit persisted and visible
  through `praxion api decisions`, observation recorded with HTTP 200,
  reported tokens (42/117) and `cost_reported=true`. Reservations absent for a
  FREE endpoint as designed.


## 0.22.46 — 2026-12-22

### Fixed — local API exposure guard
- `praxion serve` refuses non-loopback listen addresses (`0.0.0.0`, `:port`,
  LAN IPs) unless `PRAXION_API_TOKEN` is configured: the REST API can create
  tasks and execute commands, so it must not be exposed off-host
  unauthenticated. Loopback binds remain unchanged.
- Test `TestValidateListenAddr`.


## 0.22.45 — 2026-12-22

### Fixed — legacy model spending honesty
- Legacy model tasks, autofix proposals, discovery, prioritization and
  decomposition now charge a conservative cost estimate to the project budget
  ledger when the provider omits usage, instead of recording `0`. Reported
  usage still charges the measured cost; normal ledger behavior is unchanged.


## 0.22.44 — 2026-12-22

### Fixed — project budget honesty for unknown provider usage
- API-router model tasks charge the conservative estimate into the project
  budget ledger (`spent_usd`) when the provider omits usage instead of
  borrowing `0` (which made an unreported call look free); reservation is
  still released/reconciled correctly. Reported usage continues to charge the
  measured cost.
- Test `TestAPIRouterUnknownUsageChargesConservativeBudgetEstimate`.


## 0.22.43 — 2026-12-22

### Added — authorization audit and overrun enforcement
- Paid authorization creation/update is recorded in an append-only
  `authorization_events` table (action, old/new cost and token ceilings), so a
  client or operator cannot silently widen a ceiling without a trace.
- `PaidAuthorization.Overrun()` surfaces reported usage exceeding the
  authorized ceiling; once overrun, new reservations are refused until an
  explicit re-authorization (new ceiling) is recorded.
- Tests: authorization change audit trail and overrun refusal.


## 0.22.42 — 2026-12-22

### Fixed — concurrent reconciliation safety
- `FinalizeReservation` now uses a conditional state transition
  (`WHERE state IN (NOT_DISPATCHED, DISPATCHED)`); a concurrent finalizer
  that loses the race returns without touching authorization accounting, so
  reconciliation is exactly-once even under parallel callers.
- If post-call reconciliation fails, the successful provider call is not
  repeated; the reservation stays conservatively consumed and the evidence
  records `reconciliation_failed=...`.
- Test `TestConcurrentFinalizeAccountsExactlyOnce` (12 concurrent finalizers,
  single accounting, estimate released once).


## 0.22.41 — 2026-12-22

### Fixed — evidence cost honesty in the legacy model path
- Non-API-router model task evidence now reports `cost_usd=unknown (provider
  did not report usage)` when the provider omitted the usage block, matching
  the API-router evidence path instead of omitting cost information.


## 0.22.40 — 2026-12-22

### Fixed — pre-dispatch reservation classification
- Only failures that conclusively prove the paid request never left the
  process (`CREDENTIAL_MISSING`, local `CONTEXT_EXHAUSTED`) release a paid
  reservation; every other failure (timeout, connection drop, HTTP status,
  malformed body, cancellation) keeps the conservative estimate consumed.
- Reservation store reuses the unified schema opener (`open()`), keeping
  observation, authorization, decision and reservation tables in one place.
- Test `TestPaidCredentialMissingReleasesReservation`.


## 0.22.39 — 2026-12-22

### Added — durable paid-attempt reservations and reconciliation
- New `reservations` table (additive schema) in the project experience store
  records every paid dispatch attempt: project/task/execution/authorization/
  endpoint/attempt identity, estimated input/output/total tokens and cost,
  reserved amount, reported tokens/cost, timestamps, reconciliation state and
  note.
- Reservation lifecycle states: `NOT_DISPATCHED`, `DISPATCHED`,
  `OUTCOME_UNKNOWN`, `SUCCEEDED_USAGE_REPORTED`, `SUCCEEDED_USAGE_UNKNOWN`,
  `FAILED_USAGE_REPORTED`, `FAILED_USAGE_UNKNOWN`, `RECONCILED`.
- `ReserveAttempt` atomically validates authorization ceilings against
  used + estimated, inserts the reservation and consumes the estimate in one
  transaction; failure aborts dispatch. `MarkReservationDispatched` records
  successful dispatch exactly once. `FinalizeReservation` reconciles exactly
  once and is idempotent: reported usage releases the estimate and adds
  measured usage; unknown usage retains the conservative estimate; an
  authoritative pre-dispatch failure releases it.
- Engine paid path uses reservations: dispatch happens only after reservation
  and dispatch marker persistence; failures keep conservative accounting
  unless proven pre-dispatch; failover requires its own authorization.
- Crash recovery (`praxion recover`) marks outstanding reservations of dead
  executions `OUTCOME_UNKNOWN` and keeps their estimates consumed; a missing
  executor never releases financial obligations.
- `praxion api reservations [--task T]` and `GET /api/reservations` expose the
  lifecycle; `GET /api/authorize` accounting remains consistent.
- Routing decision audit persistence failure now aborts the attempt instead of
  allowing an unrecorded dispatch.
- Tests: lifecycle/idempotency, unknown usage, pre-dispatch release, concurrent
  reservations bounded by authorization, interrupted reservation reconciliation,
  paid failover requiring authorization.


## 0.22.38 — 2026-12-22

### Fixed — router audit and paid-accounting maturity
- Decision audit trail hardened: random collision-free IDs, append-only insert
  (no `ON CONFLICT` overwrite), project-id required, bounded queries
  (`--limit` CLI, `limit` REST; default 1000, max 5000), deterministic
  chronological order, and identity fields (`provider`, `model`,
  `model_version`) carried on candidates; payload verified free of
  credentials/prompts.
- Every routing decision — selected, rejected, or unroutable — is persisted
  before dispatch for auditability.
- Paid authorization accounting separates reported usage from estimated
  reservations: successful calls with unknown provider usage and failed
  dispatched paid calls record `estimated_cost_usd` /`estimated_tokens` /
  `unknown_usage_calls`; remaining cost and token ceilings are computed from
  `used + estimated` so retries/failovers cannot bypass authorization.
- Additive SQLite migration for the new authorization columns preserves
  existing project experience databases.
- Evidence environment reports `cost_usd=unknown (provider did not report
  usage)` instead of a fabricated zero when usage is absent.
- Tests: concurrent decision writes without loss/overwrite, reopen
  persistence, bounded deterministic queries, task filtering, sensitive-payload
  check, paid-estimate ceiling enforcement.


## 0.22.37 — 2026-12-22

### Verified — real provider smoke validation
- Ran the API router against live OpenRouter endpoints with credentials from
  the environment (no secrets stored or printed):
  - `nvidia/nemotron-3.5-lightning:free` (FREE): task COMPLETED (INFERRED,
    E5), HTTP 200, prompt=43/completion=204 tokens, latency 3515 ms,
    `cost_usd=0` reported, `cached_tokens=0` reported (no cache hit),
    observation recorded in project AND system scopes, `model_version=unknown`
    (provider did not report a revision different from the configured model).
  - Paid endpoints `api.deepseek.com` (`deepseek-flash`) and OpenRouter
    `deepseek/deepseek-v4.1-flash-1214` returned HTTP 402 insufficient
    balance/credits; classified QUOTA (non-retryable), task preserved WAITING,
    no blind retry, observation recorded with `http_ok=false`,
    `cost_reported=false` (missing usage never measured zero).
  - Free `z-ai/glm-5.3:free` returned HTTP 429; classified RATE_LIMITED with
    scheduled backoff retry, observation recorded.
- Real live cache hits remain NOT_TESTED (the verified free endpoint reported
  `cached_tokens=0`); native Windows/macOS runtime remains NOT_TESTED.

## 0.22.36 — 2026-12-22

### Added — router observability and usage honesty
- Routing decisions are persisted (`decisions` table in the project
  experience store) with full candidate/reason payload; CLI `praxion api
  decisions [--task T]` and REST `GET /api/decisions` expose the audit trail
  instead of raw observations.
- Provider usage presence is tracked explicitly (`UsageReported`); an absent
  usage block leaves cost/tokens unreported (`cost_reported=false`) rather
  than recording a measured zero cost, while paid authorization usage remains
  account-consistent.

## 0.22.35 — 2026-12-22

### Added — router data quality
- Recent-window performance tracking (`recent_samples`, `recent_successes`,
  `recent_failures`, `recent_success_rate`, `degraded`): recent outcomes are
  evaluated separately from historical averages, blended into scoring, and a
  flagged degradation gets a bounded score penalty so old high scores cannot
  permanently hide recent quality loss.
- Paid authorization token limit is enforced at selection and immediately
  before dispatch (`estimated tokens exceed remaining authorized`), not only
  at accounting time; rejection reasons include remaining cost and tokens.
- Model evidence records both `cost_usd` (actual) and `estimated_cost_usd`.
- Tests: `TestPaidTokenLimitEnforced`,
  `TestRecentDegradationDetectedAndPenalized`.
- Documentation modernized: status badges, status legend, Unicode markers,
  modern `text` tree, tables, contents lists; added `docs/architecture/api-router.md`
  and `docs/governance/pdp.md`.

## 0.22.34 — 2026-12-22

### Changed
- Project license changed from MIT to Apache License 2.0 (`LICENSE` updated;
  README EN/FA license sections updated).



### Added — API-centric intelligent router
- New `internal/apirouter` package: independent endpoint identity (provider,
  endpoint, model, optional model version), dual-scope config resolution with
  hard error on invalid project config, dual-scope SQLite experience stores
  (project + system) with per-execution duplicate protection, paid endpoint
  authorization with cost/token limits, deterministic explainable selection
  with confidence-aware scoring, and OpenAI-compatible per-endpoint calls.
- Engine `runModelTask` uses the API router when an active endpoint config
  exists: selects an eligible endpoint, respects free/paid authorization and
  project budget, records HTTP/latency/token/cost observations in both scopes,
  attaches verified task outcomes, and fails over across eligible endpoints
  on retryable failures without duplicating work.
- Task model gains `category`, `capabilities`, `max_cost_usd`,
  `expected_tokens`; CLI task create accepts `--category`, `--capability`,
  `--max-cost`, `--expected-tokens`.
- CLI: `praxion api config inspect|validate`, `api endpoints`,
  `api experience [--compare]`, `api route`, `api authorize paid`,
  `api decisions`. REST: `/api/config`, `/api/endpoints`, `/api/experience`,
  `/api/route`, `/api/authorize`.
- Tests: config resolution/override/invalid fallback, same-model endpoint
  isolation, dual-scope isolation and merge, free/paid authorization and
  exhaustion, verified-performance preference, conservative small samples,
  measured-zero vs missing metrics, model-version attribution, failover,
  verified outcome feedback.
- Observed `response_model` mismatches are recorded as a distinct endpoint
  model revision (`unknown` when not reported), and routing stats filter to
  the configured model revision so a silent model change does not pollute
  historical attribution. Negative costs/limits rejected in config validation.

## 0.22.33 — 2026-12-22

### Fixed — MODEL-2 / SELF-1 acceptance cycle
- Cache usage parsing uses present-vs-absent fields (pointer JSON fields):
  an explicitly reported `cached_tokens: 0` is treated as a reported cache
  miss, while absent cache fields stay unreported. Anthropic cache-read and
  cache-creation tokens are totaled into input exactly once; only cache reads
  receive the discounted `cache_cost_per_1k_in` price.
- Prompt component changes invalidate the stable prefix hash; dynamic-only
  changes keep it identical (regression tests).
- `internal/inspection` marker scanning is restricted to source files and to
  markers inside comments, eliminating false TODO/FIXME problems harvested
  from docs, string literals, test fixtures and the scanner's own marker
  list.
- Timeout/failed command evidence no longer claims "exited with status 0";
  the claim reports the actual exit/error state.
- Self-management verified through real CLI: project registered, inspection
  findings persisted, requirement + task executed with VERIFIED evidence,
  crash interruption recovered without repeating the mutation
  (`completed-before-crash`), Circular context updated and validated.



### Added — provider-aware prompt cache optimization (MODEL-2)
- Deterministic prompt compilation (`internal/models/prompt.go`): stable
  components sorted by ID with content-hash deduplication and a stable prefix
  hash, separate from the dynamic task prompt. Model tasks always send the
  compiled stable prefix in the system role and the dynamic task in the user
  role.
- Provider-aware cache control: `Provider.PromptCache` (`openai` or
  `anthropic`). Anthropic-configured providers receive `cache_control:
  ephemeral` on the system block; OpenAI-compatible providers use automatic
  prefix caching with no request field; other providers are unchanged.
- Usage accounting parses provider-reported cache metrics
  (`prompt_tokens_details.cached_tokens`, `cache_read_input_tokens`,
  `cache_creation_input_tokens`), computes a hit ratio and, when
  `cache_cost_per_1k_in` is configured, cache-adjusted cost and savings.
  Unreported metrics remain zero and are marked `cache_reported=false` in
  evidence; nothing is invented.
- Evidence records `prompt_stable_hash` and cache telemetry (reported or not).
- Tests cover deterministic prefix/dedup, provider cache controls, cache
  metric/cost parsing and absence, and stable system prefix across tasks with
  differing dynamic content.
- Anthropic cache accounting totals input tokens as uncached prompt tokens +
  cache creation + cache read, discounts only cache reads at
  `cache_cost_per_1k_in` and bills cache creation at normal input price.
- Provider `prompt_cache` values are validated at router construction
  (`openai`, `anthropic`, or empty).


### Fixed
- `circular.ReconstructContext` reports `Workspace: HasWorkspace` instead of
  the raw `DBExists` flag.

### Self-management
- Repository registered as project `praxion`; workspace inspection produced
  persistent findings; requirement, task, VERIFIED evidence and Circular
  context update/validate flows exercised through the actual CLI.

## 0.22.31 — 2026-12-22

### Fixed — twenty-fourth review cycle
- `Store.SaveExecution` preserves previously recorded `output` and `result`
  when a later partial update (e.g. crash reconciliation marking INTERRUPTED)
  supplies them empty; regression test added.

## 0.22.30 — 2026-12-22

### Fixed — twenty-third review cycle
- Workspace inspection and verification (CLI `inspect-workspace` /
  `verify-workspace`, API `POST /projects/{id}/inspect` / `verify-workspace`)
  are now gated by operating mode: OBSERVE/PLAN/REVIEW/RECOVERY no longer
  persist findings or execute workspace build/test commands. Regression test
  added.

## 0.22.29 — 2026-12-22

### Fixed — twenty-second review cycle
- API `POST /executions` rejects negative `parallel`.
- Problem `task_id` updates (CLI/API) validate the task exists and belongs to
  the problem's project.
- API journal `limit` parameter validated (`400` for non-numeric/negative,
  capped at 500).
- Harness tests assert output substrings instead of exact equality, avoiding
  false failures when `-cover`-instrumented toolchains emit warnings.

## 0.22.28 — 2026-12-22

### Fixed — twenty-first review cycle
- API `/projects/{id}/evidence` and MCP `praxion_task_list` /
  `praxion_evidence_list` return ID-sorted results (remaining map-iteration
  order sources), regression test added.

## 0.22.27 — 2026-12-22

### Fixed — twentieth review cycle
- CLI `evidence add --task` validates the task exists and belongs to the
  selected project (parity with the REST API, which already rejected foreign or
  missing tasks).

## 0.22.26 — 2026-12-22

### Fixed — nineteenth review cycle
- Manual state transitions to `COMPLETED` (CLI `task state` and API
  `POST /tasks/{id}/state`) require a verified PASS evidence record for the
  task (`classification == VERIFIED` or source `verification`); a client can no
  longer declare completion without evidence. Regression test added.

## 0.22.25 — 2026-12-22

### Fixed — eighteenth review cycle
- `praxion run/continue --parallel` rejects values < 1 instead of silently
  clamping (parallelism is a resource bound, not a hint).
- Verified model-cycle mode gating, verifier/autofix evidence truthfulness and
  checkpoint restore validation against current state.

## 0.22.24 — 2026-12-22

### Fixed — seventeenth review cycle
- Worker profile validation centralized (`discovery.ValidateWorkerProfile`)
  and enforced by `Store.SaveWorkerProfile` (status enum, non-negative load,
  `max_load` defaults, load <= max); worker list is validated on every save.
- `POST /workers` clears a client-asserted `current_load` (load is owned by
  slot claims/completion).

## 0.22.23 — 2026-12-22

### Fixed — sixteenth review cycle (hardening)
- API JSON decoding rejects trailing data after the first JSON value and
  bounds request bodies at 4 MiB (`http.MaxBytesReader`), preventing ambiguous
  requests and memory exhaustion.
- `praxion serve` sets `ReadTimeout` (30s) and `IdleTimeout` (120s) in addition
  to `ReadHeaderTimeout`; no `WriteTimeout` so long execution/cycle requests
  complete while their handlers remain context-bounded.
- Regression tests for trailing JSON and oversized bodies.

## 0.22.22 — 2026-12-22

### Fixed — fifteenth review cycle (authorization / integrity)
- `POST /projects/{id}/subprojects` no longer accepts a client-asserted
  `integration` state; integration is recorded only by `IntegrateSubproject`
  with evidence. `ValidateProject` now requires integration evidence (PASS
  evidence carrying the subproject id) for any INTEGRATED subproject, so a
  forged integration state cannot satisfy acceptance.
- `POST /projects/{id}/backlog` clears client-supplied internal links
  (`task_id`, `problem_id`, `discovery_item_id`), evidence refs, completion
  timestamp and cost attribution; those remain Praxion-owned.
- Model discovery, prioritization, decomposition (engine and API/CLI) are now
  gated by operating mode: OBSERVE/PLAN/REVIEW/RECOVERY no longer spend model
  budget or mutate state; decomposition verifies the backlog item belongs to
  the project.

## 0.22.21 — 2026-12-22

### Fixed — fourteenth review cycle
- API list endpoints (`/projects`, `/projects/{id}/subprojects`,
  `/projects/{id}/requirements`, `/projects/{id}/tasks`) return deterministic
  ID-sorted results instead of Go map iteration order; regression test added.

## 0.22.20 — 2026-12-22

### Fixed — thirteenth review cycle
- `IntegrateSubproject` enforces subproject dependency order: a subproject
  cannot be integrated while a declared dependency is not yet INTEGRATED
  (previously only task-level dependencies gated execution, so an integration
  could record PASS evidence out of order); duplicate integration of an
  already-INTEGRATED subproject is refused.
- `ValidateProject` flags any subproject marked INTEGRATED before its
  dependency, so inconsistent historical state cannot pass acceptance.
- `ValidateDiscoveryItem`/backlog validation remain enforced; all suites green.

## 0.22.19 — 2026-12-22

### Fixed — twelfth review cycle
- `praxion init [dir]` honors the documented positional directory argument
  (previously `praxion init some-dir` silently initialized the current
  directory).
- Persian README status heading synchronized with the release version.
- `Engine.CircularRoot` now derives the workspace root correctly for both
  `<root>/.praxion/praxion.db` and standalone store paths; previously a store
  outside `.praxion` (tests/embedded use) resolved to the parent directory
  (e.g. `/tmp`) and shared `.circular/context.json` across unrelated workspaces.

## 0.22.18 — 2026-12-22

### Fixed — eleventh review cycle
- Worker/backlog assignment and completion are now atomic journaled
  transactions (`Store.AssignBacklogToWorker`,
  `Store.CompleteAssignmentAtomically`): worker availability/capacity, slot
  claim, assignment record, backlog state and slot release can no longer
  diverge on failure or concurrent writers; completion rejects unknown
  evidence and validates subproject ownership.
- Request-side context-window check is now applied to streamed and structured
  model calls as well (previously only Chat), preventing oversized payloads
  from being dispatched.
- Prioritization output is treated as untrusted: priorities are clamped to
  1..1000 and unknown item IDs are ignored rather than stored or aborting.
- Runbook/CHANGELOG consistent with agent-failure != task-failure behaviour.

## 0.22.17 — 2026-12-22

### Fixed — tenth review cycle
- `AutoPromoteProblems` inherits the problem's risk class instead of forcing
  `R1`, so R2/R3 inspection defects are not silently made auto-runnable.
- `POST /tasks` validates initial state (`DRAFT`/`READY`), non-negative
  `max_retries` and `timeout_seconds`.
- Manual evidence classification validated against the UREP enum in API/CLI.
- Worker create validates status (`AVAILABLE`/`BUSY`/`OFFLINE`) and
  `max_load >= 0`; CLI requires `--max-load > 0`.
- Circular continuity summaries scope discovery/backlog/problem counts strictly
  to the project (empty project id no longer leaks into another project).
- MCP project list and API task list sorted deterministically.
- Runbook corrected: exhausted retries leave a Task `BLOCKED`, never `FAILED`.

## 0.22.16 — 2026-12-22

### Fixed — ninth review cycle
- Model discovery, prioritization, decomposition and autofix now call through
  the engine's persistent breaker router (`e.router()`), so provider failures
  update shared circuit state and are denied consistently.
- `POST /projects` validates and resolves a supplied workspace directory.
- `POST /evidence` rejects a `task_id` that does not belong to the project.

## 0.22.15 — 2026-12-22

### Fixed — eighth review cycle
- Task creation rejects unknown execution modes (CLI/API) instead of silently
  treating the task as a process command.
- `SaveDiscoveryItems` validates every item (category, confidence, impact,
  risk, status) before persistence.
- `PromoteBacklogItem` rejects an explicit invalid task risk class.
- Model decomposition recommendations are bounded to 12 subprojects and
  persisted only when the resulting subproject graph validates.

## 0.22.14 — 2026-12-22

### Fixed — fifth review cycle
- `PUT /projects/{id}/backlog/{item}` is now a partial update merging provided
  fields onto the existing record; previously a partial PUT replaced the whole
  item and erased `task_id`, `problem_id`, `discovery_item_id`, evidence and
  timestamps.
- `circular.ReconstructContext` no longer writes `.circular/context.json` as a
  side effect of read-only `reconstruct`/`validate`; callers persist explicitly.
  Reconstruction display now reports `HasWorkspace` instead of `DBExists`.
- `discovery.RiskClass` preserves `R0` (was collapsed to `R1`).
- `Router.Eligible` cost ceiling now rejects a model when either input or output
  cost exceeds `MaxCostPer1K` (previously both had to exceed it).
- `AssignBacklogItem` refuses offline/stale workers and treats `MaxLoad <= 0`
  as 1; `CompleteAssignment` refuses double completion; `save` paths for
  worker/backlog updates are validated.
- `engine.Config.Validate` added; `praxion doctor` and `Open` reject invalid
  config values (`parallelism < 0`, `no_progress_threshold < 1`, negative
  retries/budget, malformed `worker_stale_after`).
- `PUT /projects/{id}` rejects negative budget instead of silently ignoring it.
- Worker heartbeat (CLI/API/engine) is now a targeted `TouchWorkerHeartbeat`
  update that cannot overwrite concurrent load/status changes.
- Approval decisions validate `approve|reject` (unknown values are 400).
- Stuck-ASSIGNED reconciliation now always respects foreign-host ownership
  before any worker-profile heuristic, so a globally stale/offline worker
  profile cannot release a task actively executing on another host.
- No-progress reset applies to every CLI command except `continue` (including
  `run`).
- Top-level (no-subproject) COMPLETED tasks now require PASS evidence in
  `ValidateProject`, matching subproject tasks.
- Integration of a subproject is refused once the project is ACCEPTED.
- `core.Validate` rejects persisted tasks with invalid state or non-R risk
  class, so corrupt/injected state is caught by Doctor and all mutations.
- `core.Validate` also validates subproject integrity (existing project,
  dependency references within the same project, no dependency cycles), and
  subproject creation (CLI/API) runs the full validator.
- `fixer.Validate` traversal check uses `filepath.Separator` (consistent on
  Windows) and rejects `..`-prefixed paths only as real parent segments.

## 0.22.13 — 2026-12-22

### Fixed — fourth review cycle
- `GetBacklogItems` no longer leaks items whose `ProjectID` is empty when
  filtering by a project (it previously treated empty as a wildcard).
- `SaveBacklogItems` and `UpdateBacklogItem` validate backlog items (state,
  priority, R-class risk) so malformed model/client data cannot become
  authoritative state.
- Any non-continuation CLI command now resets the no-progress counter of every
  project with a nonzero counter, matching the Circular specification.
- Negative project budgets rejected in CLI and API.
- API engine carries skill roots (model tasks with skills via REST).
- Problem risk/severity validation and normalization (`core.ValidateProblem`);
  autofix promotion inherits the problem risk instead of downgrading to R1.
- `inspection.ContextFiles` skips `.env.*` secret variants.
- Model `output_path` rejects only true parent traversal.

## 0.22.12 — 2026-12-22

### Fixed — third review cycle
- `discovery.Reconcile` now writes duplicate/rejected/accepted statuses back
  onto the input slice (previously stored items kept PROPOSED while only the
  result slices were correct); CLI discovery counts accepted items truthfully.
- `skills.Find` validates the skill name before path joining (rejects
  traversal like `../x`).
- Manual evidence registration validates level (E1..E6) and outcome
  (PASS/FAIL/NOT_RUN/NOT_APPLICABLE) in both API and CLI.
- CLI `project create`, `requirement add`, `subproject create` print the new
  ID only after the journaled transaction commits (no ID printed on failure).
- Model-worker matching, cancelled-task validation parity, reassign guards and
  parallelism clamp (see 0.22.11 notes) verified by new tests.
- `problem promote --autofix` (CLI/API) no longer downgrades a problem's risk
  class to R1; the problem risk is inherited so R2/R3 defects still require
  approval.
- API engine carries skill roots, so model tasks with skills work over REST.
- Problem risk/severity validated and normalized (`core.ValidateProblem`) in
  create/update paths; `PromoteProblem` rejects invalid task risk.
- `inspection.ContextFiles` skips `.env.*` secret variants like `Inspect`.
- Model `output_path` rejects only true parent traversal (`..` / `../`), not
  filenames starting with `..`.

## 0.22.11 — 2026-12-22

### Fixed — second review cycle
- API optional-body endpoints now reject malformed JSON instead of silently
  proceeding with zero values (a broken `POST /tasks/{id}/approve` body could
  have been treated as an approval).
- `Router.ChatStream` now goes through the provider circuit breaker
  (Allow/RecordSuccess/RecordFailure), matching Chat and StructuredOutput.
- Stuck-ASSIGNED reconciliation records executor host/pid at assignment and
  never releases a task whose executor process is alive in another run.
- `CreateProblem` duplicate-open detection also excludes RESOLVED problems, so
  a regression can be reopened after a fix.
- Allow-listed workspace verification commands run with the minimal
  environment (PATH/HOME/TMPDIR) — host credentials are not exposed to
  workspace-controlled build/test processes.
- `praxion init` preserves an existing `.praxion/config.json`.
- Harness process-group test tolerates ESRCH race under `-race`.
- README architecture note corrected: stdlib plus the embedded SQLite driver.
- `Router.Compatible` no longer calls `Breaker.Allow` while merely enumerating
  fallback candidates (that could consume the single HALF_OPEN probe or open a
  provider circuit before the actual Chat call); the breaker stays enforced by
  Chat itself.
- Model-task output path containment now resolves symlinks, rejecting an
  `output_path` whose directory escapes the task workspace via a symlink.
- Executor infrastructure failures (workspace provisioning / execution record
  write) move the logical Task RUNNING → WAITING with HARNESS_CRASH instead of
  leaving it stuck RUNNING.
- `praxion activate` resets the no-progress counter as the runbook promises.
- Worker capability matching respects task mode/model (a model task is not
  routed to a local-process worker for a different model).
- Project validation counts CANCELLED tasks as satisfied (consistent with
  IntegrateSubproject); `ReassignTask` rejects terminal/DRAFT tasks.
- `selectBatch` clamps non-positive parallelism to 1.

## 0.22.10 — 2026-12-22

### Fixed — review cycle hardening
- API `POST /tasks` no longer accepts a client-supplied `approved_digest`
  (previously an unauthenticated request could self-approve an R2/R3 task);
  risk values are validated to R0..R3 in API and CLI.
- `core.Digest` excludes execution-attempt/runtime fields (retries, failure
  kind, cooldown, continuation, executor pid/host/heartbeat) so a transient
  failure no longer invalidates an approval of the unchanged task package.
- `ASSISTED_EXECUTION` approval parity: CLI/API `approve` uses
  `core.ApprovalRequired`, so R1 (and R2/R3) tasks can be approved in assisted
  mode instead of being permanently blocked.
- `core.Version` updated to `0.22.9` to match `VERSION`, README, `/health`,
  `/capabilities` and MCP `serverInfo`.
- Autofix precheck now only applies when the task has a recorded prior attempt
  (`Retries > 0`); a fresh task whose verify command already passes is no
  longer certified VERIFIED without any attempt.
- Crash-recovered verified completion increments project progress and syncs
  the linked backlog item/problem, preventing false no-progress and stale
  records.
- Execution argv persisted as a JSON array (legacy space-joined rows still
  decode), preserving quoted arguments with spaces.
- Model-driven cycle, workspace inspection and autofix promotion respect
  operating modes (no model spend or mutation in OBSERVE/PLAN/REVIEW/RECOVERY).
- Model discovery proposals are validated with `ValidateDiscoveryItem` before
  persistence; discovery risk levels map to R classes for both backlog and
  problem records (HIGH no longer bypasses R2/R3 approval).
- Budget reservation failures in model/autofix tasks are classified QUOTA
  (non-retryable recovery required) instead of blind retry.
- Evidence records from execution, verification, model and autofix paths now
  carry explicit `classification` (INFERRED/VERIFIED/UNKNOWN).
- Circular context task/evidence counts are project-scoped; no hardcoded
  revision in `last_known_state`.
- Decomposition workspace-overlap check uses the OS path separator.
- API `PUT /projects/{id}` stores the resolved workspace path; Bearer auth
  requires the `Bearer ` prefix.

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
