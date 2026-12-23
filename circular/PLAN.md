# 🗺️ Praxion — Circular Engineering Plan

> Canonical human-readable plan. Runtime continuity lives in `.circular/context.json` (not committed).
> Status: ✅ VERIFIED · 🟡 PARTIAL · ⏳ NOT_TESTED · 🚫 DEFERRED

Canonical operational plan (reconciled with project documentation:
`README.md`, `docs/governance/circular.md`, `docs/governance/urep.md`,
`docs/architecture/overview.md`, `CHANGELOG.md`, `VERSION`). Baseline version `0.22.9`.

Baseline inspected: clean `main` @ `71c601e`, Go 1.27.3 linux/amd64.
Baseline evidence: `go build ./...` PASS, `go vet ./...` PASS,
`go test ./... -count=1` PASS (race run had one flaky harness test that passed
3/3 on re-run; see P2-6).

## 🎯 Objectives

| ID | Objective | Priority | Status | Acceptance / verification |
|----|-----------|----------|--------|---------------------------|
| CORE-1 | Persistent state, journal, checkpoints, backup/restore (`internal/core`) | P0 | VERIFIED | `internal/core` tests incl. concurrency stress, restore validation |
| CORE-2 | Governance: state machine, dependencies, conflict detection, risk/approval digests | P0 | VERIFIED | `TestReadyGating`, approval tests; runtime fields no longer invalidate digest (R-04) |
| CORE-3 | Version reporting consistent with `VERSION` | P1 | VERIFIED | `praxion version`, `/health`, `/capabilities`, MCP report current release version (R-03) |
| ENG-1 | Deterministic plan, conflict-aware parallel dispatch, evidence, verification | P0 | VERIFIED | engine tests, timing tests |
| ENG-2 | Agent Failure ≠ Task Failure: WAITING/BLOCKED preservation, bounded retry, continuation packages | P0 | VERIFIED | resilience/model/lifecycle tests |
| ENG-3 | Crash recovery reconciles workspace, completes verified work without repeat, reassignment | P0 | VERIFIED | lifecycle + restart tests; recovered completion counts progress and syncs backlog/problem (R-06) |
| ENG-4 | Harness crash/timeout classification | P1 | VERIFIED | resilience tests |
| ENG-5 | Autofix verification honesty (no fabricated VERIFIED for un-attempted task) | P0 | VERIFIED | precheck accepted only after a prior attempt; test updated + new regression test (R-05) |
| ENG-6 | Model-driven cycle respects operating modes (no model spend/mutation in OBSERVE/PLAN/REVIEW/RECOVERY) | P1 | VERIFIED | `RunModelDrivenCycle`, `RunOnce` inspection, `AutoPromoteProblems` gated by `EffectiveMode`; test added (R-08) |
| ENG-7 | Model discovery proposals validated before persistence; risk words mapped to R0..R3 | P0 | VERIFIED | invalid items dropped; backlog/problem risk mapped so HIGH cannot bypass R2/R3 approval (R-01, R-09) |
| STATE-1 | Execution records preserve argv boundaries; truthful timestamps/identity | P1 | VERIFIED | command stored as JSON with legacy fallback; roundtrip test (R-07) |
| STATE-2 | Circular continuity context accurate per project | P1 | VERIFIED | task counts project-scoped, no hardcoded revision (R-10) |
| PDP-1 | Structural decomposition, integration order, parallel groups | P2 | VERIFIED | decomposition tests; separator-safe workspace overlap (R-11) |
| API-1 | REST API parity with CLI governance; bearer auth; no self-approval injection | P0 | VERIFIED | `createTask` clears `approved_digest`, validates risk; Bearer prefix required; ASSISTED approvals supported (R-01, R-02, R-13) |
| CLI-1 | CLI parity, recovery, circular, discovery, backlog, workers, cycle, problem, backup/restore | P1 | VERIFIED | end-to-end restart tests, existing CLI workflows; ASSISTED approval support (R-02) |
| MODEL-1 | Model router: profiles, cost-aware routing, OpenAI-compatible chat/stream, failure classification, persistent breaker, fallback, budgets | P1 | VERIFIED | router/failure/breaker tests; budget reservation failures classified non-retryable (R-12) |
| MCP-1 | Read-only MCP stdio server (JSON-RPC 2.0) | P2 | VERIFIED | mcp tests |
| SKILL-1 | Agent Skills discovery/provisioning | P2 | VERIFIED | skills/model tests |
| DOC-2 | Second review hardening (API body validation, stream breaker, assignment race, verify env, init config) | P1 | VERIFIED | tests added; full suite PASS |
| DOC-3 | Third review hardening (Reconcile statuses, skill name validation, evidence validation, CLI print-after-commit, worker/cancel/reassign guards) | P1 | VERIFIED | tests added; full suite PASS |
| DOC-4 | Fourth review hardening (backlog project filter, backlog validation, global no-progress reset, budget validation, problem validation) | P1 | VERIFIED | tests added; full suite PASS |
| DOC-5 | Fifth review hardening (backlog partial PUT, read-only reconstruct, R0 mapping, cost ceiling, worker assignment guards, config validation) | P1 | VERIFIED | tests added; full suite PASS |
| DOC-6 | Sixth review hardening (foreign-host ASSIGNED preservation, heartbeat CAS, decision validation, top-level evidence check, accepted-project integration freeze) | P1 | VERIFIED | tests added; full suite PASS |
| DOC-7 | Seventh review hardening (subproject graph validation, Windows-safe fixer traversal) | P1 | VERIFIED | tests added; full suite PASS |
| DOC-8 | Eighth review hardening (task mode validation, discovery persistence validation, backlog risk validation, decomposition bounds) | P1 | VERIFIED | tests added; full suite PASS |
| DOC-9 | Ninth review hardening (persistent breaker on discovery/prioritize/decompose/autofix, project workspace validation, evidence task ownership) | P1 | VERIFIED | tests added; full suite PASS |
| DOC-10 | Tenth review hardening (autofix risk inheritance, input validation for tasks/evidence/workers, project-scoped continuity summaries, deterministic ordering) | P1 | VERIFIED | tests added; full suite PASS |
| DOC-11 | Eleventh review hardening (atomic assignment/completion, context-window check on stream/structured, untrusted prioritization clamp) | P1 | VERIFIED | tests added; full suite PASS |
| DOC-12 | Twelfth review hardening (CircularRoot derivation for standalone store paths) | P2 | VERIFIED | test added; full suite PASS |
| DOC-13 | Thirteenth review hardening (integration dependency order, duplicate integration refusal, validation of out-of-order integration) | P1 | VERIFIED | test added; full suite PASS |
| DOC-14 | Fourteenth review hardening (deterministic API list ordering) | P2 | VERIFIED | test added; full suite PASS |
| DOC-15 | Fifteenth review hardening (client-asserted integration rejected, integration evidence required, backlog link ownership, discovery/prioritize/decompose mode gating) | P0 | VERIFIED | tests added; full suite PASS |
| DOC-16 | Sixteenth review hardening (API body limit, trailing-JSON rejection, HTTP server read/idle timeouts) | P1 | VERIFIED | tests added; full suite PASS |
| DOC-17 | Seventeenth review hardening (worker profile validation, client load ignored) | P2 | VERIFIED | tests added; full suite PASS |
| DOC-18 | Eighteenth review hardening (parallelism flag validation) | P2 | VERIFIED | full suite PASS |
| DOC-19 | Nineteenth review hardening (manual COMPLETED requires verified PASS evidence) | P0 | VERIFIED | test added; full suite PASS |
| DOC-20 | Twentieth review hardening (CLI evidence task ownership parity) | P1 | VERIFIED | full suite PASS |
| DOC-21 | Twenty-first review hardening (deterministic evidence/task/MCP list ordering) | P2 | VERIFIED | test added; full suite PASS |
| DOC-22 | Twenty-second review hardening (parallel/journal validation, problem task ownership) | P1 | VERIFIED | full suite PASS |
| DOC-23 | Twenty-third review hardening (workspace inspect/verify mode gating) | P1 | VERIFIED | test added; full suite PASS |
| DOC-24 | Twenty-fourth review hardening (partial execution update preserves output/result) | P1 | VERIFIED | test added; full suite PASS |
| MODEL-2 | Provider-aware prompt cache optimization: stable/dynamic prompt separation, deterministic component hashing, provider-specific cache_control (Anthropic), OpenAI cached_tokens usage parsing, cache cost/savings accounting, truthful reported-vs-unreported metrics | P1 | VERIFIED | `internal/models/prompt.go`, router cache metrics, engine stable-prefix tests (E2); live provider cache hits NOT_TESTED |
| SELF-1 | Praxion manages itself as a Circular project: workspace registration, inspection findings → problems/backlog/tasks, execution evidence, recovery, plan synchronization | P1 | VERIFIED | repository registered as project `praxion` via actual CLI/persistence; inspect/verify/evidence/circular flows exercised (E1/E2) |
| DOC-25 | Provider-aware prompt cache optimization (MODEL-2) + self-management verification (SELF-1) | P1 | VERIFIED | new tests added; full suite PASS; live cache hits NOT_TESTED |
| REVIEW-1 | Final verification: provider prompt_cache validation, self-management flows, full suite/race/cross-compile | P1 | VERIFIED | `go test ./... -count=1`, `-race`, Windows/macOS cross-compile, CLI doctor/validate PASS |
| MODEL-2A | Prompt-cache acceptance: present-vs-absent metric parsing, Anthropic token total/cost correctness, component-change invalidation, dynamic isolation | P1 | VERIFIED | `TestCacheFieldsZeroVsAbsent`, `TestPromptComponentChangeInvalidatesStableHash`, `TestChatParsesAnthropicCacheUsage` (E2); live cache hits NOT_TESTED |
| SELF-1A | Self-management lifecycle exercised end-to-end (inspect → problem → requirement/task → Harness execution → VERIFIED evidence → crash interrupt/recover without repeat → circular update/validate) | P1 | VERIFIED | real CLI runs on registered `praxion`/`self2` projects; `doctor`, `circular validate` PASS (E1/E2) |
| API-ROUTER-1 | API-centric intelligent router: independent endpoint identity, dual-scope config (project replaces system; invalid local hard error), dual-scope experience stores with isolation/no double counting, FREE/PAID authorization with limits, confidence-aware verified-performance selection, explainable decisions, bounded failover, CLI/REST observability | P1 | VERIFIED | `internal/apirouter` + engine tests (E2); live provider/runtime NOT_TESTED |
| API-ROUTER-2 | Router data quality: recent-window degradation detection and scoring blend, paid token limit enforced at selection/dispatch, estimated vs actual cost in evidence | P1 | VERIFIED | `TestPaidTokenLimitEnforced`, `TestRecentDegradationDetectedAndPenalized`; full suite PASS |
| API-ROUTER-3 | Router observability: persisted decision audit trail (CLI/REST), explicit provider usage presence (missing usage never measured zero) | P2 | VERIFIED | `TestAPIRouterRecordsDecisionAndMissingUsageNotMeasured`; full suite PASS |
| REAL-PROVIDER-1 | Live provider smoke validation with environment credentials: FREE endpoint completion with token/latency/cost observation; 402 QUOTA non-retryable; 429 RATE_LIMITED with backoff; dual-scope observation recorded | P1 | VERIFIED (smoke) | live CLI runs on 2026-12-22 (E1); real cache hits NOT_TESTED |
| ROUTER-AUDIT-1 | Decision audit persistence hardening (append-only random IDs, bounded queries, identity fields, no sensitive payload) and paid estimated-vs-reported accounting with additive migration | P0 | VERIFIED | `TestDecisionAuditTrailPersistentBoundedAndRedacted`, `TestPaidUnknownUsageCountsEstimateAgainstCeiling`; full suite PASS |
| FINANCIAL-1 | Durable per-attempt paid reservations with atomic pre-dispatch reservation, idempotent reconciliation, conservative unknown-usage accounting, crash-recovery reconciliation, authorized-paid-failover enforcement, CLI/REST inspection | P0 | VERIFIED | `TestReservationLifecycleAndIdempotency`, `TestReservationUnknownUsageAndPreDispatchRelease`, `TestConcurrentReservationsCannotExceedAuthorization`, `TestInterruptedReservationReconcilesConservative`, `TestPaidFailoverRequiresOwnAuthorization`; full suite PASS |
| FINANCIAL-2 | Pre-dispatch failure classification for paid reservations (only proven never-sent failures release estimates), unified reservation schema opener | P0 | VERIFIED | `TestPaidCredentialMissingReleasesReservation`; full suite PASS |
| EVIDENCE-1 | Legacy model-task evidence distinguishes provider-reported cost from unreported usage (`cost_usd=unknown`) | P2 | VERIFIED | engine suite PASS |
| FINANCIAL-3 | Exactly-once reconciliation under concurrent finalizers (conditional state transition); reconciliation failure after a successful call is recorded, never repeated | P0 | VERIFIED | `TestConcurrentFinalizeAccountsExactlyOnce` (count=3); full suite PASS |
| FINANCIAL-4 | Authorization ceiling change audit trail (`authorization_events`) and overrun detection blocking further paid reservations | P0 | VERIFIED | `TestAuthorizationChangeIsAuditedAndOverrunSurfaced`; full suite PASS |
| FINANCIAL-5 | Project budget ledger charges a conservative estimate for unknown-usage model calls (never zero) while preserving reservation reconciliation | P0 | VERIFIED | `TestAPIRouterUnknownUsageChargesConservativeBudgetEstimate`; full suite PASS |
| FINANCIAL-6 | Legacy model/autofix/discovery/prioritize/decompose budget ledger charges conservative estimate when provider usage is absent | P1 | VERIFIED | engine suite PASS |
| SECURITY-1 | `praxion serve` refuses non-loopback listen addresses without `PRAXION_API_TOKEN` | P0 | VERIFIED | `TestValidateListenAddr`; full suite PASS |
| OPS-1 | Capability reporting updated with router operations and explicit non-implemented list; live free-endpoint end-to-end verification repeated at 0.22.47 | P2 | VERIFIED | live CLI run (E1) + API test suite PASS |
| OBSERVABILITY-1 | Paid authorization inspection via CLI/REST with remaining ceilings and deterministic ordering | P2 | VERIFIED | `TestListAuthorizationsDeterministic`; full suite PASS |
| RECOVERY-1 | Crash recovery reconciles dead-executor paid reservations to OUTCOME_UNKNOWN with conservative estimate retained and remaining ceiling reduced | P0 | VERIFIED | `TestCrashRecoveryReconcilesPaidReservationConservatively`; full suite PASS |
| BUDGET-1 | Cost-limit checks count spent + in-flight reservations for both engine ceiling and project budget | P1 | VERIFIED | engine suite PASS |
| FINANCIAL-7 | Interrupted reservations distinguish NOT_DISPATCHED (release estimate) from DISPATCHED (OUTCOME_UNKNOWN, conservative estimate retained) | P0 | VERIFIED | `TestInterruptedNotDispatchedReservationReleasesEstimate` + updated dispatched test; full suite PASS |
| FINANCIAL-8 | Checkpoint restore preserves monotonic project spent/reserved ledger (no accounting rewind) | P0 | VERIFIED | `TestCheckpointRestorePreservesFinancialLedger`; full suite PASS |
| FINANCIAL-9 | Ambiguous failed dispatched API-router calls charge a conservative estimate to the project budget ledger (only proven pre-dispatch failures are free) | P0 | VERIFIED | `TestFailedDispatchedAPICallChargesConservativeBudgetEstimate`; full suite PASS |
| ROUTER-FEEDBACK-1 | Failed attempts failing acceptance record task_success=false on endpoint observations; HTTP success and task outcome stay distinct | P1 | VERIFIED | `TestAPIRouterVerifyFailureRecordsFailedTaskOutcome`; full suite PASS |
| RECOVERY-2 | Retry exhaustion honors per-task `max_retries` with engine default fallback | P1 | VERIFIED | `TestEffectiveMaxRetriesHonorsTaskOverride` + engine suite PASS |
| STORE-1 | Random observation IDs prevent timestamp collisions; execution-level dedup preserved; overrun error precedence in reservation | P0 | VERIFIED | `TestConcurrentObservationsSameEndpointNotDropped`; full suite PASS |
| FINANCIAL-10 | Reservation request identity + model/provider provenance; SQLITE_BUSY retry on observation inserts | P1 | VERIFIED | apirouter/engine/full suite PASS |
| FINANCIAL-11 | Budget rejection and dispatch-marker failure release paid reservation estimate and project budget reservation (no leak) | P0 | VERIFIED | `TestBudgetRejectionReleasesPaidReservation`; full suite PASS |
| BUDGET-2 | Unified budget pre-check (spent + reserved) across legacy model and model-driven cycle paths | P1 | VERIFIED | engine suite PASS |
| FINANCIAL-12 | Authorization audit events reference the stored authorization ID; query errors propagated | P2 | VERIFIED | apirouter suite PASS |
| SECURITY-2 | Secrets file writes refuse corrupt/unparseable files, validate path/name, enforce 0600 | P0 | VERIFIED | `TestSecretsFileSetRefusesCorruptFile`; full suite PASS |
| OPS-2 | Cost-estimate prompt hygiene and `api experience --scope` validation | P2 | VERIFIED | cli/engine/apirouter suites PASS |
| OPS-3 | Doctor validates and reports API router config scope, hard error on invalid local config | P2 | VERIFIED | `TestAPIConfigHealth`; full suite PASS |
| INSPECT-1 | Marker scanner ignores comment delimiters inside quoted strings (no false TODO/FIXME findings) | P2 | VERIFIED | `TestMarkerInsideQuotedStringNotReported`; full suite PASS |
| INSPECT-1 | Historical marker finding re-evaluation: SUPERSEDED state with reason/evidence, corrected-scanner recheck, genuine preserved, unreproducible untouched, idempotent | P1 | VERIFIED | `TestReevaluateInspectionFindingsPreservesHistory`; ran on Praxion project (40 checked, 10 superseded, 30 preserved) |
| INSPECT-2 | Lexical scanner tracks multi-line raw strings and block comments; conservative lexical limits documented | P1 | VERIFIED | `TestMarkerInsideMultilineRawStringNotReported`, `TestMarkerInsideQuotedStringNotReported` |
| CIRCULAR-1 | No-progress stop provenance (reason+fingerprint) and deterministic resumption on changed state, bounded on unchanged state | P0 | VERIFIED | `TestNoProgressStopAndResumeOnNewRequirement` |
| INSPECT-3 | Marker must begin comment content (prose mentions excluded); out-of-scope historical findings superseded | P1 | VERIFIED | `TestMarkerInProseCommentNotReported`; full suite PASS |
| CIRCULAR-2 | Reassessment-gated resumption, requirement/problem materialization into linked tasks, semantic fingerprint, diagnostics, end-to-end CLI scenarios | P0 | VERIFIED | `lifecycle_e2e_test.go`, `TestReassessNoActionableStaysStopped`, `TestFingerprintIgnoresExecutorRuntimeNoise`; full suite PASS |
| CIRCULAR-3 | E2E dependency ordering and ACCEPTED-project completion short-circuit | P1 | VERIFIED | `TestE2EDependencyUnlocksAfterCompletion`, `TestAcceptedProjectShortCircuitsContinue`; full suite PASS |
| CIRCULAR-4 | Materialized problem lifecycle transitions and approval gate preserved; stable materialized workspaces | P1 | VERIFIED | `TestMaterializedProblemKeepsRiskAndApprovalGate`; full suite PASS |
| SECURITY-3 | Workspace containment at execution boundary (root/traversal/symlink escape rejected); evidence-gated dependency readiness; transactional concurrent materialization | P0 | VERIFIED | `TestWorkspaceContainmentAtExecutionBoundary`, `TestEvidenceDependencyRequiresVerifiedPassFromSameProject`, `TestConcurrentMaterializationCreatesOneTask`, `TestE2EEvidenceDependencyGating`; full suite PASS |
| SECURITY-4 | Approval digest coverage verified for verify/workspace/risk/mode/timeout/evidence-deps/resources/prompt/model | P0 | VERIFIED | `TestDigestCoversWorkspaceVerifyRiskAndEvidenceDeps`; full suite PASS |
| SECURITY-5 | Manual evidence rejects forged VERIFIED PASS for tasks; materialization workspace/link stable across reassessment and restart | P0 | VERIFIED | `TestMaterializedWorkspaceStableAcrossReassessmentAndRestart`, `TestMaterializationIsSingleTransaction`, updated API evidence test; full suite PASS |
| SECURITY-6 | Problem API create clears client task_id/status/resolved_at; lifecycle linkage is Praxion-owned | P1 | VERIFIED | `TestCreateProblemCannotForgeTaskLinkOrStatus`; full suite PASS |
| SECURITY-7 | Post-approval mutation of command/verify/workspace invalidates readiness (re-approval required) | P0 | VERIFIED | `TestApprovalInvalidatedByPostApprovalMutation`; full suite PASS |
| CIRCULAR-5 | Reassessment is read-only for task materialization in OBSERVE/PLAN/REVIEW/RECOVERY modes | P1 | VERIFIED | `TestReassessHonorsOperatingMode`; full suite PASS |
| SECURITY-8 | CLI task creation validates evidence-dependency task ownership | P1 | VERIFIED | `TestE2EUnknownEvidenceDependencyRejected`; full suite PASS |
| SECURITY-9 | API task creation validates evidence-dependency ownership (unknown/cross-project rejected) | P1 | VERIFIED | `TestCreateTaskValidatesEvidenceDependencyOwnership`; full suite PASS |
| DOC-1 | Docs synchronized with implementation (EN + FA README, CHANGELOG, governance, runbook) | P2 | VERIFIED | updated after review (R-14) |
| PLAT-1 | Linux runtime acceptance | P1 | VERIFIED | full Go test suite on linux/amd64 |
| PLAT-2 | Windows/macOS runtime acceptance | P3 | NOT_TESTED | cross-compile only (`make dist`) — environment unavailable |
| REMOTE-1 | Remote/multi-host workers with secure transport | P3 | DEFERRED | explicitly not implemented and not claimed in README/capabilities |

