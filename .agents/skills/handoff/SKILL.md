---
name: handoff
description: Prepare a concise continuation document when asked to hand work to another session.
---

Tailor the handoff to the requested focus. If saving is allowed, use a new private file in the OS temporary directory outside the repository, restrict it to the current user and return its path. If the user requests no storage, provide the summary inline only. Never copy raw dialogue, logs, private configuration, host details or credentials. Follow [project privacy rules](../../../AGENTS.md#公开仓库与敏感信息保护).

Include the following as applicable.

- Goal, latest corrections, explicit method, acceptance conditions, constraints, authorized operations and pending decisions.
- Current branch, baseline and revision, relevant local changes, unrelated user work to preserve, active assignments, pending writes and resources. Use project-relative references.
- Verified outcomes and failures, with links to existing evidence and the exact version, scope and conditions it covers. Separate inference, skipped work and missing evidence. Reference specs, issues and reports instead of duplicating them.
- Remaining work, blockers and next action. On resume, check live ownership, Git, remote state and pending operations before retrying. Reuse unchanged evidence and reassess affected parts after drift.
- **Suggested skills** with reasons and prerequisites, or “none”. Suggestions grant no permissions and require no automatic invocation.

A handoff alone does not require a journal, a commit or external publication.
