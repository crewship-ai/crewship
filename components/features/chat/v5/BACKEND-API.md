# Chat v5 backend contract (B1, B2, B5)

This is the contract between the chat v5 frontend and the server for:
answer versions ("Answer again", editing the last message), stopped replies and
the context report. The typed client is `lib/chat-v5-api.ts`, and the hook
wiring is in `regenerateLastTurn` / `editAndResend` in `hooks/use-chat.ts`.
The public API reference is in `docs/api-reference/conversations.mdx`.

## Transcript revision

There is one revision: the integer from `internal/conversation/revision.go`
(PRD 6.0 O2). It is the count of non-empty rows in the chat's append-only
transcript, so it only grows. A supersede record is a row, so answer again and
edit advance it like any message. You get it from:

- `GET /api/v1/chats/{chatId}/messages` → top-level `revision` (and
  `run_state.revision`)
- the WebSocket `run_state` frame
- the `done` chat event → `metadata.revision` (the hook merges it into the
  tail turn's `metadata.revision`)
- the 202 / 409 bodies below.

The recovery readers (history merge-by-id, `last_message_id`, run state) never
see a supersede record or, without `versions=1`, a superseded message.

## POST /api/v1/agents/{agentId}/chats/{chatId}/answer-again

Headers: `Idempotency-Key: <1–128 visible ASCII chars>`. The header is required.

Body (unknown fields are rejected):

```json
{ "turn_id": "msg_…", "expected_revision": 12 }
```

- `turn_id` names the turn to answer again. It is one of:
  - the last answer's message id;
  - the last answer's run id;
  - the person's last message id, when that message has no answer (it failed
    or was not run).
- `expected_revision` is optional. When it is set and differs from the current
  revision, the server answers 409 `conversation_changed`.

202 Accepted:

```json
{
  "status": "accepted",
  "kind": "answer_again",
  "run_id": "msg_…",
  "trigger_message_id": "msg_…",
  "superseded_message_ids": ["msg_…"],
  "revision": 14
}
```

- `trigger_message_id` is the id of the person's saved question. It is not
  posted again, and no `user_message` event is sent.
- `superseded_message_ids` lists everything after that question that became
  an older version, oldest first.
- The new answer streams on `session:<chatId>` like any run. It starts with a
  `turn_superseded` event and ends with `done` (`message_id`, `revision`).
- Stop (`cancel_message` with `session_id`) reaches it, because the HTTP rerun
  holds the same cancel key as a WebSocket send.
- Files and actions of the previous run are not reverted.

## POST /api/v1/agents/{agentId}/chats/{chatId}/edit-last

The same headers and idempotency rules as answer-again apply. Body:

```json
{ "message_id": "msg_…", "content": "new text", "expected_revision": 12 }
```

- `message_id` must be the chat's last person message, written by the caller.
- 202 has the same body with `"kind": "edit_last"`. In this case:
  - `superseded_message_ids` holds the old message plus everything after it;
  - `trigger_message_id` is the id of the new message.
- The new message is saved with `metadata.edit_of = <old message id>`. Its
  `user_message` echo carries `edit_of` and `message_id`.

## Refusals: nothing changed

409 body: `{ "error": "<sentence>", "reason": "<reason>", "revision": <current> }`

| reason | meaning |
|---|---|
| `not_last_turn` | One of these is true: the turn is not the last finished turn; the message is not the person's last message; someone else wrote the last message. |
| `conversation_changed` | `expected_revision` differs from the current revision, for example after a message from another tab or another version. |
| `run_active` | A reply is still running in this chat. |
| `agent_busy` | The agent is running elsewhere, in another chat or an assignment. |
| `unsupported_chat` | Group chat. |
| `unsupported_turn` | The question was an Ask-form answer, a document or project request, or a native Craft instruction. |
| `environment_not_ready` | The agent environment must be built first. A normal send starts the build. |

Other statuses:

| status | when |
|---|---|
| 400 | Invalid body, or `Idempotency-Key` is missing or invalid (`code: idempotency_key_required`). |
| 401 | Not logged in. |
| 403 | Scoped CLI token (`scoped_token_chat_unavailable`). |
| 404 | The chat is missing, does not belong to `agentId`, or the caller cannot read it. Restricted members are always refused here by the route allowlist. |
| 422 | The same key was used with a different body (`code: idempotency_key_reused`). |
| 503 | No chat runtime, or the start is still pending after 20 s (`code: rerun_pending`, `Retry-After: 2`). Retry with the same key. |

## Idempotency

The server keys results on (user, chat, `Idempotency-Key`) and keeps them for
24 hours in `chat_rerun_requests`.

- A retry with the same key and body returns the stored 202 or 409. It
  carries the header `Idempotent-Replayed: true` and never starts a second run.
