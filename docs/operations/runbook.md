# 🛠️ Operations Runbook

> Day-2 operations for Praxion. Legend: ✅ verified · 🟡 partial · ⏳ not tested · 🚫 deferred

## 📋 Contents

- [Requirements](#-requirements)
- [Daily operation](#-daily-operation)
- [Waiting / blocked tasks](#-task-waiting--blocked-states)
- [Crash recovery](#-after-a-crash--interruption)
- [No-progress](#-no-progress-termination)
- [Configuration](#-configuration)
- [REST API](#-local-rest-api)
- [Limitations](#-known-limitations-verified-not-hidden)


## 📦 Requirements

- Go 1.26+ (build); the SQLite driver is embedded (`modernc.org/sqlite`), no
  `sqlite3` binary is required at runtime; POSIX shell for task commands that
  use `sh -c` on Unix.

## 🌅 Daily operation

```sh
praxion doctor                 # storage + journal integrity first
praxion plan --project P       # inspect before executing
praxion run --project P        # or: praxion continue --project P
praxion report --project P
```

## ⏳ Task waiting / blocked states

A failed execution attempt does not fail the Task. Inspect `praxion task inspect
<id>`: the Task is `WAITING` (or `BLOCKED` when retry budget is exhausted) with
`failure_kind`, `retry_after_secs`, `next_retry_at`, `reason`, and a persisted
`continuation` package. After resolving an external blocker (credential,
budget, provider outage):

```sh
praxion model health <provider>      # inspect circuit state / cooldown
praxion model reset <provider>       # close circuit after external resolution
praxion task state <id> --to READY --reason "blocker resolved"
praxion run --project P
```

## ♻️ After a crash / interruption

```sh
praxion recover --project P
```

RUNNING tasks whose recorded executor process no longer exists are requeued for
a bounded retry; tasks on foreign hosts or with live executors are preserved
and reported. Nothing is blindly repeated: liveness is probed before requeue.

## 🛑 No-progress termination

After 10 (configurable) consecutive `praxion continue` commands without
meaningful progress, the lifecycle stops. All state is preserved. Issue any
other praxion command (e.g. create a task or approve one) to reset the counter,
or `praxion activate --project P` to resume.

## ⚙️ Configuration

`.praxion/config.json`:

```json
{
  "parallelism": 2,
  "no_progress_threshold": 10,
  "max_retries": 2
}
```

Validate with `praxion config validate`.

## 🌐 Local REST API

```sh
praxion serve --addr 127.0.0.1:7331   # set PRAXION_API_TOKEN to require auth
# non-loopback addresses are refused unless PRAXION_API_TOKEN is set
curl -s localhost:7331/health
curl -s -X POST localhost:7331/projects -d '{"name":"p","objective":"o"}'
curl -s -X POST localhost:7331/executions -d '{"project_id":"<id>"}'
```

Every API mutation flows through the same journaled store and governance as
the CLI; the API cannot bypass the state machine, dependency validation, or
risk policy. Bind to localhost only; the API performs no TLS and assumes a
trusted local network (use a reverse proxy for anything beyond that).

## 🚧 Known limitations (verified, not hidden)

- Storage is embedded SQLite (`modernc.org/sqlite`): no external `sqlite3`
  binary is needed. Schema is applied idempotently and additive migrations
  preserve existing databases.
- Windows builds compile (process handling via taskkill) but runtime behavior
  is not verified on this machine; macOS likewise.
- The harness runs argv without a shell: shell features (pipes, globs, `$VAR`)
  require `sh -c '...'` explicitly, and quoting in `--command` follows the
  CLI's own parser (single/double quotes honored, no escapes).
- Bounded output is 64 KiB per execution; longer output is truncated and the
  evidence records the truncation.
- Parallelism is conflict-aware, not a work-stealing queue: conflicting tasks
  run in later rounds of the same cycle.
- `MaxRetries` counts additional attempts after the first failure (a task with
  `max_retries: 2` may run up to 3 times within one cycle, then stays BLOCKED
  for intervention — never FAILED).
