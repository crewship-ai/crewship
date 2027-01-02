# Chat queue and memory intents

For operators of one Crewship server. Use it when a person reports that a
queued chat message never ran, after a restart, or when a memory write keeps
failing with `memory_conflict` or the server will not start because of
pending memory mutations.

User-facing behaviour is in
[Several people, one agent](../guides/multi-user-chat.mdx) and
[Memory System](../guides/agent-memory.mdx). This runbook names the tables,
commands and log lines that exist in the code; it does not invent repair
tools. **Every SQL statement here is read-only.** Do not edit these tables by
hand: the server's state machines rely on single conditional updates, and a
hand edit can start a message twice or publish memory a run no longer owns.

## Where to look

| What | Where |
|---|---|
| Queued chat messages | table `chat_queued_messages` (`state` is `queued`, `paused` or `starting`; `agent_id` set while it waits for its agent to finish elsewhere; `not_run_reason`; `client_message_id`) |
| Messages waiting for a model credential | table `chat_credential_waits` with an empty `reason` (`state` is `waiting` or `starting`) |
| Saved messages waiting for a free run place | the same table with `reason` = `place` |
| A first message queued by the New chat page | `chat_start_requests.queued_item_id` |
| What an agent is busy with | `crewship work list --agent <slug> --open`, `crewship work get <work-id>`; tables `work_items`, `work_attempts` (`lease_expires_at`, `generation`, `ended_at`). Routine steps and legacy assignments are not work items: `crewship agent runs <slug>`, `crewship run list`, `crewship routine runs <slug>` |
| Memory writes | table `memory_mutations` (`state` is `intent`, `renamed`, `confirmed` or `conflicted`); per-file anchor `memory_revisions` |
| Memory history of a file | `crewship memory log <workspace-id> <path>`, `crewship memory show`, `crewship memory restore` |

The database is the SQLite file the server uses, by default
`<data-dir>/crewship.db`. Open it read-only:

```sh
sqlite3 -readonly "<data-dir>/crewship.db"
```

## A queued chat message did not run

### 1. Look at the chat's queue

```sh
crewship chat queue list <chat-id>
crewship chat queue list <chat-id> --format json
crewship chat state <chat-id>
```

`STATE` tells you which case you are in:

