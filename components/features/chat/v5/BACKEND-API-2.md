# Chat v5 backend API · BACKEND-2

Scope: B3 `model_retry`, B4 message queue, B8 native attachments, B9 credential wait.
Typed client: `lib/chat-v5-api.ts` (section BACKEND-2). Hook: `useChat().queue`, `useChat().sendOrQueue`, `useChatQueue` in `hooks/use-chat.ts`.

All new frames travel over the existing chat WebSocket. No REST endpoint was added; K3 reuses the routine trust endpoint.
Public reference: `docs/api-reference/websocket.mdx` (send_message opt-ins, queue verbs, resume/run_state, model_retry, chat queue).

## Per-send opt-ins (flag-off parity)

Every server behaviour below that would change an old client's experience is gated per `send_message` by a client opt-in.
The Chat v5 panel supplies these capabilities to the send hook. Queued and rerun requests supply their applicable capabilities directly.

| field | gates |
|---|---|
| `queue_if_busy` | B4 queueing instead of the busy refusal, also when the agent is busy in another chat or task (serial mailbox) |
| `defer_on_missing_credential` | B9 wait instead of starting a run that fails |
| `native_attachments` | B8 `--image` / `--file` / Claude Code content blocks |
| `stream_reasoning` | OpenCode `--thinking` |

Without them a send behaves exactly as before: a send to an agent busy elsewhere gets `agent_busy` (or is kept as not run), never `message_queued`. `CHAT_V5_SEND_OPT_INS` carries all four, so every plain v5 send opts in; `sendMessage` then adds a `receipt_id`, and its own `message_queued` removes the optimistic turn and stops the spinner (the queue shows the item). The v5 new-chat route (`POST /agents/{id}/chats/start`) sets the three run opt-ins itself, and so do runs the server starts for a queued message, a credential wait or an ask_person answer, since those exist only because a v5 client opted in. The route queues only when the request carries `queue_if_busy: true` (the page does): it answers `202 {state:"queued", item_id}`, and a retry with the same `client_request_id` answers the same item without queuing again. The item is queued under the request's `client_message_id` (same rule as on the socket), or the `client_request_id` when it names none, so a retry finds it even when the first answer never recorded it. If the queued first message was removed before it ran, a retry answers `409 {code:"queued_removed", chat_id}` instead of the old `item_id`.

**Restricted chat:** no socket, so no queue and no WS verbs. `sendOrQueue` during a reply shows "The agent is still answering your previous message. Try again when it finishes." (`RESTRICTED_STILL_ANSWERING`), the same text the restricted-run 409 (`run_in_progress`) produces.

## B3 · `model_retry` (server → session channel)

A legacy `chat_event` with `payload.type = "model_retry"`. It streams live during the run and is not stored in history.
Old clients ignore the type. The runtime's own `system` event is still sent next to it.

```json
{"type":"chat_event","channel":"session:<chatId>","payload":{
  "type":"model_retry",
  "content":"Retrying the model request (attempt 2 of 5)",
  "metadata":{
    "runtime":"claude_code",
    "attempt":2,
    "max_attempts":5,
    "delay_ms":4000,
    "retry_at":"2026-12-02T10:00:04.000Z",
    "reason":"overloaded",
    "status":503,
    "message":"optional runtime text"
  }}}
```

| field | always | meaning |
|---|---|---|
| `runtime` | yes | `claude_code`, `codex` or `opencode` |
| `attempt` | yes | attempt about to run; 0 if unknown |
| `max_attempts` | yes | 0 if the runtime does not publish it |
| `reason` | yes | Claude's error class (e.g. `overloaded`, `rate_limit`), `server_error`, `unreachable`, `no_response`, `reconnecting` (Codex), `retrying` (OpenCode without a status) |
| `status` | yes | HTTP status; 0 when there was none or it is unknown |
| `delay_ms` | when known | ms until the retry |
| `retry_at` | when known | RFC 3339, UTC, ms precision; derived from `delay_ms` or the reverse |
| `message` | optional | runtime's own text |

What each runtime supplies:
- **Claude** (`system/api_retry`): attempt, max_attempts, delay, status, error class, no_response.
- **Codex** ("Reconnecting… n/m"): attempt and max_attempts; a status only if the text contains one.
- **OpenCode** (`retry` envelope): attempt, `next` retry time, and the error with `data.statusCode`; max_attempts is 0.

