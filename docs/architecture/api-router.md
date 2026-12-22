# 🔀 API-Centric Intelligent Router

> **API Performance First — Model Specifications Second.**
> The unit of evaluation is an independently identifiable API endpoint.

## 🧭 Configuration scopes

| Scope | Path | Rule |
| :--- | :--- | :--- |
| Project | `.praxion/apis.json` | If valid, **completely replaces** system config |
| System | `$XDG_CONFIG_HOME/praxion/apis.json` | Used only when no project config exists |
| Override | `PRAXION_SYSTEM_APIS` | Points to an explicit system config file |

- Invalid project config is a **hard error** — never a silent fallback.
- Registries are never merged.
- Credentials are referenced by environment variable name (`api_key_env`), never stored in JSON.
- `praxion api config inspect` reports active scope, path, and reason.

## 💧 Dual-scope experience

| Store | Default path | Scope |
| :--- | :--- | :--- |
| Project | `.praxion/experience/experience.db` | Filtered to the current project |
| System | `$XDG_CONFIG_HOME/praxion/experience.db` (`PRAXION_SYSTEM_EXPERIENCE`) | Spans all projects |

Both are consulted for routing and updated after executions. Duplicate
observations are prevented by `UNIQUE(scope, execution_id, endpoint_id)`; merges
de-duplicate by `(execution_id, endpoint_id)`; missing metrics stay distinct
from measured zero.

## 💰 Free vs Paid

| Billing | Authorization | Notes |
| :--- | :--- | :--- |
| `FREE` | None per task | Still subject to quotas, rate limits, resource limits |
| `PAID` | Required per task + endpoint | Cost and token ceilings enforced at selection and pre-dispatch. Reported usage and estimated reservations (unknown-usage or failed dispatched calls) are tracked separately; remaining ceilings count both |

```
praxion api authorize paid --project P --task T --endpoint E --max-cost USD --max-tokens N
```

Estimated and actual cost are recorded separately (`estimated_cost_usd`, `cost_usd`).
Unauthorized paid endpoints are never selected as fallback.

## 🎯 Selection algorithm

1. Deterministic filter: excluded → capabilities → context window → category → cost ceiling → paid authorization.
2. Gather stats scoped to configured model revision (`unknown` if not reported), preferring task-category observations.
3. Score: confidence-weighted success rate; recent-window blend; degradation penalty; quality bonus; cost penalty; bounded exploration for unmeasured endpoints.
   Decisions are persisted append-only with their full candidate/reason payload (IDs, scores, stats, identity; no prompts/credentials) and exposed via `praxion api decisions [--task T] [--limit N]` / `GET /api/decisions` (bounded, default 1000, max 5000).
4. Sort by score, then expected cost, then endpoint ID.
5. Return an explainable `Decision` with per-candidate rejection reasons.

## 🖥️ Interfaces

| Interface | Surface |
| :--- | :--- |
| CLI | `praxion api config inspect\|validate`, `api endpoints`, `api experience`, `api route`, `api authorize paid`, `api decisions` |
| REST | `GET /api/config`, `GET /api/endpoints`, `GET /api/experience`, `POST /api/route`, `POST /api/authorize`, `GET /api/decisions` |
| Engine | `runModelTaskViaAPIRouter`: select → authorize/budget → dispatch → record both scopes → optional failover |

## 🧪 Acceptance

- ✅ Config resolution, override, invalid-local error, schema validation — E2 tests
- ✅ Independent endpoint profiles for same model; dual-scope isolation/merge — E2 tests
- ✅ Free/paid authorization and cost/token ceilings; degradation detection — E2 tests
- 🟡 Live provider smoke validation (OpenRouter): FREE endpoint completed with real reported tokens/latency; paid 402 classified QUOTA non-retryable; 429 classified RATE_LIMITED with backoff — E1/E2
- ⏳ Real provider-side cache hits — not observed (verified endpoint reported `cached_tokens=0`)


## 💳 Paid reservation lifecycle

| State | Meaning |
| :--- | :--- |
| `NOT_DISPATCHED` | Reservation persisted, request not yet marked sent |
| `DISPATCHED` | Request sent; outcome pending |
| `SUCCEEDED_USAGE_REPORTED` / `FAILED_USAGE_REPORTED` | Provider reported usage; estimate released, measured usage charged |
| `SUCCEEDED_USAGE_UNKNOWN` / `FAILED_USAGE_UNKNOWN` | Provider usage absent; conservative estimate retained |
| `OUTCOME_UNKNOWN` | Executor died with outstanding reservation; estimate retained |
| `RECONCILED` | Pre-dispatch failure proven; estimate fully released |

- Authorization ceilings are enforced against `used + estimated`; `ReserveAttempt`
  inserts the reservation and consumes the estimate atomically before dispatch.
- `FinalizeReservation` is idempotent: terminal reservations are never
  re-accounted, so retries, failovers and recovery cannot double-charge or
  bypass limits.
- `praxion recover` reconciles dead-execution reservations: `NOT_DISPATCHED`
  (dispatch marker is persisted before the call) releases its estimate;
  `DISPATCHED` becomes `OUTCOME_UNKNOWN` and keeps the conservative estimate
  consumed. Audit: `praxion api reservations [--task T]`,
  `GET /api/reservations`, `praxion api authorizations [--task T]`,
  `GET /api/authorizations`.
- Authorization changes are appended to `authorization_events`; reported usage
  above ceiling is surfaced by `Overrun()` and blocks new reservations until an
  explicit re-authorization is recorded.
