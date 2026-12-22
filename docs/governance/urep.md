# 🧾 UREP — Universal Reliability Governance

> Implementation notes. Core rule, enforced in code: **no material claim is verified merely because it was asserted** — by a model, a report, or a task label.

## 📋 Contents

- [Evidence model](#-evidence-model)
- [Risk and authorization](#-risk-and-authorization)
- [Honest reporting](#-honest-reporting)
- [Acceptance states](#-acceptance-states--resilience-architecture)


## 🧪 Evidence model

Every harness execution writes an evidence record:

- `Claim` — precisely scoped ("Task command exited with status 0"), never
  broader than what was observed.
- `Level` — E1..E6 per the UREP table. Automatic execution evidence is E2.
- `Outcome` — PASS / FAIL / NOT_RUN / NOT_APPLICABLE.
- `Output`, `ExitCode`, `Environment`, `Limitations` — what was actually
  observed, including truncation.
- `Digest` — SHA-256 integrity fingerprint.

Classification discipline:

- A task with a verification command that passes is completed with
  classification **VERIFIED** (for the acceptance claim).
- A task whose command merely exits 0 completes as **INFERRED**, with the
  recorded limitation that exit status does not prove acceptance.
- Evidence claims never overstate: exit 0 proves exit 0, not correctness.

Manual evidence (`praxion evidence add`) requires an explicit claim, source,
level and classification — the operator asserts provenance, Praxion records it.

## 🔐 Risk and authorization

- R0/R1 tasks execute under configured limits.
- R2/R3 tasks execute only after `praxion task approve <id>`, which stores a
  digest of the exact task package. Any later mutation to command, verify,
  workspace, resources, risk, timeout, or dependencies invalidates the approval
  and the task is gated again. Execution-attempt/runtime fields (retries,
  failure kind, retry cooldown, continuation package, executor pid/host/
  heartbeat) are excluded from the digest so a transient attempt does not
  revoke an approval of the unchanged package. Clients cannot submit an
  approval digest when creating a task.
- The state machine, dependency graph, approval digests, and conflict rules are
  deterministic: no model output can bypass them.

## 📣 Honest reporting

- `praxion report` lists incomplete work explicitly; absence of reported work
  is labeled as not being proof of acceptance.
- `praxion doctor` verifies storage integrity, journal continuity and digests —
  claims about state integrity are themselves evidence-checked.

## ✅ Acceptance states — resilience architecture

| Capability | State | Evidence |
| :--- | :--- | :--- |
| Task/Agent lifecycle separation (WAITING/BLOCKED preservation) | ✅ VERIFIED | engine tests 0.21.5 (E2) |
| Auth 401 preserves Task, resumes after credential fix | ✅ VERIFIED | TestAuthFailurePreservesTaskAndRecoversAfterCredentialFix (E2) |
| Invalid request no blind retry, Task recoverable | ✅ VERIFIED | TestInvalidRequestDoesNotBlindRetryTaskRemainsRecoverable (E2) |
| Context exhaustion recoverable via continuation package | ✅ VERIFIED | TestContextExhaustionRecoversViaContinuationPackage (E2) |
| Output truncation continuation, partial preserved | ✅ VERIFIED | TestOutputTruncationRecoversFromPreservedPartial (E2) |
| Stream missing marker / sequence gap | ✅ VERIFIED | models failure tests 0.21.9 (E2) |
| Persistent circuit breaker across restart | ✅ VERIFIED | TestPersistentBreakerOpensAndSurvivesRestart (E2) |
| Provider fallback with authorization allow-list | ✅ VERIFIED | breaker tests 0.21.7 (E2) |
| Crash reconciliation, no repeat of completed work | ✅ VERIFIED | lifecycle tests 0.22.x (E2) |
| Worker reassignment without duplicate Task | ✅ VERIFIED | lifecycle tests 0.22.1 (E2) |
| Harness crash classification | ✅ VERIFIED | resilience tests 0.22.2 (E2) |
| Worker disappearance release | ✅ VERIFIED | lifecycle tests 0.22.4 (E2) |
| Concurrent recovery duplicate prevention | ✅ VERIFIED | lifecycle tests 0.22.5 (E2) |
| End-to-end autonomous defect fix + restart recovery | ✅ VERIFIED | TestAutonomousDefectFixWithFailureAndRestartRecovery (E2, fake provider) |
| Separate-process restart, mutation completed before death, no repeat | ✅ VERIFIED | TestSeparateProcessRestartContinuity (E2, separate process) |
| Separate-process worker dies before mutation, mutation runs once | ✅ VERIFIED | TestSeparateProcessWorkerDiesBeforeMutation (E2, separate process) |
| Cross-compilation Windows/macOS | ✅ VERIFIED (build only) | `GOOS=windows`/`GOOS=darwin go build ./...` (E1) |
| Real-provider probe/model discovery | ✅ VERIFIED (E1) | live probes: deepseek 2 models, openrouter 451, gemini 75 (0.22.8) |
| Real-provider error classification (402/429/503/404/truncation) | ✅ VERIFIED (E1) | live chats 0.22.8: QUOTA, RATE_LIMITED, PROVIDER_UNAVAILABLE, UNKNOWN_MODEL, OUTPUT_LIMIT |
| Real-provider model completion | ✅ VERIFIED (E1) | live `praxion model chat` OpenRouter recursive/flint-v1.1:free "OK" (0.22.9) |
| Real-provider end-to-end model-driven workflow | ✅ VERIFIED (E1/E2) | live cycle: failed-test discovery -> Problem -> Task -> real model fix -> `go test` VERIFIED -> second cycle no repeat (0.22.9) |
| Cross-platform runtime (Windows/macOS) | ⏳ NOT_TESTED | cross-compiles; runtime not verified on this machine |