## 🐞 Outstanding problems

Status legend: NOT_STARTED / IN_PROGRESS / IMPLEMENTED / VERIFIED.

- R-01 (P0) FIXED+VERIFIED: API `POST /tasks` clears `approved_digest` and validates risk R0..R3; tests added.
- R-02 (P0) FIXED+VERIFIED: `core.ApprovalRequired` drives CLI/API approve; ASSISTED R1 approvable.
- R-03 (P1) FIXED+VERIFIED: `core.Version` = release version; test added.
- R-04 (P0) FIXED+VERIFIED: digest excludes attempt/runtime fields; package mutations still invalidate; test added.
- R-05 (P0) FIXED+VERIFIED: precheck requires `Retries > 0`; tests updated/added.
- R-06 (P1) FIXED+VERIFIED: progress increment + backlog/problem sync; test added.
- R-07 (P1) FIXED+VERIFIED: JSON argv with legacy fallback; test added.
- R-08 (P1) FIXED+VERIFIED: cycle/inspection/autofix mode-gated; test added.
- R-09 (P0) FIXED+VERIFIED: `discovery.RiskClass` maps words; backlog validation rejects non-R classes; tests added.
- R-10 (P2) FIXED+VERIFIED: project-scoped counts, no hardcoded revision.
- R-11 (P2) FIXED+VERIFIED: `filepath.Separator`.
- R-12 (P2) FIXED+VERIFIED: `models.BudgetFailure` on reservation failure.
- R-13 (P2) FIXED: resolved workspace stored; Bearer prefix required.
- R-14 (P2) FIXED+VERIFIED: classification set on execution/verify/model/autofix evidence.
- R-15 (P2) FIXED+VERIFIED: invalid proposals dropped; test added.
- R-16 (P3) RESOLVED: `./circular/PLAN.md` created.