- A concurrent duplicate (double click) waits for the first request's outcome.
- A refusal that happens before the server starts the request is not stored,
  so the same key can start the run once the chat is free. Example: `run_active`
  from the chat's Stop key.

`lib/chat-v5-api.ts` generates one key per user action. It retries a network
failure or a 503 up to two times with that same key.

## Superseded messages in history

Supersession is append-only:

- The JSONL transcript gains a control row:

  ```json
  {"id":"sup_…","session_id":"…","role":"","content":"","ts":…,"record":"supersede","supersede":{"message_ids":[…],"reason":"answer_again|edit","by_run_id":"…","by_message_id":"…","actor_user_id":"…"}}
  ```

- The `conversation_messages` mirror sets `superseded_at` and `superseded_by`.

How history requests see it:

- `GET /api/v1/chats/{chatId}/messages` hides superseded messages by default,
  so old clients keep working unchanged.
- `GET /api/v1/chats/{chatId}/messages?versions=1` also returns them, in
  transcript order. Each one is flagged:

  ```json
  "superseded": { "at": "…", "reason": "answer_again", "record_id": "sup_…", "by_run_id": "…", "by_message_id": "…" }
  ```

  Group the versions of one turn by `by_run_id` / `by_message_id` to show
  ‹1/2›. Message-level feedback keeps working per message id.
- Both responses also carry `revision` and `context`, which is the latest
  context report (see below).
- Control rows never reach a client.
- `GET /api/v1/chats/{chatId}/messages?versions=superseded` returns only the
  superseded messages (flagged the same way), with the same `revision`,
  `last_message_id`, `run_state` and `context`. The v5 thread uses it: it
  already holds the live transcript from the plain read, so it does not
  download the whole conversation a second time.

Superseded messages are also excluded from:

- context composition (ReadTail / the conversation context on all three
  adapters);
- keyword search (FTS);
- `ReadShared` (shared transcripts);
- user modelling.

## Stopped replies (B2)

When the person presses Stop, the partial reply is saved with
`metadata.interrupted = true` (and `metadata.context`). Before the closing
`done`, the live view receives:

```json
{ "type": "message_saved", "metadata": { "message_id": "msg_…", "interrupted": true, "replied_at": "…", "revision": 15 } }
```

After a reload, the same message comes back from history with
`metadata.interrupted`. A stopped reply is a finished turn, so it can be
answered again.

Stop handling depends on the adapter:

- Codex receives SIGINT first. After 5 s it receives SIGTERM, and after
  15 s SIGKILL.
- Claude Code and OpenCode keep SIGTERM.

## Context report (B5)

Every chat run emits a `context_report` event before the agent starts:

```json
{
  "type": "context_report",
  "metadata": {
    "history_messages": 18, "summarized_messages": 40, "dropped_messages": 0,
    "summarized": true, "summary_available": true,
    "history_tokens": 4100, "history_budget_tokens": 18000,
    "prompt_tokens": 9200, "window_tokens": 200000, "model": "claude-…"
  }
}
```

- The token figures are estimates: characters divided by 4.
- During the run the same event comes again with what the runtime reported
  the model read: `measured_tokens` and `measured_scope`. `"call"` is one
  model call: Claude Code's assistant message usage (input + cache creation +
  cache read), OpenCode's `step_finish` tokens (input + cache read + cache
  write). `"turn"` is Codex's `turn.completed` input, summed over the turn's
  calls, so an over-count when tools ran. The meter shows a `"call"` figure
  instead of the estimate (`contextTokensOf`). Both fields are absent until
  the runtime reports usage.
- `window_tokens` is 0 when the model's window is unknown.
- The same object is saved as `metadata.context` on the answer, including a
  stopped one. The newest one is the history response's top-level `context`.

The summary text is only sent on request:

`GET /api/v1/agents/{agentId}/chats/{chatId}/context-summary` →
`{"available":true,"run_id":"…","summarized_messages":40,"summary":"…","created_at":"…"}`

It returns `{"available":false}` in two cases: the last run summarised
nothing, or strict content privacy withheld the summary.

## Frontend hook behaviour

`useChat({ agentId })` turns on the server path. chat-panel passes `agentId`
for direct chats only, and group chats keep the old resend.

- On click, the composer locks (`isStreaming`) and the transcript is left
  unchanged.
- On 202:
  - the turns whose id is in `superseded_message_ids` are removed;
  - for an edit, the edited message takes the old message's place;
  - the new answer streams in.
- On 409:
  - `isStreaming` is cleared, the view stays as it was, and a toast explains
    the reason;
  - for `conversation_changed` and `not_last_turn`, history is reloaded
    through `onStreamReset`.
- Restricted chats keep the current behaviour. Answer again resends through
  the restricted run, and editing is refused locally.

`expected_revision` is the newest revision the view applied: the history
revision passed to `loadHistory` (also after a reload), or a later `done`.
It is omitted only before any history has loaded.