Render with `formatModelRetry(parseModelRetry(event))`. Example output: `Claude Code can't reach the model API (503 · overloaded). Retrying in 4 s · attempt 2 of 5`.

## B4 · message queue

### Send while the agent is answering (client → server)

Send the ordinary `send_message` with `queue_if_busy: true`. Helper: `queuedSendFrame`.

```json
{"type":"send_message","channel":"session:<chatId>",
 "payload":"{\"session_id\":\"<chatId>\",\"content\":\"...\",\"queue_if_busy\":true,\"receipt_id\":\"optional\",\"client_message_id\":\"optional\"}"}
```

What happens:
- **Idle chat and agent:** the flag is ignored and the message runs as usual.
- **Live run, or the agent busy in another chat or task:** the message is stored, not run and not added to the transcript. The sender alone receives:

  ```json
  {"type":"message_queued","channel":"session:<chatId>","payload":{"session_id":"<chatId>","item_id":"cq_…","position":2,"receipt_id":"optional"}}
  ```

- **`client_message_id` (optional):** the sender's own stable id for the composed message, 1–128 ASCII letters, digits or `. _ : -`; anything else is refused (`invalid client_message_id`), never trimmed. Reuse it when retrying the same message (a reconnect, a lost ack). If the chat already has a queue item with that id from the same sender, the server answers `message_queued` with the existing `item_id` and queues nothing new. The same id from another sender in the chat is refused. Ids are unique per chat only; the dedupe holds while the item is in the queue.
- **Group chat:** a message that does not mention the agent is never queued. It takes the normal path.
- **Not queueable:** a send that carries `metadata` keeps today's busy refusal. This covers ask-form answers, Page context, document and artifact intents, Sheet refs and `resend_of`.
- **Queue refused** (20 items per chat, or invalid content): the sender alone gets a plain `error` frame on the session channel, with text such as "The queue for this chat is full…". Nothing is saved.

### Queue state (server → session channel, everyone in the chat)

```json
{"type":"queue_updated","channel":"session:<chatId>","payload":{
  "chat_id":"<chatId>",
  "paused":false,
  "held_reason":"model_credential_missing",
  "items":[{"id":"cq_…","chat_id":"…","user_id":"<author>","content":"…",
            "attachments":[{"name":"a.png","path":"attachments/<chat>/<id>/a.png"}],
            "position":1,"state":"queued","created_at":"…"}],
  "credential_waits":[{"chat_id":"…","message_id":"…","user_id":"…","agent_id":"…",
                       "provider":"ANTHROPIC","state":"waiting","created_at":"…"}]}}
```

- Sent after every change: enqueue, start, remove, send now, pause, and credential-wait changes.
- `items` are in run order. `position` may be 0 or negative after "Send now"; use it only for ordering.
- `state` is one of:
  - `queued`: will start automatically;
  - `paused`: waits for "Send now" or Remove;
  - `starting`: being handed to the run. It cannot be removed and leaves the queue once saved.
- A paused item may carry `not_run_reason`, which says why it did not start on its own:
  - `authority_revoked`: the author's sign-in, token or access changed after queueing;
  - `authority_required`: the item was queued without the author's authority;
  - `author_busy`: the author's own run did not release in time.
  "Send now" by the author retries it with their current authority and clears the reason.
- A queued item, a credential wait and an `ask_person` follow-up run on the authority the author had when they sent the message (or answered the question). If the author's sign-in or access is revoked before then, the item is not run: a queue item pauses with `not_run_reason`, and a credential wait ends with a system note (`credential_wait_refused`).
- `paused` is true when any item is paused.
- `held_reason` (omitted when empty) says why `queued` items do not start although nothing runs in the chat. They still start on their own once the reason clears; no "Send now" is needed. Values:
  - `model_credential_missing`: a message of this chat waits for a model credential (see `credential_waits`); the items run after it.
  Treat an unknown value as a generic wait for the agent. The v5 queue (`composer/v5-queue.tsx`, `queueStatusText`) shows "Waiting for a model credential: these start on their own once one is added, in this order." for the known value and "Waiting for <agent>: …" for any other; a paused queue shows its Send now text instead.
