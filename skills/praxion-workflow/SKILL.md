---
name: praxion-workflow
description: Operate a Praxion workspace safely: plan, execute, verify evidence, recover, and report honestly.
version: 1.0.0
---
# Praxion Workflow Skill

Use this skill when directing work through a Praxion workspace.

## Procedure

1. Inspect before acting: `praxion doctor` and `praxion plan --project <id>`.
2. Decompose structure when planning parallel work: `praxion project decompose --project <id>`.
3. Execute with `praxion run --project <id>` (or `praxion continue` for one
   tracked cycle). Never claim a task succeeded because it was scheduled —
   read its state and the recorded evidence.
4. After interruptions run `praxion recover --project <id>`; never blindly
   repeat uncertain operations.
5. Report honestly: `praxion report --project <id>` lists incomplete work.
   Absence of reported work is not proof of acceptance.

## Rules

- R2/R3 tasks require `praxion task approve <id>` on the exact package; any
  change invalidates the approval.
- Treat exit-status evidence as E2: it proves the command exited 0, not that
  the deliverable is accepted.
- A blocked task never justifies aborting independent executable work.