## 👀 Recorded non-blocking observations

- `internal/harness TestLocalKillsProcessGroup` is timing-sensitive under `-race`; passed 3/3 without race. Not a product defect.
- Windows/macOS runtime not verified (`NOT_TESTED`); cross-compile only.
- Live providers not exercised in this cycle (no credentials assumed); model HTTP paths verified via httptest fakes.

## 🏁 Final state

- Version: 0.22.77
- Git: milestone commits on main `1f94ed3`, `9740fa9`; no push performed
- Build: `go build ./...` PASS; `go vet ./...` PASS
- Tests: `go test ./... -count=1` PASS; `-race` PASS
- Cross-compile: windows/amd64, darwin/arm64 PASS
- Remaining NOT_TESTED: native Windows/macOS runtime, real provider-side cache hits
- DEFERRED: remote/multi-host workers (not claimed in capabilities)
- Working tree: implementation and docs committed; `.circular/context.json` is runtime continuity (not committed)


## Final reliability completion (0.22.74)

| Requirement | Status | Evidence |
| :--- | :--- | :--- |
| Command execution workspace containment | ✅ VERIFIED | `TestWorkspaceContainmentAtExecutionBoundary` (traversal, symlink, root) |
| R2/R3 approval integrity + digest coverage | ✅ VERIFIED | `TestDigestCoversWorkspaceVerifyRiskAndEvidenceDeps`, `TestApprovalInvalidatedByPostApprovalMutation` |
| Transactional / concurrent materialization | ✅ VERIFIED | `TestMaterializationIsSingleTransaction`, `TestConcurrentMaterializationCreatesOneTask` |
| Workspace stability across reassessment/restart | ✅ VERIFIED | `TestMaterializedWorkspaceStableAcrossReassessmentAndRestart` |
| Evidence-gated dependencies | ✅ VERIFIED | `TestEvidenceDependencyRequiresVerifiedPassFromSameProject`, `TestE2EEvidenceDependencyGating` |
| Manual evidence forgery rejected | ✅ VERIFIED | updated API evidence test, CLI/API validation |
| Problem create cannot forge linkage/status | ✅ VERIFIED | `TestCreateProblemCannotForgeTaskLinkOrStatus` |
| Circular recovery / reassessment E2E | ✅ VERIFIED | `cmd/praxion/lifecycle_e2e_test.go`, `TestSeparateProcessRestartContinuity` |
| API Router financial/audit regression | ✅ VERIFIED | apirouter + engine tests, `-race` |
| Native Windows/macOS runtime | ⏳ NOT_TESTED | cross-compile only |
| Real provider-side cache hits | ⏳ NOT_TESTED | no credentials; free endpoint reported 0 cache |
| LLM Routing Advisor / advanced stats / remote workers | 🚫 DEFERRED | not claimed in `/capabilities` |