- `user_id` is the author. Show Remove and Send now only to the author; the server enforces this.

### Verbs (client → server; answer goes to the requesting socket only)

| frame `type` | payload | answer |
|---|---|---|
| `queue_list` | `{"session_id"}` | `queue_updated` (snapshot) |
| `queue_remove` | `{"session_id","item_id","request_id"?}` | `queue_action_result` |
| `queue_send_now` | `{"session_id","item_id","request_id"?}` | `queue_action_result` |

The verbs need the same access as subscribing to `session:<chatId>`. Without it the reply is an `error` frame, "access denied".

```json
{"type":"queue_action_result","channel":"session:<chatId>","payload":{
  "session_id":"…","item_id":"…","action":"queue_send_now","ok":true,"started":true,"request_id":"optional"}}
```

- On failure, `ok` is false and `error` is one of `not_found`, `not_author` or `unavailable`.
- `started` (send now only) is true when the chat was idle and the item started at once. Otherwise the item is first in line, in state `queued`.

### Lifecycle rules

1. **Run ends successfully:** the first `queued` item starts automatically, as its author, through the normal send path. It is saved to the transcript, streamed on the session channel and removed from the queue. The agent takes its waiting messages in the order they were accepted across all its chats: when another chat's message has waited for the agent longer, that one starts first and this chat's item follows.
2. **Stop, failed run, or a refused queued run** (such as a missing credential): every `queued` item becomes `paused` and nothing starts. Items added afterwards are `queued` and will run after the next successful run. They also start when Send now starts a paused item.
3. **Server restart:** the queue is kept in the database. A chat whose queue waited only for its agent (serial mailbox: the agent worked elsewhere, or the chat's own run had ended successfully and its next item had not started yet) stays `queued` and starts on its own once the agent is free; the UI needs no "Send now" for it. A queued continuation of an active crew network request also stays `queued`. Any other chat with a `queued` or `starting` item waited for its own run (interrupted by the restart), so it becomes `paused` as a whole (also its mailbox items), and nothing overtakes it; its author uses Send now. Claimed credential waits go back to waiting, and user-paused items stay paused. A client that reconnects reads the state from `queue_list`: `queued` items start on their own, `paused` ones need Send now.
4. **Stopping a queued run:** a run the server started for a queued item is registered under its author. The author's ordinary `cancel_message` stops it. A cancel sent with `origin_only: true` does not match it, because no socket originated the run.
5. **Busy elsewhere:** if the agent is busy on another chat, an assignment, a routine step, a webhook or a schedule when an item is due, the item stays `queued` in its place and the chat waits in the agent's mailbox; it starts once the agent is free, in acceptance order with the agent's other waiting chats. A queued continuation of a crew network request also stays `queued` and is retried by the network sweep.

## B8 · native attachments

With `native_attachments: true` on the send: when a turn's text ends with the attachment block from `lib/attachment-message.ts`, and each path matches a stored upload of this chat (`attachments` table, state `stored`), the adapter also gets the file natively:
- **Codex:** `--image /output/<agent>/<path>` for png, jpeg, gif and webp, up to 20 images.
- **OpenCode:** `--file /output/<agent>/<path>` for files of 10 MiB or less, up to 100. OpenCode gets `--thinking` when the send carries `stream_reasoning: true`.
- **Claude Code:** images (png, jpeg, gif, webp) and PDFs of up to 3.7 MB each, at most 20 and 4 MiB in total, go as image and document content blocks in one stream-json user message on stdin (`--input-format stream-json`). The run reads them from the agent's container as the agent's user. Other types, larger files, and any file that can't be read stay on the Read tool. A run with blocks takes the stdin path, so the web terminal can't attach to that run. Before the first such run in a container, the server checks once that the installed `claude` lists `--input-format`. If it does not, or the check fails, the turn keeps every attachment on the Read tool and logs a warning.

The paths stay in the message text either way.

## B9 · message waiting for a model credential

This applies only when the send carries `defer_on_missing_credential: true`, in a private chat, when `orchestrator.ModelCredentialReadiness` (the check behind the model-credential readiness report) says `missing` for the agent's adapter, provider and model.

When it applies:
- The message is saved and marked not run, with code `model_credential_missing`.
- A wait row is recorded.
- The stream gets an error event:

```json
{"type":"error","content":"This agent can't run yet: no model credential it can use is set up for it. Your message is kept and will be answered after one is added and assigned to this agent.",
 "metadata":{"reason":"model_credential_missing","code":"model_credential_missing","not_run_reason":"model_credential_missing",
             "status":"not_run","message_id":"<saved id>","waiting_for_credential":true,"provider":"ANTHROPIC",
             "agent_slug":"…","crew_slug":"…"}}
```

The not-run note in history (`notrun-<id>`) carries the same `waiting_for_credential`, `reason` and `provider` in its metadata.

When the model credential is missing because a provider login expired and could not be renewed, the note and the error also carry `login_expired: true`, `login_needs_relogin` and `action: "relogin"` (no credential IDs: every reader of the chat sees the note), and the text names the login (never its ID) and says to log in to the provider again. The run preflight reports `payer.state: "login_expired"` when the run would leave the login out: its token expired and it is marked as needing a new login, has nothing to renew it with, or is backing off after a failed refresh.

**The UI may say "Your message is kept and will be answered after that." only when `waiting_for_credential === true`.** Use `waitsForCredential(metadata)`. If the wait could not be recorded, the flag is `false` and the text asks the user to send again.

Waiting rows also appear in `queue_updated.credential_waits`.

A send with the opt-in that cannot be kept (Answer again, a group chat, a page or document request) starts no run either while the credential is missing. The stream gets the same error event with `waiting_for_credential: false` and the text "… Nothing was started. Try again after the credential is added." No run starts, so no whole-run approval is requested for a run that cannot start (K3). The crew's approval is asked when the run really starts (the wait's replay, or a later send), and it is checked against the sender's receipt at that time. A run approval whose run has already ended reads as `status: "cancelled"` with only `view`.