- **`paused`**: nothing starts until the author acts. A paused queue follows a
  stopped or failed run in that chat, or a restart while the chat waited for
  its own run. An item with `not_run_reason` could not run as its author:
  `authority_revoked` (session or token revoked, member removed, chat audience
  changed), `authority_required` (no authority recorded), `author_busy` (the
  author's own run did not release in time). **Remedy:** the author runs
  `crewship chat queue send-now <chat-id> <item-id>` (or **Send now** in the
  chat), which uses their current access. Only the author can do that or remove
  the item; an operator cannot run it on their behalf.
- **`queued` with credential waits listed**: the chat is held behind a message
  waiting for a model credential (`held_reason: model_credential_missing` in
  the queue state). **Remedy:** add a credential that pays for the agent's
  model. The waiting message runs first, then the queue continues. A credential
  wait ends after 7 days with a note asking to send again.
- **`queued`, nothing else**: the item waits for its agent. Go to step 2.
- **`starting`**: the item is being handed to the agent. A chat starts one
  item at a time, so the rest of that chat waits behind it. Go to step 3 if it
  stays there.

### 2. The agent is busy

```sh
crewship work list --agent <slug> --open
```

A work item of the agent that is `starting` or `running` (a chat, webhook,
schedule or assignment admitted through the work queue) keeps it busy; an
agent runs one turn at a time. The queued message starts when that attempt
ends.

Routine steps and legacy assignments run outside the work queue and are not
in `work list`, but they still hold the agent's run lock and keep it busy. An
empty `work list` therefore does not mean the agent is free. Look for its
live runs too:

```sh
crewship agent runs <slug>      # the agent's runs, newest first
crewship run list               # recent runs across all agents
crewship routine runs <slug>    # a routine's recent invocations
```
 A live reply in
another chat of the agent keeps it busy too; its end wakes the waiting chats
the same way. Read the mailbox from the database:

```sql
-- Chats waiting for an agent, in the order the agent will take them
SELECT agent_id, chat_id, id, position, state, created_at
  FROM chat_queued_messages
 WHERE agent_id <> '' AND state IN ('queued', 'starting')
 ORDER BY agent_id, created_at;
```

The server wakes an agent's waiting chats when its run ends, and a sweep
every 30 seconds wakes any agent with waiting chats that is not running, as a
backstop. A waiting chat is skipped while it has a `starting` item, while one
of its messages waits for a credential, or while the work ledger cannot admit
a chat for that agent (the agent or the server's places are taken).

If `work list` shows an attempt that should have ended (its runtime is gone),
handle it with the existing work recovery. Read the item, verify that its
runtime is stopped, then record the outcome:

```sh
crewship work get <work-id>
crewship work resolve <work-id> --state failed --generation <n> \
  --runtime-stopped --reason "<evidence>"
```

`--state` is `succeeded`, `failed` or `cancelled`. When an attempt ends, the
agent's waiting chats are woken.

Server-wide capacity: one cap for all runs (`orchestrator.max_concurrent_runs`,
default 8) with a chat reserve of a quarter of it, rounded up. With a cap of 1
there is no reserve, and a chat waits for any running webhook or schedule to
finish. See [Orchestration](../guides/orchestration.mdx#how-the-limits-fit-together).

### 3. An item stays `starting`

```sql
SELECT chat_id, id, agent_id, state, updated_at
  FROM chat_queued_messages
 WHERE state = 'starting'
 ORDER BY updated_at;
```

A `starting` row is normally deleted within moments, once the message is saved
to the transcript, or returned to `queued` or `paused`. There is no command to
release one by hand. A server restart settles every `starting` row (see
below). Before restarting, record the row and the server log lines for that
`chat_id` / `item_id` (`queued message did not start; queue paused`,
`queued message not run`, `cannot return a queued message to the queue`) and
report them: a row that stays `starting` while the server runs is a defect.

## After a restart

At boot, before it accepts sends, the server settles the chat queue:

- Items waiting only for their agent (`agent_id` set) stay **`queued`** and
  start on their own once the agent is free; the sweeper wakes those agents
  right after start.
- Items of a chat that waited for a run in that same chat are **`paused`**,
  together with every other waiting item of that chat, so nothing overtakes
  the paused one. Their authors continue with **Send now**.
- `starting` items return to `queued` or `paused` by the same rule.
- Credential waits that were `starting` return to `waiting`.

Runs that were live at the restart are reported as interrupted:
`crewship chat state <chat-id>` shows `interrupt_cause: server_restart`.

Check after a restart:

```sql
SELECT state, agent_id <> '' AS waits_for_agent, not_run_reason, COUNT(*)
  FROM chat_queued_messages
 GROUP BY 1, 2, 3;
```

Paused items need their authors; there is nothing for the operator to run.

## Memory intents

Every memory write through the host ledger records a durable intent
(`memory_mutations`, `state = 'intent'`) before the file is touched, then
`renamed`, then `confirmed`. A key with a pending intent blocks a second
writer for that key until the intent is settled.

### Pending intents

```sql
SELECT id, workspace_id, path, operation_id, state, actor_type, actor_id,
       run_id, generation, recorded_at
  FROM memory_mutations
 WHERE state IN ('intent', 'renamed')
 ORDER BY recorded_at;
```

Pending intents are reconciled at boot, after migrations and before the server
accepts requests:

- the file already has the target bytes: the intent is confirmed;
- the file still has the base bytes: the write is redone from the parked blob
  under `<memory-root>/versions`, but only after the run that recorded it is
  checked again, before the blob is read and once more after it is written to a
  durable temporary file, right before the rename. A run that lost its
  authority (its lease expired or has less than 5 seconds left, its work was
  claimed under a newer generation, or the run ended) is **fenced**: the intent
  is settled as `conflicted`, the temporary file is removed and nothing is
  published;
- the file matches neither: the intent is settled as `conflicted`, the file is
  not overwritten, and the key is left in drift;
- the host may not write the file itself (it is published through the crew
  container): the intent stays pending, and the next write of that file
  completes it. This includes a first write whose `daily/` directory
  the host could not create and a writable directory whose canonical
  lock the host cannot open. The sidecar locks the file, checks the base
  hash and syncs a temporary file before asking the host to confirm
  authority. It discards the file if approval takes two seconds or more.

The server logs `memory mutation recovery completed before serving` with
`recovered` and `conflicted` counts when it did anything.

If recovery cannot settle an intent, **startup fails** with
`recover pending memory mutations before serving: …`. A transient failure (the
run authority could not be read) leaves the intent pending; start again. A
failure that names a missing or mismatched recovery blob means the parked
content under `<memory-root>/versions` is gone or damaged; restore it from
backup before starting, and do not delete the intent row.

### Conflicted writes and drift

```sql
SELECT id, workspace_id, path, operation_id, actor_type, actor_id, run_id,
       recorded_at
  FROM memory_mutations
 WHERE state = 'conflicted'
 ORDER BY recorded_at DESC
 LIMIT 50;

-- The revision and hash the ledger expects on disk for a file
SELECT path, revision, content_sha256, last_mutation_id, updated_at
  FROM memory_revisions
 WHERE workspace_id = ? AND path = ?;
```

A `conflicted` row by itself is history, not damage: a stale write was
refused, or a fenced write was not published. Agents re-read and write again
with a new `operation_id`.

**Drift** is different. When the file on disk no longer hashes to
`memory_revisions.content_sha256` (someone edited it outside the memory tool),
every contract write to that file is refused with `memory_conflict` until it
is resolved. To resolve it, pick the version to keep from the history and
restore it on the server host:

```sh
crewship memory log  <workspace-id> agent:<slug>/AGENT.md --format text --local
crewship memory show <workspace-id> agent:<slug>/AGENT.md <sha> --local
crewship memory restore <workspace-id> agent:<slug>/AGENT.md <sha> <canonical-path> \
  --tier agent --user <operator-id> --local --force
```

`--force` is needed for agent and crew memory. `memory restore` writes only
under `<data-dir>/memory` unless forced, but an agent's `AGENT.md` lives in
the crew's storage, by default
`<data-dir>/output/crews/<crew>/agents/<slug>/.memory/AGENT.md`
(`storage.base_path` defaults to `<data-dir>/output`). Without it the command
stops with `refusing to restore to … (outside …/memory; pass --force to
override)`. Because `--force` lifts that check, copy `<canonical-path>`
exactly from the file's `canonical_path` value (below) and confirm it is the
file you mean before running the command.

A restore goes through the same mutation contract as a write: it is recorded
in `memory_mutations` as a user action, deliberately replaces whatever is on
disk, and sets the file's revision anchor to the restored bytes, so later
writes succeed again. `<canonical-path>` is the file's path on disk (the
`canonical_path` column of the file's `memory_mutations` rows).

### A write answered 503

For `memory_sidecar_upgrade_required`, refresh the crew sidecar and
read the file again. A new write explicitly refused by the old binary
is recorded as conflicted. If the edit is still needed, submit it with
a new operation ID. A pending write from an earlier version can still
complete during recovery. Retrying an entry deletion reports success
only after confirmation, and a conflicted operation returns HTTP 409.

`memory mutation authority could not be verified; retry the same
operation_id` (`503`, `Retry-After: 1`) means the run's authority could not be
read, not that it was refused. The intent stays pending and a retry under the
same `operation_id` completes it. If it persists, check database health
(`crewship db migration-status --local`, the server log) rather than the
memory files.
