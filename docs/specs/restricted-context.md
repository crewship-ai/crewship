# Restricted conversation and run context

Dedicated restricted routes derive the actor from the authenticated session and
workspace from the selected workspace. They never accept a policy, principal,
provider key, model, runtime handle or source provenance from request metadata.
Unclassified crew filesystem, journal, logs and shared memory remain unavailable
in restricted mode. A model profile is operator configured; a grant does not
install or activate a runtime.

Context is rechecked against live membership, grant revisions and source
provenance. Private conversations belong to their creator. Group text context
also captures current participants and a causal generation; native execution
requires a private conversation. Notes and derived outputs cannot outlive their
source authority. These APIs return bounded current projections, not a full
historical export or an automatic summarization service.

## Web app for a restricted session

Restriction is a property of the account, not of one workspace: as soon as one
membership has `access_mode='restricted'`, the allowlist in
`internal/api/restricted_access.go` applies to every authenticated request the
account makes, whichever workspace it names, and anything else answers 404.
The web app follows the same rule (#2861):

- **Access mode.** The app derives one mode for the session from
  `GET /api/v1/workspaces`: `restricted` if any row carries
  `currentUserAccessMode: "restricted"` (only the restricted directory
  projection carries the field), otherwise `trusted`. Until the list has
  arrived the mode is `loading`, and the dashboard renders nothing but a
  spinner, so no request outside the allowlist is sent before the mode is
  known. If the first load fails the app shows a retry instead of guessing.
- **Shell.** A restricted session gets the app frame without the calls the
  allowlist refuses: no realtime socket (no `/ws-token`), no inbox count or
  inbox and activity bells, no engine/crews/provisioning status, no active
  routine runs, no journal lookup, no runtime or update banner, no version or
  edition label, and no data lists in the command palette. Realtime reports
  the terminal status `unavailable`, which shows no "Reconnecting…" banner and
  never retries. A 404 from `/ws-token` is treated the same way for any
  session (terminal, not an outage, and not a logout).
- **Mixed membership.** A member restricted in workspace A and trusted in B
  sees the restricted screens in B as well: `/routines` shows private
  routines and `/artifacts` shows the artifacts whose declared actions were
  shared with them (#5132). That screen makes the same restricted catalog
  requests the old Page actions catalog made, and nothing more. An old
  `/pages` address only redirects to the matching `/artifacts` address. An
  artifact address outside the catalog shows the access gate without the
  artifact's name (docs/specs/pages.md §9b.7).
- **Access changes while open.** The app re-reads the workspace list every
  60 seconds while the tab is visible and when it becomes visible again; an
  unchanged answer changes nothing. Turning restricted closes the socket and
  stops the shell feeds; turning trusted again reconnects.
- **Updates without WebSocket.** Restricted screens refresh through
  allowlisted endpoints only. A restricted chat streams its own reply over the
  `restricted-run` response and checks `GET /chats/{id}/messages` every
  10 seconds while visible (paused while its own reply streams) to show
  messages another participant or another tab wrote; conversation files and
  memory reload when the transcript changes. Private routine and Page action
  results poll their run until it finishes. Account security (sessions, CLI
  tokens, password) loads on open and after each change.

Navigation uses the current membership's server-projected surfaces, within the
account-wide route allowlist. A direct URL outside that projection shows a
"not available" page without mounting its data hooks. See
[member resource policy](member-resource-policy.md#what-a-restricted-sessions-shell-offers).

## Wire objects

A context entry contains `id`, `created_at`, `kind`, `role`, `content`, and
optional `created_by` and `sources`. A file contains `id`, `name`, `size_bytes`,
`sha256`, and `created_at`. An attempt outcome contains only `state`,
`created_at`, and `recorded_at`; no prompt, result, error, provider or runtime
capability is published. Error responses use JSON `{"error": "…"}`.

## GET

```http
GET /api/v1/agents/{agentId}/restricted-execution
```

Authentication: Agent edit permission in the selected workspace.

Request: No request body.

Response: 200 JSON `{"profile": "disabled|responses_text|native_api_key"}`.

Statuses: 401 unauthenticated, 403 edit denied, 404 absent target, 503 unavailable storage.

## PUT

```http
PUT /api/v1/agents/{agentId}/restricted-execution
```

Authentication: Agent edit permission in the selected workspace.

Request: JSON `profile` equal to disabled, responses_text or native_api_key.

Response: 200 JSON `{"profile": "…"}`. Profile changes revoke currently bound attempts; credentials and model authority remain separately checked.

Statuses: 400 invalid profile, 401 unauthenticated, 403 edit denied, 404 absent target, 503 storage unavailable.

## GET

```http
GET /api/v1/agents/{agentId}/run-profile
```

Authentication: Authenticated membership and exact agent.run in restricted mode.

Request: No request body.

Response: 200 JSON `{"mode": "trusted|restricted"}`. This does not prove an installed runner.

Statuses: 401 unauthenticated, 404 unavailable target or authority.

## POST

```http
POST /api/v1/agents/{agentId}/restricted-cli-chats
```

Authentication: Authenticated restricted membership and exact agent.run.

Request: A required empty JSON object `{}`; at most 256 request bytes.

Response: 201 JSON `{"id": "new-chat-id"}` for a fresh private CLI origin. It requires run authority independently from chat authority.

Statuses: 400 nonempty or malformed body, 401 unauthenticated, 404 target unavailable, 503 storage unavailable.

## GET

```http
GET /api/v1/chats/{chatId}/execution-profile
```

Authentication: Current chat audience; an owning private CLI caller may use its exact agent.run grant.

Request: No request body.

Response: 200 JSON `{"mode": "trusted|restricted", "audience": "private|group|workspace"}`.

Statuses: 401 unauthenticated, 403 membership unavailable, 404 chat unavailable.

## POST

```http
POST /api/v1/chats/{chatId}/restricted-run
```

Authentication: Current chat audience and exact agent.chat; host-owned configured restricted profile.

Request: JSON `content` (nonempty, maximum 32768 UTF-8 bytes), optional `project_file_versions` (up to 16 unique immutable IDs, each at most 96 bytes). Project selection requires the native profile and current project.read for every source. Unknown JSON fields are rejected.

Response: 200 text/event-stream with `data:` JSON `{"type":"text","text":"…"}` frames followed by `{"type":"done","text":""}`. The stream closes on later failure; missing done must be treated as incomplete.

Statuses: 400 invalid input, 401 unauthenticated, 403 denied before delivery, 409 the caller already has a run in progress in this chat (`code` `run_in_progress`), 503 missing runtime. Each delivered frame rechecks live authority.

The run outlives the request that streams it. Closing the stream (switching conversation, navigating away, reloading) stops delivery, not the run: the reply is saved and `GET /chats/{id}/messages` returns it with `run_state`. A credential revoked while the stream is attached, or a failed live authority check, still ends the run. Only `restricted-run/stop` stops it on purpose.

## POST

```http
POST /api/v1/chats/{chatId}/restricted-run/stop
```

Authentication: The person who started the run; it stops only the caller's own run in this chat.

Request: No body.

Response: 204 once the caller's in-flight run has ended. The saved history then reports `run_state.status` `stopped`.

Statuses: 401 unauthenticated, 404 no run of the caller in progress in this chat.

## POST

```http
POST /api/v1/chats/{chatId}/restricted-cli-run
```

Authentication: The private context owner and exact agent.run; a chat grant alone does not authorize this operation.

Request: Same bounded JSON body as restricted-run, including explicitly selected native project versions.

Response: 200 text/event-stream with text and done frames; later errors close the stream. No silent fallback to a shared crew executor.

Statuses: 400 invalid input, 401 unauthenticated, 403 denied before delivery, 503 missing runtime.

## GET

```http
GET /api/v1/chats/{chatId}/restricted-context
```

Authentication: Current scoped conversation audience and exact agent.chat.

Request: Optional query `kind` (history, memory or summary) and `search` (maximum 256 bytes).

Response: 200 JSON `{"entries": [...], "limit": 256}` from the latest 256 authorized entries. Filters apply to that bounded current projection.

Statuses: 400 invalid query, 401 unauthenticated, 404 context unavailable.

## POST

```http
POST /api/v1/chats/{chatId}/restricted-memory
```

Authentication: Current scoped conversation audience and exact agent.chat.

Request: JSON `content`, nonblank and at most 8192 UTF-8 bytes; unknown JSON fields rejected.

Response: 201 JSON context entry with server-derived creator, time and scope. Notes are recalled only within their captured conversation authority.

Statuses: 400 invalid content, 401 unauthenticated, 404 context unavailable.

## DELETE

```http
DELETE /api/v1/chats/{chatId}/restricted-memory/{entryId}
```

Authentication: Current scoped conversation audience; the selected note must belong to the caller.

Request: No request body; exact immutable entry ID in path.

Response: 204 with no response body. Deletion revokes descendants that consumed the note.

Statuses: 401 unauthenticated, 404 note or authority unavailable.

## GET

```http
GET /api/v1/chats/{chatId}/restricted-files
```

Authentication: Current scoped conversation audience and exact agent.chat.

Request: No request body.

Response: 200 JSON `{"files": [...]}` from at most 256 candidate entries, filtered by current exact source provenance. Metadata is rechecked before delivery.

Statuses: 401 unauthenticated, 404 files unavailable.

## GET

```http
GET /api/v1/chats/{chatId}/restricted-files/{fileId}/download
```

Authentication: Current scoped conversation audience and current exact file/source authority.

Request: No request body; immutable file ID in path.

Response: 200 application/octet-stream, attachment filename and X-Content-Type-Options nosniff. Current authority is rechecked between bounded 16KiB chunks.

Statuses: 401 unauthenticated, 404 file unavailable. A later revocation terminates delivery.

## GET

```http
GET /api/v1/chats/{chatId}/restricted-attempts
```

Authentication: Current private actor, scoped chat generation and exact agent.chat.

Request: No request body.

Response: 200 JSON array of at most 100 content-free outcomes for this actor and current conversation generation. States are completed, failed, canceled or denied.

Statuses: 401 unauthenticated, 404 chat unavailable.