When the message runs:
- **Trigger:**
  - any successful credential mutation (routes under `/credentials`, `/agents/{id}/credentials`, `/provider-logins`, `/oauth/`) pokes the sweeper;
  - the sweeper also runs every 30 s.
- **Run:**
  - the message runs once, as its author, as a "Send again" of the saved message (`resend_of`), so there is no second user turn;
  - each wait is claimed with a conditional update, so concurrent sweeps start it at most once;
  - a restart resets claimed waits to waiting.
- **Outcome:**
  - **Credential still missing:** it stays waiting and is marked checked; each sweep reads the least recently checked waits first, so waits that never get a credential do not hide newer ones.
  - **Still waiting after 7 days:** the wait ends and the chat gets a system note (`metadata.credential_wait_expired: true`, `waiting_for_credential: false`): the message will not be answered; send it again after the credential is added.
  - **Agent busy:** it is retried on a later sweep.
  - **It ran,** whether it was answered or failed: the wait is removed.
  - **It can no longer run** (already answered, or the person lost access): the wait is removed.

## B6 follow-up · ask_person answer starts the next turn

There is no new wire shape.

1. `ResolveEscalation` answers both the chat card and the Inbox. After it commits an `approve` answer to an escalation whose metadata is a valid `ask_person` question tied to a chat, it calls `bridge.AskAnswered`.
2. The bridge records one row per question in `chat_ask_followups`. A repeated or replayed answer adds nothing.
3. For 5 s the chat card may send `<question> — <answer>` itself. A saved user message with exactly that text, sent directly or through the queue, marks the row `delivered`; so does the same text already waiting in the chat's queue when the server looks.
4. Otherwise the server claims the row and puts the text in the chat's queue in one transaction. It is sent as the person who answered when they are in the chat's audience; otherwise (a MANAGER answering in the Inbox on a member's private chat) as the chat's owner, with ` (answered by <name>)` added. It starts at once when the chat is idle, or after the current run.
5. A row that could not be queued (a full queue, a failed write) stays `pending` and is retried by the 30 s sweep with backoff (30 s doubling, at most 1 h).

The card's own send latch can stay as it is.

## K3 · "Always allow in <place>"

The only standing approval rule is a routine gate's trust grant (`waitpoint_trust_grants`).

A pending **waitpoint** card carries the two optional fields below when all of these hold:
- the Inbox trust offer would be eligible: no decision form, not a held action, a pinned definition, a crew that is not strict, and at least 3 prior approvals of the same gate on the same definition;
- the viewer's role is MANAGER or above.

```json
"can_always_allow": true,
"always_allow": {"kind":"routine_gate","scope_label":"Weekly invoices","pipeline_slug":"weekly-invoices",
                 "step_id":"review","definition_hash":"…","prior_approvals":3}
```

Record it with `recordAlwaysAllow(workspaceId, decision.always_allow)` (`lib/chat-v5-api.ts`). That calls `POST /api/v1/workspaces/{ws}/pipelines/{slug}/trust`. A 409 means the routine changed (`changed`) or the gate is already trusted (`exists`).

Run approvals (`whole_run_approval`) and escalations have no standing-allow rule and never carry the fields.

## V3 · agent card

`GET /api/v1/agents/{agentId}/card` returns everything the agent card shows in one read. Any workspace member can read it, as with each of its parts; another workspace's agent returns 404. It carries no memory text, tool configuration or credential names. Client: `fetchAgentCard(agentId)` → `AgentCard`.

| Field | Meaning |
| --- | --- |
| `adapter`, `provider`, `model` | the agent's runtime settings |
| `runtime_version`, `runtime_version_at` | the CLI version the agent's last finished run reported, and when; `null` before any run reported one |
| `tool_profile` | `MINIMAL` / `CODING` / `FULL`, or `null` |
| `tools[]` | `{name, display_name, scope}`: the MCP servers this agent resolves to (workspace → crew → agent bindings) |
| `memory` | `{state, count, last_updated_at}`: how many memory documents the agent has and when the newest changed. `state` is `available`, `empty` or `unavailable` |
| `skills[]` | `{name, display_name, slug, enabled}` |

## V15 · attachments on the saved message

With `native_attachments: true`, the saved user message records each file it carries under `metadata.attachments`. A history reload gets them back:

```json
{"id":"att_…","filename":"screen.png","content_type":"image/png","size_bytes":1234,
 "path":"attachments/<chat>/att_…/screen.png",
 "preview_url":"/api/v1/agents/<agent>/chats/<chat>/attachments/att_…"}
```

Only files in the message's attachment block that are stored uploads of this chat are recorded. A classic send is saved without the field.

`GET /api/v1/agents/{agentId}/chats/{chatId}/attachments/{attachmentId}` (the `preview_url`) serves the bytes:
- **Who can read it:** it runs the same audience check as list and delete. A reader who can't see the chat, another chat, or an unknown id gets 404.
- **How it's served:** PNG, JPEG, GIF, WebP and PDF are served inline. Everything else is served as `application/octet-stream`, as a download.
- **Headers:** every response sets `nosniff`, a sandbox CSP, and `no-store`.

## K5 · routine cost per run

`GET /api/v1/workspaces/{ws}/pipelines/{slug}/cost-estimate` needs the create role, like the draft read. Client: `fetchRoutineCostEstimate(workspaceId, slug)` → `RoutineCostEstimate`. Take `workspace` and `draft` from the card's `editorUrl`.

| `method` | How `estimate_usd` is computed |
| --- | --- |
| `recent_runs` | average `cost_usd` of the routine's last 5 completed runs (real and test runs) that recorded a cost |
| `agent_history` | the routine has no such runs. Sum over its `agent_run` steps of each step agent's average CLI-reported cost (`total_cost_usd`) over its last 10 completed runs. Steps that call no model add nothing |
| `no_model_steps` | no step calls a model, so `0` |
| `unknown` | a step agent has no recorded run, or there is a `foreach` or `call_pipeline` step. `estimate_usd` is `null` and `unknown_steps` lists the step ids |

The estimate is never a token guess. `basis` says in one sentence how it was computed, and `sample_runs` counts the runs it used.

`estimate_usd` is a cost field. Owners and admins get it. Every other role gets the response without the key, so show nothing rather than "free". The amount is never placed in the `save_routine_draft` tool result, because that result is transcript text that cost redaction can't reach.

## N4 · private channel / N3 · agents in groups

`POST /api/v1/conversations` now takes `visibility` for channels: `public` (default) or `private`. Build the body with `privateChannelBody(title, memberIds)`. A private channel:
- **Reads:** is listed, read, sent to and notified only for its members.
- **Members:** the creator adds them (`POST …/participants`). A removed member loses access.
- **Agents:** joining an agent returns `400`.

Conversation objects carry `visibility` and `access_scope` (`workspace` only for a public channel). Visibility can't change after creation. `new-chat/room-send.ts` still creates "private channel" as a `group`. Switching it to `privateChannelBody` gives a real channel with the same no-agents rule.

N3 (agents in a group or a private channel) is still refused. An agent's reply runs as an assignment whose task carries the conversation, and assignments are readable across the workspace. Allowing agents there would leak the room to every workspace member, until assignments get an audience of their own.

## P6 · Artifacts audience footer

`GET /api/v1/chats/{chatId}/artifacts-audience?page_id=…` (repeatable, at most 10) tells the panel whether it may say "Only people in this chat and <crew> can open these." Client: `fetchChatArtifactsAudience(chatId, workspaceId, pageIds)` → `ChatArtifactsAudience`. Pass `audience_confirmed` as `artifactAudienceConfirmed` and `crew_name` as `crewName`.

Only a reader of the chat gets an answer; anyone else gets 404. `audience_confirmed` is true only when both of these hold:
- **Shared with <agent>:** the agent's output files are readable by every trusted workspace member, so each such member must be in the chat audience or in the agent's crew (`crew_members`).
- **Made in this chat:** each listed page must be private (`private_audience`, no folder, no crew owner) and owned by someone in the chat audience.

Otherwise `reasons` says why:
- `no_crew`: the agent has no crew.
- `agent_files_workspace_readable`: `outside_readers` counts the members it found outside the chat and the crew.
- `page_shared_beyond_chat`: a listed page keeps its own sharing.
- `page_unknown`: a listed page wasn't found.
- `too_many_members`: the workspace has more than 500 trusted members, so they weren't counted.

Refetch after `run.completed` and when the listed pages change.

## Chat list `held` (`?states=1`)

`GET /api/v1/agents/{agentId}/chats?states=1` adds `held: "missing_credential" | "budget_reached"` to a session whose run cannot go on: its run started while the agent has no model credential (or a hard budget is exceeded), or its message waits for a model credential (B9). `running` is `false` for a held session. Absent when nothing holds it. A message kept without a run (credential wait, busy agent) also names an untitled session after its text, as a run start does.

## Remember from this chat

The action is a user message `Remember from this chat` with `metadata.memory_review`: `{ scope: "all" }` or `{ scope: "since", since: <last_saved_at> }`. Send it with `useChat().sendMessage` directly, never through the Page or artifact send path; the server refuses a review mixed with a Page, a document, an artifact project or artifact references, and outside a private agent chat (`error`, `reason: memory_review_unavailable`). The saved message keeps the intent, so the thread shows it as a tag after a reload.

The server gives the agent the recent chat (whole chat or since the marker) and asks it to call `propose_memory` once. That tool is on the `crewship-notify` MCP server every adapter loads (Claude Code, Codex, OpenCode). It writes nothing and returns `{ status: "proposed" | "nothing", proposal_id, items: [{ text, destination: "agent" | "you" | "crew", secret }] }`. The card renders from that call (`cards/memory-proposal-model.ts`).

Saving, Undo and the marker (`lib/chat-v5-api.ts`):
- `saveChatMemory(target, proposal_id, items)`: `POST /api/v1/agents/{agentId}/chats/{chatId}/memory-saves`. One request; `operation_id` = proposal id, so a retry is one save. A line that looks like a password or key is refused (`422`, `kind: "scrubber"`, `index`). A failed line rolls back the lines before it and the error names its `index`.
- `undoChatMemorySave(target, saveId)`: `DELETE …/memory-saves/{saveId}` removes exactly those lines.
- `listChatMemorySaves(target)`: `GET …/memory-saves` returns the saves (a reloaded card finds its own by `operation_id`) and `last_saved_at`, the "Since last memory update" marker.

Destinations: `agent` is AGENT.md and `crew` is CREW.md, both through the memory entry route with its permission (`memory.write` or MANAGER+, crew membership for CREW.md). `you` is the person's own notes for this agent (the peer card), read only in chats they open, and refused with `409 personal_memory_off` while their personal memory is off. Restricted members never reach these routes. See `docs/api-reference/memory.mdx`.
