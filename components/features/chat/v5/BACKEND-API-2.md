# Chat v5 backend API · BACKEND-2

Scope: B3 `model_retry`, B4 message queue, B8 native attachments, B9 credential wait.
Typed client: `lib/chat-v5-api.ts` (section BACKEND-2). Hook: `useChat().queue`, `useChat().sendOrQueue`, `useChatQueue` in `hooks/use-chat.ts`.

All new frames travel over the existing chat WebSocket. No REST endpoint was added.
Old clients never send the new flags or verbs, so with the v5 flag off the product behaves as before.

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
 "payload":"{\"session_id\":\"<chatId>\",\"content\":\"...\",\"queue_if_busy\":true,\"receipt_id\":\"optional\"}"}
```

What happens:
- **Idle chat:** the flag is ignored and the message runs as usual.
- **Live run:** the message is stored, not run and not added to the transcript. The sender alone receives:

  ```json
  {"type":"message_queued","channel":"session:<chatId>","payload":{"session_id":"<chatId>","item_id":"cq_…","position":2,"receipt_id":"optional"}}
  ```

- **Group chat:** a message that does not mention the agent is never queued. It takes the normal path.
- **Not queueable:** a send that carries `metadata` keeps today's busy refusal. This covers ask-form answers, Page context, document and artifact intents, Sheet refs and `resend_of`.
- **Queue refused** (20 items per chat, or invalid content): the sender alone gets a plain `error` frame on the session channel, with text such as "The queue for this chat is full…". Nothing is saved.

### Queue state (server → session channel, everyone in the chat)

```json
{"type":"queue_updated","channel":"session:<chatId>","payload":{
  "chat_id":"<chatId>",
  "paused":false,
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
- `paused` is true when any item is paused.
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

1. **Run ends successfully:** the first `queued` item starts automatically, as its author, through the normal send path. It is saved to the transcript, streamed on the session channel and removed from the queue.
2. **Stop, failed run, or a refused queued run** (such as a missing credential): every `queued` item becomes `paused` and nothing starts. Items added afterwards are `queued` and will run after the next successful run. They also start when Send now starts a paused item.
3. **Server restart:** every `queued` or `starting` item becomes `paused`. Nothing runs by itself after boot.
4. **Stopping a queued run:** a run the server started for a queued item is registered under its author. The author's ordinary `cancel_message` stops it. A cancel sent with `origin_only: true` does not match it, because no socket originated the run.
5. **Busy elsewhere:** if the agent is busy on another chat or assignment when an item is due, the item is paused.

## B8 · native attachments

There is no new wire shape. When a turn's text ends with the attachment block from `lib/attachment-message.ts`, and each path matches a stored upload of this chat (`attachments` table, state `stored`), the adapter also gets the file natively:
- **Codex:** `--image /output/<agent>/<path>` for png, jpeg, gif and webp, up to 20 images.
- **OpenCode:** `--file /output/<agent>/<path>` for files of 10 MiB or less, up to 100. OpenCode also always gets `--thinking`, so its reasoning streams.
- **Claude:** no change. It still reads the paths with its Read tool.

The paths stay in the message text either way.

## B9 · message waiting for a model credential

This applies only with the queue enabled, in a private chat, when `orchestrator.ModelCredentialReadiness` (the check behind the model-credential readiness report) says `missing` for the agent's adapter, provider and model.

When it applies:
- The message is saved and marked not run, with code `model_credential_missing`.
- A wait row is recorded.
- The stream gets an error event:

```json
{"type":"error","content":"This agent can't run yet: its crew has no model credential. Your message is kept and will be answered after that.",
 "metadata":{"reason":"model_credential_missing","code":"model_credential_missing","not_run_reason":"model_credential_missing",
             "status":"not_run","message_id":"<saved id>","waiting_for_credential":true,"provider":"ANTHROPIC",
             "agent_slug":"…","crew_slug":"…"}}
```

The not-run note in history (`notrun-<id>`) carries the same `waiting_for_credential`, `reason` and `provider` in its metadata.

**The UI may say "Your message is kept and will be answered after that." only when `waiting_for_credential === true`.** Use `waitsForCredential(metadata)`. If the wait could not be recorded, the flag is `false` and the text asks the user to send again.

Waiting rows also appear in `queue_updated.credential_waits`.

When the message runs:
- **Trigger:**
  - any successful credential mutation (routes under `/credentials`, `/agents/{id}/credentials`, `/provider-logins`, `/oauth/`) pokes the sweeper;
  - the sweeper also runs every 30 s.
- **Run:**
  - the message runs once, as its author, as a "Send again" of the saved message (`resend_of`), so there is no second user turn;
  - each wait is claimed with a conditional update, so concurrent sweeps start it at most once;
  - a restart resets claimed waits to waiting.
- **Outcome:**
  - **Credential still missing:** it stays waiting.
  - **Agent busy:** it is retried on a later sweep.
  - **It ran,** whether it was answered or failed: the wait is removed.
  - **It can no longer run** (already answered, or the person lost access): the wait is removed.
