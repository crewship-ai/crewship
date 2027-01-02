# Native Craft sessions, leases, agent tasks and whole-document API

Word (WordCraft) and Sheet (GridCraft) run inside Crewship (#5315): each
document engine is a WebAssembly module run inside the server by wazero, each
editor a pinned bundle served by the editor origin. They are not part of the
binary. A release binary carries a catalog: for each application the version and
the SHA-256 of its package's `manifest.json` (`craftassets.releaseCatalog`, set
at build time), and the address the packages are published at. Every
application the release trusts a package of is on by default, so at startup,
in the background, and whenever an administrator turns an application on,
Crewship downloads
`crewship-craft-<application>.craftpkg`, unpacks only regular files with valid
names, accepts it only if its manifest matches the pin and every file matches
the manifest, and moves it into `<data directory>/craft-components/<application>/<pin>/`
(`craft_native.components_dir`). It then serves the editor, fences it with the
native credential gate and registers the profile, without a restart. Offline,
the same package is installed from a file (`crewship admin instance applications
install --file`). Installed packages are verified again at every start and
every read; versions live side by side, because documents stay pinned to the
engine they were written with. A build without a catalog (an ordinary `go
build`) trusts no package. The server's operator can replace the pins with
`CREWSHIP_CRAFT_COMPONENT_PINS`, in a release binary too (logged at every start;
the components report `development: true`), and name a mirror with
`CREWSHIP_CRAFT_COMPONENT_URL`, which does not change what is trusted.
On a system without a suspend-aware clock (today: neither Linux nor macOS) the server starts
and both applications report `clock_unsupported`; when the clock of a known
system cannot be read, they report `clock_unreadable` with the cause. Whether people may use an application is the instance
administrator's setting (`craft_application_settings`, Admin › Artifacts ›
Applications, `crewship admin instance applications`). Every application this
build trusts a package of starts **on** until an administrator chooses; that
choice is stored and kept across upgrades, so an application turned off stays
off. Agents in them start **on** too wherever an application is trusted (owner
decision, 16 Dec 2026), with the same rules: an administrator's off is kept and
`CREWSHIP_CRAFT_NATIVE_AGENTS_ENABLED` locks the switch either way. With it on,
agents may change a Sheet attached in a person's own private chat in every
workspace; the workspace flag override, a saved artifact policy and the
GridCraft MCP pilot rows still narrow that, and the person still consents per
message. An application without a package (today PDF) starts **off**. A
failed startup download (offline) never delays the start: Admin shows
`component_install_failed` with the error and a retry, and the server retries
on its own with a growing delay (1 minute up to 1 hour). Pins without a
download address (operator pins and no `CREWSHIP_CRAFT_COMPONENT_URL`) are
installed only by an administrator. The setting is applied per request:

| Mode | Allowed |
|---|---|
| `open` | everything |
| `draining` (off, within `drain_until`) | renew, save, import, restore, share, accept a proposal, agent apply; reads, release, reconcile |
| `closed` | reads, release, reconcile only |

New documents (`initialize`, the `wordcraft_native`/`gridcraft_native` document
status) need `open`; acquire, handoff and new agent tasks need `open`. A
refusal is `503` with `reason` `app_disabled` or `app_draining`. The metadata
stream stops renewing a lease when the mode no longer allows it, so the editor
keeps its draft. Turning off never changes stored documents.

Availability agrees with that refusal (#5381): while the document's application
is `draining` or `closed`, `GET .../craft/availability` answers `can_edit: false`
(and `agents_enabled: false`), and, for a person who has Edit, `edit_refusal`
carries the same reason acquire would answer with. The editor then opens
read-only with "An administrator turned Word off on this server. You can read
this document; editing is not available." (Sheet alike) and offers no take-over.
An editor already open when the application is turned off keeps renewing and
saving through the drain, as in the table above: custody belongs to the session
that holds the lease (`craftNativePrincipal`), so only that session keeps
saving, and it may still hand back. Its hand-over is refused while draining; the
editor checks availability first and keeps writing, saying "An administrator
turned Word off on this server, so editing cannot be handed over. You can keep
editing; your changes keep saving until it closes." A reload opens a new
session, which cannot take custody during the drain, so it opens read-only; the
local draft is kept. When the drain ends the lease is no longer renewed and the
editor turns read-only, draft kept. Every other editor that tries to take over,
ask for editing or initialize a document gets the 503 `app_draining` or
`app_disabled` refusal shown as the administrator text, and the editor stops
offering those actions. The document status reports each
application's mode in `applications`, so New artifact says Word or Sheet is
turned off on this server by an administrator instead of not available.

An operator can still configure a native development profile
(`craft_native.enabled: true` or `CREWSHIP_CRAFT_NATIVE_ENABLED=true` with the
profile variables below). It replaces the downloaded component of that
application and fixes the setting (`server_config`). It runs only on Linux,
because its engine is started as a native program; the clock for edit locks is
not the reason, macOS has one too. A qualified Word profile is advertised as `wordcraft_native` by the authenticated
workspace document status endpoint. New Doc then creates a fresh empty personal
Page, initializes its native Word model and releases the initial lease before
opening the full editor. An ambiguous initialization is never blindly replayed. Native format metadata on
Page reads reopens an existing native Page through that same fresh admission.
A lost creation-release response cannot erase or reinitialize its confirmed data.
This does not convert existing documents or qualify the complete editor
acceptance. Agent proposals are described under "Agent proposals" below.

A Sheet package whose manifest declares \`document_format: workbook\` uses
GridCraft protocol 2. Each version stores one XLSX or XLSM file and reads
include its \`format\`. The workspace document status advertises
\`gridcraft_workbook\` when Sheet creation uses this profile. For workbook Sheets, initialize and save accept
`Content-Type: application/octet-stream` with the raw XLSX or XLSM as the
body, without gzip. Send `X-Craft-Metadata` as unpadded base64url of the
UTF-8 request JSON with the `bytes` field omitted. For initialize this is
`{"application_id":"gridcraft"}`. For save all existing binding fields,
content hash, touched ranges and rebase headers still apply.

Request `Accept: application/octet-stream` for current and historical
workbook reads, shared previews, proposal comparisons or a merged chat save or reconcile response. A binary
response starts with a four-byte unsigned big-endian metadata length,
then that many UTF-8 bytes of the usual JSON response without `bytes`,
then the exact workbook. The JSON representation always includes base64
`bytes` for these file responses. Check the response content type. Ordinary
receipts, errors and legacy native versions still return JSON.

New workbook uploads follow [the instance upload limit](crew-files.md#upload-size).
Existing files can be opened and saved after the administrator lowers that
limit. Each workbook version is bounded to 256 MiB on disk and 512 MiB
unpacked. Archive checks, storage quotas and resource admission still apply.
The original JSON/base64 requests and gzip save remain available for small files.

On the first editor open of a Sheet written by GridCraft 0.12.1, a client
with Edit authority requests conversion. The current engine exports the
source JSON to XLSX and reads that workbook back with saved values preserved.
The server requires both the engine's fidelity report and preservation of
the original JSON model's fields, including cell values, formulas, styles,
names and pivots. If either check fails, the Sheet keeps its current head.
An authorized reader can download the exact source JSON in both cases.

The conversion publishes one successor to the exact source version and
records its workbook profile in the same transaction. A retry returns
the recorded successor even if later edits have advanced the head. The
original version and blob are retained for the life of the page.

Availability requires a readable Page with an explicit `craft_native_documents`
profile. Other profiles, inaccessible Pages and absent Pages report disabled.
Ordinary authentication and workspace membership remain required.

An existing Word document selects its profile from its stored application,
engine revision, engine SHA-256 and editor bundle, after Page authorization.
Changing the default chooses a profile for subsequent creations. The server
requires a qualified profile for each stored Word document before allowing new
Word creations during a configured compatibility upgrade. A restored document
whose package is unavailable keeps its original bytes, history and shared pin.
With the release's own pins and download page, the server adds a missing
published package that a stored document needs in the background; Word creation
is refused until every needed one is there.
Configure the retained pin and a local archive before an offline upgrade or
restore. To roll back the default while continuing to serve newly created
documents, use a binary that supports both profiles and keep the newer package
trusted as the retained profile.

## Routes

Authentication: ordinary human authentication and current workspace/Page access
are required. Request headers: `Authorization` or a session cookie, plus
`X-Craft-Session` after admission. Query parameters: `workspace_id`. The slug
path parameter accepts a slug or `@<page-id>`. The private header never travels
to an editor frame. Responses are JSON except on the documented download and SSE routes.
Statuses: 401 for missing authentication, 403 for denied current authority,
400 for malformed requests, 409 for competing/stale custody, and 503 when a
mutation is disabled or unavailable. A generic denial does not prove read loss.

| Method | Path | Request | Response / success status |
|---|---|---|---|
| GET | `/api/v1/pages/{slug}/craft/availability` | No Craft admission. | `{enabled: boolean, can_edit: boolean, preview_enabled: boolean, agents_enabled: boolean, agents_refusal?: "chat_only", applications?: {wordcraft, gridcraft: "open" \| "draining" \| "closed"}, application?: "wordcraft" \| "gridcraft", edit_refusal?: "app_draining" \| "app_disabled", editor_state?: "preparing" \| "failed" \| "off"}`, 200. `can_edit` is false while the document's application is not `open`. `editor_state` is present while this server has no package that opens this document; it never says why, Admin does. |
| GET | `/api/v1/pages/{slug}/craft/agent-access?chat_id=` | No Craft admission. | `{allowed: boolean, reason?: "feature_off" \| "agent_policy" \| "not_attached" \| "holder_human" \| "engine_failed" \| "preview_only" \| "edits_off", message?: string, detail?: string, holder?: {kind: "human" \| "agent", mine: boolean}, max_sheets: 1, structural_edits_unavailable?: true, created_by_agent?: true, edits_on?: boolean}`, 200. `created_by_agent` and `edits_on` are given for a document this chat's agent created. Only an allowed Sheet with a verified workbook profile lacking structural edits reports this limitation. Omission makes no promise about agent tools. Human only; an unreadable page is 403 like a missing one. `reason` is what the agent of this chat would be told if the Sheet were attached to the next message; it is advice and grants nothing. |
| PUT | `/api/v1/pages/{slug}/craft/agent-access` | `{chat_id, allowed: boolean}`; no Craft admission. | `{created_by_agent: true, edits_on: boolean}`, 200. `allowed: true` takes the browser sign-in; a CLI token gets 403 `browser_only`. Only the owner, for a document the agent of that private chat created there; an agent run is refused (403), any other document is 404 `not_created_here`. Every save of a run reads the choice in its own transaction, so off also stops a change already under way. |
| POST | `/api/v1/pages/{slug}/craft/sessions` | `{}` or `{chat_id}` for a workbook attached to the caller's private chat. | `session_token`, public `session_id`, `application_id`, `page_id`, `realtime_sheet`, `can_write` and a `generation` for a writable chat workbook, 201. |
| POST | `/api/v1/pages/{slug}/craft/sessions/reauthorize` | Separately refreshed original authentication; no body consumed. | `{renewed: boolean}`, 200. |
| POST | `/api/v1/pages/{slug}/craft/sessions/end` | Craft admission header; no body. A closing page with unsaved work ends exactly this session, its event stream and its renewals. It does not release the lease or restore anything. | `{ended: true}`, 200. 409 `write_under_way` while a write of this session runs, 409 `realtime_session` for a chat workbook, 403 for a session that already ended. |
| POST | `/api/v1/pages/{slug}/craft/presence` | `{client: "tab-00000001"}`, optionally `leave: true`; no admission, canonical Page read on every heartbeat. | `{peers, color, editing?, version?, shared_version?, ttl_ms, interval_ms}`, 200. |
| GET | `/api/v1/pages/{slug}/craft/lease` | Craft admission header; Page read or Edit. | Lease status described below, 200. |
| POST | `/api/v1/pages/{slug}/craft/lease` | `{}`; acquire when free. | Lease status, 200. |
| POST | `/api/v1/pages/{slug}/craft/lease/acquire` | `{}`; explicit acquisition alias. `{"purpose":"restore"}` acquires a Sheet that could not be calculated, for a restore or an import only. | Lease status, 200. |
| POST | `/api/v1/pages/{slug}/craft/lease/renew` | `{generation: "1"}`. | Lease status, 200. |
| POST | `/api/v1/pages/{slug}/craft/lease/release` | `{generation: "1"}`. | Released lease status, 200. |
| POST | `/api/v1/pages/{slug}/craft/lease/request-handoff` | `{}`. | `{request_id, generation}`, 201. |
| POST | `/api/v1/pages/{slug}/craft/lease/handoff` | `{generation: "1", request_id: "public-request-id"}`. | New holder's lease status, 200. |
| GET | `/api/v1/pages/{slug}/craft/events` | Craft admission header; keep the connection open. | `text/event-stream` with `lease`, `document_version`, editor activity, chat workbook presence or `session_retired` events, 200. |
| POST | `/api/v1/pages/{slug}/craft/initialize` | Existing empty personal Page owner, original human `pages:write`; Qualified Word or Grid native bytes. | Atomic native profile, lease and version1, with private admission, 201. |
| GET | `/api/v1/pages/{slug}/craft/document` | Craft admission header; private read (see Shared previews). | Complete native bytes (base64 or binary workbook), version and pinned editor/engine metadata, 200. |
| GET | `/api/v1/pages/{slug}/craft/document/calculation` | Craft admission and private read. | State of the Sheet's formula results: `current`, `unchecked`, `pending`, `incomplete` or `failed`, with a message and the first formula without a result, 200. A file nobody checked is `unchecked`, cannot be edited yet and is checked. |
| POST | `/api/v1/pages/{slug}/craft/document/calculation` | Craft admission and Edit authority; `{action: "retry", "calculate_signed", "edit_anyway" or "share_anyway", version}`; `share_anyway` needs the Page owner. | The new state, 200. 409 when the Sheet or its state changed. |
| POST | `/api/v1/pages/{slug}/craft/document/migrate-workbook` | Craft admission and Edit authority. | `{version: "2"}`, 200, or 422 when fidelity cannot be confirmed. |
| GET | `/api/v1/pages/{slug}/craft/document/original-workbook` | Craft admission and private read authority. | Exact original Sheet JSON as an attachment, 200. |
| POST | `/api/v1/pages/{slug}/craft/document/save` | Bound JSON or binary workbook snapshot. Workbook Sheets accept `X-Craft-Touched` and `X-Craft-Rebase` headers. | Exact snapshot receipt or a real-time chat merge receipt, 200. Ordinary workbook sessions receive 409 `moved` with the head version and operations URL when their base moved. |
| GET | `/api/v1/pages/{slug}/craft/document/operations?from=` | Craft admission and private read of a workbook Sheet. | Versions after `from` through the head, and replayable operations where available, 200. |
| GET | `/api/v1/pages/{slug}/craft/document/action` | With the human session and generation, list available actions and visible editable sheets. Optional `sortHints` suggest an editable range only for a clear list with headings. At most one sheet gets a suggestion (the saved active sheet if several qualify), with up to 4096 bytes of JSON heading labels. No suggestion is required for a manual sort. With `?attemptId=`, return the committed receipt for this session. A 404 may mean the write is still in progress. |
| POST | `/api/v1/pages/{slug}/craft/document/action` | Requires `X-Craft-Session` and `X-Craft-Generation` for a current edit lease or writable chat admission. Supply sessionId, enginePin, baseVersion, attemptId and one action. For insert_rows or insert_columns give sheet, range (one row or column to insert before) and optional count. For delete_rows or delete_columns give sheet and an inclusive range. For sort, give sheet, the full rectangular range without totals, header (boolean), language (cs, sk or en) and by (one to five distinct column letters paired with order asc or desc). Only Crewship-created workbooks qualify. The server verifies the planned change before publication. Undo takes action `undo` and undoOf naming the author's own operation still at the head. All actions append a version. A different head or mismatched retry returns 409. |
| POST | `/api/v1/pages/{slug}/craft/document/undo` | Craft admission, the current edit lease or writable chat admission generation in `X-Craft-Generation`, and JSON `{operation_id}`. | New version and restored and skipped cell counts, 201. A repeat returns the saved result, 200. |
| GET | `/api/v1/pages/{slug}/craft/document/undo?operation_id=` | Current human credential and private workbook history read. Available with version history disabled. | Saved receipt for this operation with version and restored and skipped cell counts, 200. A missing receipt is 404. |
| GET | `/api/v1/pages/{slug}/craft/document/export.xlsx` | Craft admission and private read. Optional historical `version` requires version history. | Saved workbook bytes as an attachment, 200. `X-Craft-Calculation` is the state of its formula results. |
| GET | `/api/v1/pages/{slug}/craft/document/export.docx` | Craft admission and private read. Optional historical `version` requires version history. | The saved Word version converted to `.docx` as an attachment, 200. `X-Craft-Import-Loss` names what the import left out. |
| POST | `/api/v1/pages/{slug}/craft/document/import` | Same whole snapshot contract; existing explicit native Page only. | Exact committed snapshot receipt, 200. |
| POST | `/api/v1/pages/{slug}/craft/document/reconcile` | Exact original snapshot binding and hash, plus the attempt's `attemptId`; no blind retry. Current write rights and the original admission; the original lease may have expired or moved. | Original pinned commit receipt,200; never an arbitrary latest head. 410 when base+1 is not this attempt: the attempt is retired and can never commit. |
| POST | `/api/v1/pages/{slug}/craft/document/restore` | Current binding and targetVersion. | New committed version and node durability, 200. A restored Sheet file is checked again; while it has to be calculated nobody can save, and the lease is released. 409 `calculating` while the current file is being calculated. |
| GET | `/api/v1/pages/{slug}/craft/proposals` | Craft admission header; private read. | `{proposals: [...]}` open and decided agent proposals, 200. |
| GET | `/api/v1/pages/{slug}/craft/proposals/{proposalID}` | Craft admission header; private read; `ncp_` id. | `{proposal, bytes, content_hash, engine_pin}` candidate or a binary workbook frame with `applicationId` and `format` in its metadata, 200. Missing proposals return 404. |
| POST | `/api/v1/pages/{slug}/craft/proposals/{proposalID}/accept` | `{generation: "1"}` of this admission's lease; Page write. | `{proposal, receipt}` with the new committed version, 200; 409 `stale` when the content changed after base. |
| POST | `/api/v1/pages/{slug}/craft/proposals/{proposalID}/reject` | `{}`; Page write, no lease. | Rejected proposal, 200; 409 when already decided. |

Except availability, agent task controls, initialization and initial session creation, send `X-Craft-Session` as well
as ordinary authentication. Session creation returns `session_token`, the distinct
public `session_id`, `application_id`, and `page_id`. Keep the token only in the
mounted host closure, never in editor messages, local drafts, URLs or public DTOs.
The editor host and its lease controls share one admission; separate admissions
represent separate connections even for the same human.

A reply lost during an outage longer than the lease stays provable: reconcile
checks Page write rights and that the caller is the original admission, not
that its lease is still live. When the editor loses write, it reconciles the
unconfirmed attempt once before retiring; a proven commit and an identical
fresh capture leave no recovery draft, anything else stays offered for
comparison. The expired generation still cannot save.

Every save carries a fresh opaque `attemptId` (8–64 of `[A-Za-z0-9_-]`), and
reconcile sends the lost attempt's id. When version base+1 is not exactly that
attempt, reconcile records the attempt in `craft_native_retired_attempts`
inside the same writer-fenced transaction and answers **410**: it did not
commit and never will. A save of a retired attempt is refused (409) inside its
own publication transaction, so a request still validating when reconcile
answered cannot publish afterwards (#4899). Only the current live lease holder
(that session and generation) can retire, because only it could still publish
the attempt; every retirement first deletes rows whose lease is no longer live
(a lapsed generation can never become live again) or whose base version is
older than the current document head (the base-version fence permanently
refuses those saves). A page keeps at most 8 rows. Without an `attemptId`,
without the live lease, or at that limit nothing is recorded and reconcile answers 409: the outcome stays unconfirmed, the
editor sends nothing and may ask again later. After a 410 the editor resumes with a fresh
capture at the same base and always sends it: it never treats bytes equal to
its old baseline as already saved, because that baseline is no longer proof of
the head. The server's base fence then decides between a new version, an
`unchanged` answer and a visible conflict with the draft kept. The editor runs the same reconcile by
itself after 2, 10 and 30 seconds and then every minute until the outcome is
known, when the browser reports it is back online, and on "Ověřit výsledek",
which also returns the keyboard to the document. A reconcile resends nothing.

Restore answers 404 to the lease holder when the target does not exist.

The snapshot message binds the session, so `crewship craft connect` can
reconcile only on the connection that made the save; the admission token never
leaves that process. From a new process the original snapshot fails the local
session check, a rewritten one stays unconfirmed (409), and a new holder's 410 covers only its own session's attempts. Recovery after losing
the process reads base+1 from the version history and compares its hash and
author with the local candidate.

Renew/release require `{generation: "1"}`. Handoff requires
`{generation: "1", request_id: "public-request-id"}`. Other lease mutations use
`{}`. Generations are canonical positive decimal **strings**, never JavaScript
numbers. Before the first acquisition, the status generation is `null`.

Craft presence lists people with active heartbeats. Both `client` and
`user_id` identify a participant only within the document and server process.
Only callers with current Edit see `editing` or a lease holder added to the
list, including an agent. Version visibility follows the caller's read access.

A lease status has `holder: {actor_id, display_name, kind} | null`, `mine`,
`generation`, `expires_at`, `can_write`, `can_edit`, `acquired_at`,
`handoff_requested_kind`, `handoff_requested_by`, and `can_stop_agent`. An agent holder also has public `agent_id` and `run_id`; its `kind` is `agent`. When the holder is the caller in another editor session, the holder also has `live`: `true` while that session's event stream is open or still opening, which stays a conflict; `false` once that stream closed or the session ended. A closed stream alone is not proof the session ended (a short network drop closes it too): lease acquire stays a conflict until `expires_at` passes, then takes the lapsed lease at the next generation. Only an ended admission (gone, expired or from an earlier boot) is taken over before expiry. Requests are an **array**
of `{request_id, actor_id, display_name, kind}`, visible to the holder. Current
editor admissions are human-only; an agent uses the separate confirmed task binding below. `acquired_at` is presently `null`: the lease does not
persist acquisition wall time, and renewal time must not impersonate it.

When `can_edit` is false, lease reads, mutation responses and stream frames
return null for holder, generation and expiry, with no handoff requests.
One exception: a person who may restore or replace a Sheet whose results are
missing reads its lease, holder included, because they have to know who is
working in it before they replace it.
The stream rechecks Edit before each editor activity frame. A reader
receives a `document_version` refresh signal containing only the version
string visible to that admission. Shared readers get the shared pin. A
read-only chat workbook starts with an empty presence snapshot and follows
the visible document version, regardless of who saved it.

Competing acquisition and stale generations return 409. A handoff advances the
server generation; a late renew or write from the old connection is rejected.
Neither a display name nor a public request ID establishes write authority.

## Native editor startup authority and deadlines

A fresh admission starts its authority/lease metadata stream before document
fetch and iframe import. While a frame bootstraps, lease events update its
advisory view without starting concurrent reader refreshes; one catch-up refresh
runs afterwards if needed. A delayed lease HTTP response cannot replace a
newer streamed lease observation, although successful current-admission proof
is still mandatory. If an in-flight lease read overlaps a metadata observation,
write custody must be confirmed by both; neither source's grant overrides the
other's denial. For the same confirmed custody, the fresh HTTP expiry is used
rather than an already expired queued event. Await continuations do not
republish an older proof over subsequent metadata. Read retirement removes the frame and revokes the held
private journal. An open journal purges its scope; a closed journal may erase
only its own persisted row, and a pure viewer has no private journal to purge.
A terminal monitor failure, including invalid lease metadata, is uncertainty,
not an authoritative Read purge.
It hides content and recovery controls before awaiting capture, retaining the
exact uncaptured frame/journal if capture fails. Engine failure does not exempt
the remaining admission monitor from this retirement. Explicit Read retirement
still revokes the held journal. Temporary metadata transport retries remain
bounded, admission-specific and mutation-free; they are not Read revocations.
Write or other
admission retirement during bootstrap ends that attempt without automatically
reopening or acquiring another session.

In the save lifecycle (`lib/mooring/single-editor-save.ts`), read loss is
terminal: a save or reconcile refused with `read_revoked`, or the host's
`revokeRead()`, stops the lifecycle with the state `revoked` (never `stopped`,
which an ordinary close or identity retirement reports) and requests a journal
purge. Once the refusal has been received, it wins over the write fence: a write
retirement still pending then reports no capture, and a pending Ctrl+S or flush
rejects with `read_revoked`. A refusal that the write retirement aborts before
it settles is not seen; only a later reconcile or the host can then purge. The
shipped native client maps every 401/403 to `write_revoked` and never raises
`read_revoked`; in production, read loss reaches the editor only from the host.

The frame is hidden and inert until the native snapshot/open/snapshot identity
barrier completes and a fresh lease read verifies the original admission's
current credential, Page rights and authority epoch. Cancellation, a replaced
admission or changed person/Page/workspace cannot reveal an old completion. Reader
refresh results (including failures) also belong to their original runtime:
a pending old read cannot stop a successor writer, acquisition or capture,
even when the admission client has not changed.
When a retired writer opens a fresh read admission, its previous frame and
recovery/comparison controls stay hidden until that admission is verified; a
refused admission retains confirmed rows without exposing them or reviving
callbacks from the old session.
If capturing a retired writer fails, its exact native frame and journal remain
held, hidden and inert while reading is unconfirmed. A fresh monitored read
admission may reveal that same frozen buffer and enable a local download; it
never imports a new document, acquires custody or revives the old writer.
Failure hides it again and offers an explicit bounded read recheck. Auth
suspension is terminal for this mount, including during capture or read reopen;
only a new authorized mount can proceed. Explicit read retirement still removes
the frame and revokes the held journal. No copy is downloaded after its read
authority or scope has changed.

| Transition | Required authority and effect |
| --- | --- |
| New scope → starting | Fresh admission; monitor before document delivery; hidden inert frame. |
| Starting → readable | Snapshot/open/snapshot identity barrier and successful original-admission proof; current scope/client/session; no cancellation. |
| Readable → writable | Current lease generation, fresh proof, draft custody and confirmed native access change; never from a retained buffer. |
| Writer → retiring | Input frozen; finish capture/reconciliation before transfer; no premature Saved. |
| Retired writer → fresh reader | Old writer stays retired; hide content during fresh monitored admission and proof. |
| Failed capture → retained buffer | Keep exact inert frame/journal; reveal/copy only with fresh monitored read proof; no import or write. |
| Monitor failure → disconnected | Cancel opening; remove captured reader or hide uncaptured buffer; retain confirmed rows without claiming latest changes captured. |
| Any live state → read retired | Hide/remove immediately; revoke held journal; no late response or download may reveal content. |
| Any live state → auth suspended / scope closed | Hide immediately; fence old callbacks; suspension waits for capture and rejects if unconfirmed; no successor admission in this mount. |

Acquiring write still requires the separate current lease/generation checks,
confirmed native access change and draft custody; startup never acknowledges a
save. A disconnected status claims a retained draft only after a confirmed
local capture, not merely because bootstrap once completed.

Fresh admission/document loading and acquisition have a 60-second overall
deadline. Handoff applies that deadline from the moment the previous writer
confirmed its final save/capture and retired, so it covers the transfer request,
its proof and the reader mount; it never times out a live writer's uncaptured
buffer. How long a holder may leave a request unanswered has no deadline: custody
moves only by the holder's choice, loss of connection, revocation or closing.
Each new
frame has a 50-second overall deadline, including its final authority read;
inside it, the frame has 20 seconds for verified read-only ready and each of the
at most three import RPCs keeps its 10-second deadline, including snapshot
hashing. The connection deadline ends at ready instead of overlapping the
finite import sequence. Neither metadata events nor progress reset these caps.
A timeout advises explicit reload for a fresh attempt, without replaying an
import, mutation or save. Existing captured drafts are not erased on a generic
timeout or disconnection; only proven read loss authorizes their purge. Proof is
a `session_retired` event with `draft: "purge"`, sent only while the credential
is current, or `403 draft_read_revoked` from `draft-key` with
`operation: "check"`, which the host requests after a refused admission and each
entry requests whenever it does not open the editor. Losing Edit is not read loss,
down to Comment: Comment keeps the shared version, so a refused admission alone
erases nothing. An ended credential retires the stream with
`draft: "retain"`. Stages and bounds: [Private browser draft
recovery](pages.md#when-a-draft-is-erased-native-and-project).

## Shared previews and edit capability

`can_edit` is current original-credential and Page edit authority, independent of
whether someone else holds the lease. `can_write` additionally requires this
connection to hold custody. Observers receive no takeover, handoff, publish or
agent controls. An older response without `can_edit: true` grants no UI edit
capability. Server mutations continue to recheck the live authority and lease.

`GET /api/v1/pages/{slug}/craft/preview` uses ordinary human authentication and
`workspace_id`, without a Craft admission. It accepts canonical Read or Comment
visibility and returns only the current shared native version: `version`, base64
`bytes`, `applicationId`, `enginePin`, `editorBundle` and `editorURL`. The live
credential, Page rights, captured authority epochs and immutable native profile
are checked in the same protected transaction as the shared pin. No private
latest version, history, quota, admission or custody metadata is returned. A
missing shared pin returns 404, denied access 403 and disabled/unqualified
profiles 503; there is no fallback to the latest bytes. `preview_enabled` in
availability advertises this separately from observer admission.
The default editor entry requires both `enabled === true` and `can_edit === true`
before mounting the editor host. `can_edit` checks current original-credential
and Page write authority in the same transaction as the other availability
fields. Read and Comment instead mount the shared preview only when
`preview_enabled === true`, without opening a Craft session; missing or truthy
nonboolean edit capabilities grant no host access.

### Read and Comment reach only the shared version

The shared preview is the only native content a Read or Comment grantee reaches.
Everything else needs **private read**: current Edit authority, or the workspace
OWNER/ADMIN read rule, which on a private Page is wider than Edit and stays
audited. That covers `GET .../craft/document`, `GET .../craft/document/versions`,
`GET .../craft/document/versions/{version}` (the shared version included: its
route is the preview), `GET .../craft/document/undo`, `GET .../craft/proposals` and
`GET .../craft/proposals/{id}`. Private read is checked in the read's own
protected transaction, so an admission that lost Edit stops reading at once. A
refusal is 403, the status the preview uses for denied access, and it comes
before the `craft_version_history` flag answers. The `pages:write` token scope is
not required: a read-only token of a person with Edit keeps private read.

Explicit Read still opens an observer admission, and Comment alone does not. That
admission carries custody status only: `GET .../craft/lease`,
`GET .../craft/events` and `POST .../craft/sessions/reauthorize`. Lease status
names the holder and states the generation, expiry and the reader's own
`can_edit` and `can_write`, both false; it carries no version, history or bytes.
Handoff requests are only listed for the holder. `availability.enabled` keeps
meaning "may open an admission", which is why the default editor entry also
requires `can_edit`.

### Revocation of a shared preview (push)

The preview has no event stream of its own. When a grant on a native Craft page
is added or removed (`PUT`/`DELETE /api/v1/pages/{slug}/grants`), the server,
after the grant transaction commits, sends one `page.access_recheck` frame with
the payload `{ "page_id": "<id>" }` to each person the changed grant names: the
user, the members of a named crew, or the workspace members for a workspace
grant (agents are not viewers). It travels on that person's own identity channel
`user:{userId}`, which only that person may subscribe to, so nobody receives a
signal about another user's rights or about a page that is not theirs. The frame
carries no content, no level and no names; it only means "re-check".

An open preview that receives a frame for its own `page_id` (and on
`realtime.reconnected`) immediately repeats the ordinary `craft/preview` read.
On 403/404 or any failed read it removes the frame, closes the editor port and
shows "Sdílený náhled není dostupný". A frame for another page is ignored. If a
read is already in flight, one more read runs after it, so a result that began
before the commit cannot keep the content. The frames are sent after the commit, from a bounded background goroutine in
batches, so a large crew or workspace does not slow the grant response; a
failure is logged and never changes the response. Suspended and restricted
accounts are sent no frame. Removing a member from the workspace or changing
their role (`DELETE`/`PATCH` on the workspace member) sends that member alone a
generic `page.access_recheck` with `{}`, meaning "re-check every open shared
preview". The 30 s timer and the focus/online rereads stay as the fallback for
every change that sends no frame (ownership transfer, removal by an instance
administrator or by leaving, a missed frame). The frame cannot
grant or reveal anything: the answer always comes from the server's own
authorisation of the read. PRD row `A.craft.read-revoked` expects the removal
within about 5 s.

`POST /api/v1/pages/{slug}/craft/document/share` requires ordinary human auth and
`X-Craft-Session`. Its strict JSON request contains `workspaceId`, `pageId`,
`applicationId`, `enginePin`, `sessionId`, `generation`, `baseVersion` and
`targetVersion` (canonical positive decimal strings for generations/versions).
It publishes an existing committed version with current write authority, the
current lease generation and latest-version CAS inside the same transaction.
Only the Page's owner may publish (PRD §5): the transaction also checks that the
caller's original credential is `pages.owner_user_id`, and anyone else gets 403
`only the page owner may share a version`, whatever their Edit grant, folder ACL
or workspace role. A crew-owned Page names no person, so nobody can publish it
until a person owns it again. The lease response reports this as `can_share`.
A Sheet version whose formula results are not known is refused with 409 and a
`code`: `calculating` (wait), `not_calculated` (the calculation did not finish),
`restore_first` (an earlier version without results: restore it, Crewship then
calculates it) or `share_unconfirmed` (formulas Crewship cannot calculate: the
owner answers `share_anyway` for this version, then shares it). A decision
belongs to one person, file and editor. `edit_anyway` moves on to the versions
that person saves from the same editor until another formula has no result;
`share_anyway` never does. A digitally signed workbook without results is not
calculated by itself: its state is `failed` until a person with Edit answers
`calculate_signed`. The results are then saved as a new version, recorded as no
longer matching the signature, and the signed file stays unchanged in its own
version. Once a person has changed the workbook, it is calculated like any other.
A formula that calls a function Crewship does not know has no result even when
the formula hides that, as `IFERROR(…,0)` does, and neither has any formula that
reads it. Where such a workbook has formulas that do not say which cells they
read (`INDIRECT`, `OFFSET`, a table), they count as reading one of them.
A function neither the engine nor Excel's own list knows (a macro, an add-in) is
different: the engine answers `#NAME?` for it and refuses to save a file that
holds another result. Such a workbook is `incomplete` even when it has every
result. Until a person decides, nothing in it changes, and readers and downloads
get the stored results; when all of them came with the file, sharing needs no
decision either. `edit_anyway` then makes it `pending` once more: the server
saves a version in which those formulas, and the ones that read them, hold what
the engine has for them (`#NAME?`, or `0` for `IFERROR(…,0)`), and which asks for
a full calculation, so Excel with the add-in calculates them again. The formulas
do not change. Editing starts after that. Excel's own functions the engine does
not calculate (`WEBSERVICE`, `RTD`) keep the result from the file.
The version the server saves with the results is nobody's change: an agent keeps
the permission to edit that a person gave for the version before it, and a chat
editor's save is merged into it. After `edit_anyway` in a chat the Sheet is
calculated again once nobody has saved for a minute. A file that could not be
read, or whose formulas had no result, is tried again when the engine or the
reader changes.
Sending the previous admission in `X-Craft-Session`
when opening a new one continues the same editor. An agent can read such a Sheet,
with a warning, but not change it. A version that is already shared stays shared
and its readers see a warning.
The same transaction records the original human actor, selected version and
Page in the authorization audit and journal. Unsupported or failed audit writes
roll back publication. It cannot create content or grant access. Rejected publication preserves both
content and the prior shared pin. Success returns `{version, durability:"node",
issuedBy:"crewship", phase:"shared"}`; it is a preview publication receipt,
not acknowledgement of an unsaved native buffer. Clients must first confirm the
exact current native snapshot and must not retry an ambiguous publication.

## Authorization and lifetime

Every operation revalidates the original current human credential, workspace,
Page rights and captured authority epochs. Lease mutations also recheck current
authority after SQL publication. Runtime tokens are hashed in memory; a process
restart invalidates them. Durable lease generations and restore fences prevent
old custody from being revived by backup replacement.

The SSE connection renews only its own authorized current holder every five
seconds, with a fifteen-second lease. Browser focus does not control custody.
No document bytes travel through this stream. `lease` events contain advisory
status; `session_retired` stops delivery and explicitly says `draft: "retain"`
or `draft: "purge"`. Generic 401/403 responses alone do not prove read loss and
must not trigger local erasure. An admission captures the author-relevant
generations of its own human and its own Page (`mooring_authority_generations`
`user` and `page` rows, plus the person's row for this Page in
`mooring_page_grant_generations`, all installed at admission if absent). Any
change whose recipients include that person or that Page (their grants on this
Page, crew or workspace membership, folder ACL, account status, the Page's
owner, audience, folder or panels) retires the old admission, including a
revoke-then-restore cycle. A grant on another Page moves only that Page's
grant generations, so sharing or unsharing another Page, even with everyone or
with the editor's crew, does not retire the session (#5123). The
broad workspace delivery epoch (`workspaces.authority_revision`) is not part of
this fence: creating another Page, changing a grant for someone else on another
Page or adding a member does not retire a live editor. Current Page rights,
membership revision and the original credential are still checked live on
every operation and stream heartbeat. A fresh read admission is separate from
reacquisition.

`session_retired` carries `reason: "write_revoked"` (with `draft: "retain"`)
only when, at retirement, the same original credential still passes the Page
read check and the Page write check is explicitly denied. Every other
retirement keeps `reason: "authority_changed"`. The reason is advisory text for
the person; it authorizes nothing (#4348). The retired admission, its token and
its lease generation stay dead: every write path (save, import, restore,
reconcile, share, lease mutations, proposal acceptance) refuses it, and a later
re-grant does not revive it. On `write_revoked` the browser retires local
writing exactly as on lease loss (input frozen, the unsaved buffer captured to
the private journal, never sent), closes the old client and requests one fresh
admission, which the server grants only after a fresh read check. With a
confirmed capture, a person who keeps private read (an administrator on a
private Page) reads the current version, sees the same read-only editor a
non-holder sees and is offered the captured draft for compare or copy. A Read
grantee is refused the private read (403 on an otherwise valid admission): the
frame is removed and the draft stays sealed and offered to nobody, because a
shared version gives no right to unpublished content; that admission keeps the
event stream open for lease status and shared version refreshes. The draft returns only if private read does. Server comparisons and
proposals leave the page and its state as soon as write is retired, a request
still pending then is discarded, and a comparison needs private read again
before it asks the server. If the admission retires or the stream drops without
a read-loss event, the host opens a fresh one, so a later read loss still
reaches it; a reload opens the shared preview. With unconfirmed capture the
admission only verifies and monitors reading of the same frozen buffer; it never
imports over it or revives its writer, and a refused read keeps that buffer
hidden. An uncaptured buffer may use an explicit bounded read recheck, not a
background retry loop. Any other refused fresh admission hides content without
purging confirmed rows and is not retried; a privacy retirement (sign-out,
another person) still erases the draft and the recovery and comparison
material.
A later read loss on the fresh admission stops delivery
like any other (`draft: "purge"`). That purge also erases the draft row the
retired write journal persisted, even though that journal is already closed:
a closed handle still refuses a Page-wide purge (it must never erase a fresh
mount's draft), so it deletes exactly its own row by its full key
(`eraseOwnRow`). Work still in flight from the replaced admission, such as a
pending document read, is ignored when it completes and never stops the
fresh read-only view. Comment-only access is not native read
access, so an Edit to Comment downgrade gets no fresh admission, but it is not
read loss: the draft stays and the editor keeps asking `draft-key` about the Page.

Original expired or revoked credentials never regain an old admission. Explicit
reauthorization accepts only a separately authenticated newer expiry for the same
still-live identity and epoch. It never extends an already exhausted boot-time
cap or adopts another source identity.

The browser obtains a fresh cookie before initial admission and proactively refreshes
it while the document remains mounted. A successful same-identity reauthorization
replaces the metadata GET with a newly authenticated connection, retaining the
private admission, lease generation, editor and local journal. The previous HTTP
request still expires at its original JWT horizon. A short, bounded retry of a
409 metadata GET only waits for the previous connection to close; saves, custody
mutations and ambiguous outcomes are never replayed. Bearer credentials do not
enter the cookie-refresh flow.

A transport reset, clean SSE EOF or temporary HTTP failure reconnects only
metadata after current same-admission reauthorization. At most eight recovery
attempts back off from 100 ms to five seconds. A 409 while the server still holds
an old stream after transport loss uses the same exponential budget, allowing
several seconds for cleanup. Planned credential rotation keeps its separate
short handoff grace. A valid lease on a stream shorter than five seconds does
not reset the recovery budget. Invalid metadata, authorization
refusal and explicit session retirement are terminal. Exhaustion uses the
existing draft-retaining disconnection path. A periodic or recovery
reauthorization has a 30-second deadline, the interval between attempts; missing
it counts as a failed attempt. Closing the client cancels both
the stream and a coalesced periodic/recovery authorization. No save, custody
mutation or new admission is replayed by this recovery.

## Whole-document configuration and receipts

`craft_native.editor_bundle_dir` names the operator-owned bundle directory.
The existing editor-origin handler verifies each profile digest against its
manifest before serving it under `/_editor/b/<digest>/index.html`, or under
`<configured-editor-origin>/b/<digest>/index.html` when an existing dedicated
editor origin is configured. The profile URL must match that exact mount. Native-only
mode activates no legacy editor or transport. When a legacy mount is also
active, both must explicitly name the same directory; its existing allowlist
order is preserved and native pins are appended. Incompatible configuration
fails closed. Native bundle requests carrying credentials are refused; the
opaque sandbox and credentialless frame policy remain unchanged.

`craft_native.profiles` is a trusted startup map keyed by application. Each
profile has `application`, `engine_revision` (40 lower-hex), `cli_path` (absolute
operator-owned executable), `cli_sha256`, `editor_bundle` (both 64 lower-hex), and
`editor_url`. The operator must qualify the exact source, executable and WASM
bundle together. Startup rejects malformed profiles or a different CLI hash.
Each validation invokes the real `NativeCLIValidator`, hashes its opened file
descriptor again, and rejects repair warnings or lossy roundtrips. Requests never
choose an executable, validator callback or profile. A missing application
profile returns 503. Availability never converts an old Page into this profile.

Initialization accepts `application_id: "wordcraft"` or `"gridcraft"` and base64
`bytes`; the selected application must have an operator-qualified profile.
It requires an existing empty personal Page owned by the authenticated human,
current folder policy and live membership. Crew-owned Pages, existing content,
read-only credentials, reinitialization and client-supplied pins are refused.
The server captures immutable original authority epochs, validates with its
qualified CLI, and commits profile, initial lease and version1 atomically with
final authorization. It publishes the private admission only after commit;
validation or final authorization failure leaves no partial native state.
Ordinary Page creation remains separate.

The native-only operator environment overrides are
`CREWSHIP_CRAFT_NATIVE_EDITOR_BUNDLE_DIR`,
`CREWSHIP_CRAFT_NATIVE_WORD_ENGINE_REVISION`,
`CREWSHIP_CRAFT_NATIVE_WORD_CLI_PATH`,
`CREWSHIP_CRAFT_NATIVE_WORD_CLI_SHA256`,
`CREWSHIP_CRAFT_NATIVE_WORD_EDITOR_BUNDLE` and
`CREWSHIP_CRAFT_NATIVE_WORD_EDITOR_URL`. The corresponding Sheet overrides are
`CREWSHIP_CRAFT_NATIVE_GRID_ENGINE_REVISION`,
`CREWSHIP_CRAFT_NATIVE_GRID_CLI_PATH`,
`CREWSHIP_CRAFT_NATIVE_GRID_CLI_SHA256`,
`CREWSHIP_CRAFT_NATIVE_GRID_EDITOR_BUNDLE` and
`CREWSHIP_CRAFT_NATIVE_GRID_EDITOR_URL`.
These override corresponding YAML
fields without enabling the product flag or any legacy profile. Explicit empty
values remain empty and fail qualification; every startup/manifest/hash check
still applies.

Save and import accept `workspaceId`, `pageId`, `applicationId`, `enginePin`,
public `sessionId`, `generation`, `baseVersion`, opaque `editorRevision`,
`contentHash` in `sha256:<hex>` form, and complete native `bytes` as base64.
Versions and generations are canonical positive int64 decimal **strings**.
For JSON requests, native bytes are bounded to 32 MiB and the encoded body to 45 MiB.
The lease and current original credential/Page rights are checked in publication
transactions, and pins must match the Page's immutable native profile. No HTML
or partial patch stands in for the native model.

A snapshot receipt repeats the exact scope/session/generation/revision/hash and
base binding, gives the exact successor `version`, matching `candidateHash`,
`issuedBy: "crewship"`, `durability: "node"` and `phase: "committed"`. Only this
receipt acknowledges Saved. Reconcile sends the original attempt metadata; it
may return that same pinned commit after another version exists. A lost ACK
does not authorize replaying a save.

A repeat never writes (#5075). These are two separate checks on the server:

- **Attempt idempotence.** A save whose base+1 is already this same identified
  attempt (its `attemptId`, revision, actor and bytes) gets that original receipt
  back, even when the head has moved on. The snapshot message of the committed
  version stores the `attemptId`, because retirement rows are pruned. Another
  attempt with the same revision and bytes is not a repeat: it gets the 409, and
  its reconcile answers 410 or stays unconfirmed. A version with the same
  revision and bytes but no stored id (older than this rule, or saved without
  one) proves neither a named commit nor its absence: a named reconcile answers
  409 and retires nothing, and a named repeat gets the 409. Only a reconcile that
  names no attempt, which asks about the snapshot, is answered from revision and
  hash. A client caught mid-save across the upgrade therefore stays unconfirmed
  until it reloads; it writes nothing.
- **Content equality.** A fresh attempt whose base is the head and whose bytes
  equal the head creates no version and charges no quota. The receipt has
  `unchanged: true` and `version` equal to `baseVersion`; lease, write rights,
  retired-attempt and hash checks all run first. Equality with an older version
  does not count, and another attempt at an older base stays a 409.

A client from before this change rejects `version` equal to `baseVersion` as an
invalid receipt and shows the result as unconfirmed until reload; it cannot
create a duplicate. The agent tool gets the same `unchanged` receipt for a
change that leaves the document as it is.

Ctrl+S decides in the browser first. With content and native state equal to the
confirmed baseline at the current base it sends no save: it retires the local
recovery row and acknowledges the engine with a locally built `unchanged`
confirmation for that exact snapshot, at the confirmed version. The editor port
matches it to the snapshot's own proof and hash, and accepts it only at or above
the last acknowledged version. An untouched rendition of the opened document
counts as that version. Equal bytes with another native state still go to the
server, which decides. While a save is unconfirmed, Ctrl+S first runs one
reconcile: a proven commit becomes the baseline and is judged as above, a 410
lets it send a fresh attempt under the base fence, and anything else fails the
press with nothing sent. A failed row retirement fails the press and keeps the
row; the editor retries once and then delivers the owed confirmation.

Restore supplies the current binding and
`targetVersion`, producing a new version rather than replacing history.

A JSON read returns `version`, base64 `bytes`, `applicationId`, `enginePin`,
`editorBundle`, `editorURL` and quota (`usedBytes`, `limitBytes`, `warning`,
`level`, `retention`). Quota byte counters are strings. `level` is `none`,
`near` (from 80%), `critical` (from 95%) or `full` (at the limit) so the editor
can warn before saving fails. Quota exhaustion returns 413;
conflict or stale custody 409; invalid native data 422. Existing versions remain
available. Generic denied writes retain the local draft; only proven read loss
requires its erasure.

## Real-time chat workbooks

An authenticated browser can include `chat_id` when opening a workbook in its
owner's private chat. The server checks that the chat references that Page and
that the original credential has private read access. A writable admission
returns `realtime_sheet: true`, `can_write: true` and `generation: "1"`.
The opaque session ID scopes that generation to the original credential,
Page and captured authority epochs. `GET /craft/lease` reports the
admission's current edit authority with `holder: null`. Write access and the
chat reference are checked again when publishing and reconciling.

Every save and reconcile in this mode carries an `attemptId`. For a save over
its current base, the server returns the existing exact snapshot receipt. If
an agent has changed the head, the server verifies the submitted cell changes
against the original base and walks the journal through the current head. It
keeps independent cell edits and the agent's input in overlapping cells. A
new edit after the agent's version is displayed can change those cells again.
The server checks the resulting workbook against the head's preserved parts
and compares the head again in the publication transaction. Unproved changes
leave the local draft available for recovery.

A JSON merge answers 200 with `kind: "merged"`, the original `submitted`
attempt ID, base, editor revision and content hash, the actual `receipt`,
`head_content_hash`, canonical base64 `bytes`, `overlap`, `agent_ranges` and
`head_ranges`. Each list contains up to 256 precise `{sheet, a1}` pairs.
The server proves net typed inputs across the authorized version history
before this attempt. Only effective agent changes participate in agent
precedence. The editor verifies canonical differences against the union of
`agent_ranges` and `head_ranges`. A cell restored to its base input stays
in Undo history and is absent from both lists. An unrepresentable list
returns 422 with reason `too_many_ranges` and leaves the draft recoverable. `receipt.contentHash`,
`receipt.candidateHash` and `head_content_hash` all hash the canonical bytes.
If all submitted changes overlapped, `receipt.unchanged` is true and its
base and version both identify the confirmed head. Reconcile of the same
attempt returns the original answer even after the head advances. An absent
attempt retired by reconcile can no longer publish.

The next message may carry Allow against an older visible version while the
editor catches up to the agent's own commits. Admission advances consent to
the current head only when each intervening revision is a journaled write by
the same agent in the same chat, with a matching admitted run and the
original person's recorded consent and authority epochs. A human edit, Undo,
another agent or an incomplete history requires a new Allow. Admission checks
the history again when storing the new message's exact consent version.

An agent write in the chat needs complete Undo evidence from the version it
actually changes. The workbook, the operations journal, the inverse and the
audit commit together. If a typed inverse cannot be captured or stored, the
agent's request leaves the head unchanged. Undo retains later changes to each
cell, including cells whose inputs were changed and later put back.

The authorized chat apply accepts supported in-workbook formulas for
`cell.set` and `range.setValues`. To change the prefix of a formula’s
leading string literal, use standalone `range.replace` with the sheet,
range and `match: "formula_literal_prefix"`. This keeps the rest of the
formula and its references. The complete batch is saved with typed Undo
or refused together.

The existing SSE stream sends `sheet_agent_presence_snapshot` with
`{operations: [...]}` at connection time and `sheet_agent_presence` as
operations start, refresh or end. Events identify an operation, a run and its
agent, and include up to 32 current ranges and a TTL. The `kind` field is
`read` for inspection or `write` for changes. It is included in the initial
snapshot and remains the same through refresh and end. A range list marked
`truncated` displays the ranges the server could fit. Delivery requires fresh
Edit authority for the referenced Sheet and private read of its chat. Session retirement
ends the stream and leaves recovery to the existing draft policy.

## Native agent tasks

The instance agents switch (Admin › Artifacts › Applications) admits these
tasks. It starts on wherever an application is trusted, until an administrator
turns it off; `craft_native.agents_enabled` or
`CREWSHIP_CRAFT_NATIVE_AGENTS_ENABLED` fixes it on or off instead. The operator
must configure the qualified original CLI and the supported private Claude Code
runtime with its current sidecar. Unsupported or unavailable runtimes refuse
admission before accepting work.

An authenticated human with current Page write access may send
`POST /api/v1/pages/{slug}/craft/tasks?workspace_id=…` with exactly
`{chat_id, message_id, whole_document: true}` and an optional
`mode: "propose" | "apply"`. The message must be that human's
persisted original user message in the actual registered agent's chat, saved
as a native Craft instruction in a private chat that human created: such a
message started no turn. An ordinary turn or a group chat message is refused,
because the first has already reached agent logs and the journal and the second
is shown to people without Page access. The host
captures original credential/authority epochs, the whole-document consent and
immutable work input. A confirmed original provider exec and matching current
work attempt are required before the actual run credential can access the
native document. An ordinary run, a database row, an old grant, or a claimed
actor/mandate is insufficient. Repeating the same message/Page/agent cannot
launch another task; a new task needs a new original message and consent.

Every refusal of a start is `403` and, inside the host, the same mandate
denial. The reason is decided only after Page authority passed (#5596). Until
the requester is shown to be able to see and edit the Page, the refusal is the
generic `{error}` body and depends on no policy, chat or registry state. That
includes the registry limit, which is checked after Page authority. After that
point the body is `{error: "native Craft agent task denied", reason}`. The
reason is one of `workspace_policy_disabled`, `crew_not_allowed`,
`chat_unavailable`, `chat_not_private`, `instruction_not_recorded`,
`instruction_unusable`, `agent_unavailable`, `not_owner_or_delegated`,
`duplicate_task`, `capacity`, `credential_expiring`, `clock_unavailable` or
`task_too_large`. Telling these apart reads only the requester's own chat and
message, that chat's agent and the workspace policy row. A database error in
those reads keeps the generic body. The owner/delegation and policy checks
report a failed lookup as a refusal, so a transient error there can surface as
`not_owner_or_delegated` or a policy reason; it is still a denial. The reasons are deliberately not opaque to an
authorized editor: one who holds their own recorded instruction learns whether
the workspace agent artifact policy is on and whether it allows that agent's
crew. The owner/delegation check runs after the instruction and policy checks,
so `not_owner_or_delegated` only ever concerns an agent the requester already
has their own recorded instruction with, never any agent in a chat they can
merely see. A Comment or Read grantee, a non-member and a caller
naming a missing Page all get the same generic answer.

The mode follows Q16 (owner decision 2026-10-19). The author's targeted
instruction is the mandate. Without `mode`, a document in the author's personal
space (private, unfiled, not crew-owned, owned by the author) is changed
directly, and any other document gets a proposal. `mode: "apply"` on a shared
document is the explicit direct mandate. The work input records the resolved
mode and whether the human chose it. A proposing task is refused `craft_apply`
and lease acquisition with `409 {reason: "proposal_required"}`, even when the
lease is free. The publishing transaction checks the same rule again. Moving
the document out of the personal space advances its authority epoch, which
stops the task before any further write.

The normal human CLI uses the same explicit consent, Page authority and
instruction send:

```sh
crewship craft task instruction AGENT "TEXT" --workspace WORKSPACE
crewship craft task start @PAGE --chat-id CHAT --message-id MESSAGE --whole-document --workspace WORKSPACE
crewship craft task status @PAGE WORK_ID --workspace WORKSPACE
crewship craft task stop @PAGE --workspace WORKSPACE
```

`craft task start` requires a true `--whole-document`; it never supplies consent
by default. These human commands do not use the native editor session or agent
credentials. Stop reports the actual cancellation/termination fields, rather
than assuming the process has stopped. Mutations are not replayed on failure.

The native editor offers the same start in the browser ("Upravit agentem")
without any further endpoint. It appears only when `/craft/availability` answers
a literal true for `agents_enabled` and `can_edit` (for a Sheet the answer carries
`agents_refusal: "chat_only"` instead, and the Agent drawer says how to have an
agent change it in a chat), and never while the host is
read-only, retired, blocked on an uncaptured draft or retiring its write. The
person picks an agent, writes the instruction and ticks "Agent smí upravit celý
dokument"; nothing is created before that deliberate action and consent is never
remembered for a later start. Starting opens a new private chat with that agent
(`POST /api/v1/agents/{agentId}/chats`) and sends the instruction with the normal
chat client, marked `metadata.native_craft_instruction: true`. That literal flag
persists and echoes the message but starts no chat turn, so the instruction
reaches no ordinary run, agent log or other member's diagnostics; the flag cannot
be combined with Page context, an ask form or a document intent. Once the echo
has named the persisted `message_id` and the send has settled with `done`, the
editor sends the task request above exactly once. An end of the attempt
invalidates it synchronously, so a host that retires in the same render neither
sends nor posts. Any refusal or lost reply is reported and not repeated, because
a message can launch only one task. The chat itself stays ordinary: a later
message the person writes there starts a normal turn, whose history leaves the
instruction out so the agent cannot repeat it into its logs. The instruction is
also left out of the Keeper judge's prompt, the operator model, conversation
search and shared chats. The transcript alone keeps it, for the chat's audience. Whatever copies a
transcript into a new send keeps the classification and stops: `chat retry`, `retry`, `copy-prompt`, the browser's
Regenerate and Edit and resend refuse a marked message, and `recap`, the `history --prompts` preview, the `export`
bundle's `prompt.md` and the "from this conversation" action forms leave it out.
Offset and limit on the default read count only the messages it returns. A person who retypes the text sends an
ordinary turn.
The outcome appears in the task status panel, and `craft_task_id` is added to the
URL. A document a person holds is started the same way: admission does not
consult the lease, the run's `craft_acquire` gets 409 and it records a proposal,
which the status names. The control refuses to start while an agent holds the
lease, because that run's refusal has no defined proposal route.

The accepted response is `{work_id, status: "queued"}`, HTTP 202. It is not proof
of execution or a save. The same original human can inspect
`GET /api/v1/pages/{slug}/craft/tasks/{workID}?workspace_id=…` under fresh current
Page write rights. This read-only projection contains actual bounded tool
outcomes and `last_committed_receipt`, never prompt or command bodies, native document
bytes or credentials. `outcome` is `saved` once the run has a committed receipt,
or `proposal` with `proposal_id` when it recorded a proposal instead; it is
absent while the run has neither. The last receipt is explicitly historical; an uncertain
or in-flight later attempt is not Saved. Append `craft_task_id=<work_id>` to the
normal native editor URL to inspect this task in the editor. That selector is
not authority and never starts or resumes a run.

When the application has craft agent tools and the workspace flag
`craft_agent_tools_<app>` is on (every application except Sheet), the task's
agent gets the same tools as in a chat: `craft_documents`, `craft_tools`,
`craft_call` and `craft_undo`, on the task's one document. The host runs them
through the same service, engine, verification and saving path; only the
authority differs. Every read and write is checked against the task's grant,
and there is no chat card, so what may not be saved directly becomes a
proposal: a change on a shared document, a change a chat would ask the person
to confirm, and a change while a person holds the editor. A later change of the
same task continues from its own open proposal and replaces it, so one
proposal holds the whole task. `craft_create` and `copy_as` are refused.

When the agent ends, its closing answer (at most 4,000 bytes) is in `reply` of
the task status. Only the person who started the task reads it, and it is kept
only in the server's memory: it is not logged, journaled or stored, and is gone
after a restart. Without an answer, `failure` says why nothing changed.

A Sheet, and an application without those tools, keeps the calls below.
The task's original agent then calls the fixed sidecar MCP tools `craft_read`,
`craft_acquire`, `craft_renew`, `craft_apply` and `craft_release`. They forward the
actual run credential and crew IPC identity to the fixed private native-task
RPC endpoint. Requests cannot select a Page, actor,
run, executable or profile. The host binds every call to the one captured task
and rechecks current original rights and epochs at the final SQL writer.

Acquisition uses the same EditLease as the human editor. A human holder returns
409 with `holder_kind: "human"`; no engine mutation or version is published.
Generations and base versions remain canonical positive decimal strings.
Apply requires the current `generation`, exact `base_version`, a new bounded
`request_id` and structured `commands`. The original engine performs the edit;
the existing NativeStore validates the complete returned native document and
publishes through the same lease/CAS/VersionStore path. There is one publication
attempt. An exact repeated request only reconciles its original snapshot; it
never reruns the engine. A changed packet with the same ID conflicts, and a
historical receipt cannot clear another attempt's uncertainty or downgrade the
last confirmed version.

The initial command surface is deliberately narrow: Word supports
`caret.docStart`, `caret.docEnd` and plaintext `text.insert`; Sheet supports
scalar/literal `cell.set` and `range.setValues` (both take an optional `sheet`
name; a bulk write is at most 1000 rows by 200 columns and never runs past the
last cell). Word `text` and Sheet `cell.get`, `sheet.read` (at most 10,000 cells
per call; optional `sheet`, `formulas`, `formatted`) and `document.inspect` (the
sheet list) provide bounded original-engine reads. File/system commands and formulas supplied through this
initial agent tool are refused. This does not restrict the human editor's
original feature surface. Executables are operator-pinned and rehashed before
executing the same file descriptor; document paths are private host-generated
files, with no shell interpretation or inherited host credentials.

For a workbook attached to the current chat, `craft_sheet_apply` also
accepts a standalone `range.replace` command. Its parameters are `sheet`,
`range` (an unqualified A1 address or rectangle of at most 10,000 cells and
200 columns), a nonempty `find`, `replace` (which may be empty), and
`match: "prefix"`. The server matches the exact case-sensitive prefix of
literal text in the fenced workbook version. It keeps unmatched cells,
formulas and nontext types unchanged, and writes replacements as text.
The existing engine write and version path records the exact ranges and
typed inverse for Undo. The replacement must fit in at most 64 contiguous
write blocks and 256 KiB of expanded commands. A larger expansion is refused
before writing cells. The receipt returns `changed_cells`; zero retains
the existing version. An identical request ID and packet in the same run
returns the original outcome without applying again. The tool response leaves out
the expanded cell values.

Pivot tables are not refreshed by an agent change. A change to the data a pivot
table (or a `GETPIVOTDATA` formula) reads leaves the pivot's saved values as
they were, the way a spreadsheet does until its pivot tables are refreshed. The
engine has a refresh command, but on the reference workbook a refresh followed
by restoring the data did not return every cell to its original value, so the
agent is not offered it. The agent tool says so, and the agent tells the person
that pivot tables are not refreshed after it changes such data.

The normal fifteen-second lease is unchanged. A live authenticated apply renews
its exact lease every five seconds only while that bounded request remains
alive. Between calls the agent must explicitly renew. The holder is
`agent:<actual-agent-id>` with public session correlation
`native-agent:<actual-run-id>`; the immutable version retains that actor and run
alongside the captured work/run provenance. Detailed original consent auditing
also depends on the existing work/run ledger retention. No human session is
borrowed and no separate version ledger is introduced.

Only the original human, with fresh current Page write rights, can send
`POST /api/v1/pages/{slug}/craft/tasks/cancel` with `{}`. The host retires only
that registered agent's exact lease and permanently closes the grant under the
SQL writer before acknowledging. It cannot force a human holder. The response
reports `grant_revoked`, `lease_retired`, `cancel_requested`, `stopped` and
`stop_pending`; physical process termination is not assumed from cancellation.
The human editor exposes Stop only when `can_stop_agent` is true. A stopped
process is successful only with retired custody and either a qualified actual
Node receipt (`native_outcome: "saved"`) or a proposal this run recorded
(`native_outcome: "proposal"`, `native_proposal_id`); a run with neither fails
with "native agent finished without a committed native receipt", and uncertain
outcomes remain distinct.

This pilot retains at most 128 captured task entries per process and at most 64
apply IDs per task. It refuses further work instead of evicting uncertain
authority. The private status timeline retains the last 64 actual completed tool
responses and is explicitly `current-host-only`; a restart cannot reconstruct a
grant or its timeline from SQL. Durable native versions and original receipt
metadata remain in VersionStore. Existing documents are never migrated.

## Craft agent tools (craftagent)

The `internal/craftagent` package serves native tools from every Craft application to an agent run.

- **Provisioning**. On a new installation the five native tool flags and
  the GridCraft structural flag start enabled. Existing workspaces retain
  their settings. The server registers adapters before downloading packages
  and resolves a qualified engine on each call. A missing package cannot
  serve requests. New agents receive the bundled Crewship Craft and Excel
  guides. Existing agent skill choices are preserved. Private direct chats
  open live Sheets from Files by default.
- **What may be offered** is declared once per application in
  `internal/craftagent/policy/<app>.json` (name, read or write, class, formats,
  blocked with a reason). The catalog an agent sees is that policy cut to what
  the pinned engine itself reports, to the document's format and to what this
  engine, host and format can save without loss (`Adapter.Savable`); write
  tools only while the person's **Allow agent edits** holds. The GridCraft MCP
  allowlist is derived from the same file. Every layer still checks calls
  itself.
- **Surface**: MCP tools `craft_documents`, `craft_tools` (compact search,
  `tool` for one schema), `craft_create`, `craft_call` and `craft_undo`, and `crewship agent craft documents|create|tools|call|undo`,
  all through the internal host route `craft-native/agent-tools` (sidecar token only).
  The bundled guides prefer MCP for interactive work and the CLI for scripts.
  Both follow `next_offset` through the same catalog. A host operation may map
  to a native command or a sequence of calls. Native command counts alone
  cannot establish support. PdfCraft bookmark paths are one-based indexes
  within the bound document. The host supplies the engine document ID.
- **Binding**: the host derives the document from the run on every call (the
  chat run binding of `artifact_run_scope`); the agent only names a bound
  document. An application other than GridCraft binds only with a registered
  adapter and its workspace flag `craft_agent_tools_<app>` on (missing = off).
  Fresh installs and upgrades enable the six seeded tool flags and the
  qualified GridCraft structural flag by default. Existing administrator
  choices and workspace overrides still apply. DeckCraft's flag opens nothing
  until its package is installed: no release includes it yet. A versioned edit request
  rejected at send time must not silently become a read-only turn.
- **Creating** (`craft_create`): the run of a person's own message in their
  private chat makes a document they own, private to them, under the rules of an
  App an agent creates: the person's right to create and current sign-in, the
  crew's artifact policy, the application open to agents. A question creates
  nothing, and a run with no person behind it does not either. The first version
  is the application's empty document or a file the run may read, stored through
  the checks of a person's own upload. `request_id` names one document per run.
  The agent keeps changing it in later messages of the same chat, with no
  consent version, until the owner turns its edits off (`edits_off_at`); a newer
  version by the person still answers `version_moved`.
  With `from_doc` a new PDF is drawn by the Word engine from the head version of
  a Word document of the run (`from_doc` excludes `source`). The right to read it
  is checked before it is read and in the transaction that stores the PDF; every
  failure answers the same `not_bound`. `made_from` names the page and version in
  the answer, in `craft_documents` and in the audit row of version 1, and the
  PDF's description names the version without the document's name. The export
  shows the final text without comments, and `stored` says so when there are any.
  Each paragraph and table cell of the body, and the page header and footer when
  the document has only one of each, is looked for in the PDF's text whole
  (`craftagent.FindPDFText`); `stored` names what was compared and what was not.
  A paragraph is looked for in parts where a tab, a line break, a field or a
  picture divides it; a part without a letter or digit is left out, and a search
  that ran out of its budget counts as not compared.
  The counts are kept in the audit row of version 1 (`made_from_check`), so a
  repeated request gets them again; comments, tracked changes and an open editor
  are not kept and only the first answer tells them. A repeat answers
  `not_bound` once the run may not read the PDF or the Word document any more.
  `GET /api/v1/audit` leaves `made_from_*` out for a reader who would not see the
  Word document's own rows, and `craft_documents` for a run without it. Of the engine's own message only the
  code points it can't draw, and that a picture is missing, are passed on.
- **Pictures**: a call names a picture as `attachment:<id>` or as a file of the
  run's crew in the agent's output folder or `/crew/shared/` (`craftRunPictures`,
  the rule of `craft_create`; links are refused). `files` in the answer names
  what was read. An attachment is read by the
  rule of every attachment read (`chatqueue.RunFileAudience`); one of another
  chat answers like one that does not exist. The right is checked before the
  file is read and again in the transaction that saves. That transaction also
  refuses an attachment when the document has a reader the chat doesn't
  (`craftWiderThanChat`: `documentReader` against `chataudience`; a public or
  client link always counts as wider). A workspace
  administrator (OWNER or ADMIN) may read the person's private document but not
  the chat. When nobody else is wider, the document is private and it is the
  person's own, the call answers `needs_confirmation`: the question names the
  files with their whole names, says whether they go into the original or a
  new copy, and who else will see them; names that don't fit are refused
  (`question_too_long`). The confirmation
  holds for that call only; the saving transaction works the question out again
  and saves nothing unless it is still the confirmed one. The answer is the
  person's own decision, so it also counts after the run was stopped, with every
  right checked again. The check does not follow a file
  the agent itself saved to its output folder; the agent's guides forbid that. A repeated request
  leaves out `files` the run may no longer read, and then `warnings`.
  `craftagent.ReadPictures`
  accepts PNG and JPEG files up to 10 MiB each and 64,000,000 pixels per call.
  The 24 MiB total applies independently to source files and prepared copies.
  Location and camera data are removed. JPEG copies keep only image data,
  JFIF without thumbnails, Adobe color information and ICC profiles. PNG copies
  keep only critical chunks and supported rendering information (transparency,
  color, background and pixel dimensions).
  Only JPEGs requiring an EXIF transform are re-encoded (quality 92, then 80
  if necessary). The ICC profile is preserved. WordCraft compares the embedded
  file byte for byte with the prepared copy. Source files are unchanged.
- **Writes**: `base_version` and `request_id` are required. The Service checks
  the head (`version_moved`) and the consent version (`consent_stale`), runs the
  adapter on the base bytes, refuses any engine-reported loss or failed host
  verification (`lost_fidelity`; an adapter that is a `Copier`, DeckCraft, may
  put that result into a new document with `copy_as`, which lists the losses
  and leaves the original alone; a refused copy needs a new `request_id`, the
  old one repeats the refusal; the transaction that stores the copy finishes
  the request, so a repeat never makes a second one), takes the agent's edit lease (a person's lease
  refuses `holder_human`) for the save alone, checks the head again
  (`version_moved`), saves through the NativeStore's compare and
  swap, writes a `craft.agent_tool` journal line and returns the editor
  hand-off event (`craft.agent_version`: mode `replay`, `adopt_bytes`,
  `lease_handoff` or `reload`). GridCraft keeps its hardened chat-run save
  path (`Committer`). A request id is idempotent within the server process.
- **Undo** of an agent version saves a new version with the bytes of the
  version before it; after a later human save it refuses `compare_required`.

## Current implementation boundary

The backend has direct-handler and real-Router two-human regression coverage.
Whole-document routes require an already explicit native Page and a trusted
qualified profile; only the explicit owner-only native initializer may create
that profile on an existing empty Page. Page creation, full editor mounting,
proposals and agent execution,
one-hour browser acceptance and 2,000 changing saves are separate integration
capabilities; coverage of one does not establish the others.

New Doc offers Word and Sheet only when their independent `wordcraft_native` and
`gridcraft_native` status capabilities are literal true. These capabilities
advertise live, qualified profiles without enabling the older Docs engine.
The owner-only native initializer receives the selected original engine's
canonical blank bytes for a fresh Page. Creation releases only its exact lease
generation; an ambiguous release can reopen the confirmed document with fresh
read-only admission, while an ambiguous initialize is never repeated. Existing
native Pages retain their application descriptor when opened from the Pages list.

The native blank Word asset is serialized by the original engine separately from
the older checkpoint blank. For explicit qualification, set
`CRAFT_QUALIFICATION_ENGINE` and `CRAFT_QUALIFICATION_SHA256` to the original
pinned Word executable and hash, then run
`crewship-heavy go test -tags craft_native_engine_qualification ./internal/mooring -run ^TestNativeCLIValidatorCanonicalWordCreation$`.
The run must execute and pass, including refusal of the old lossy float promotion.

The canonical Sheet asset is the qualified GridCraft CLI's native output, used
without model conversion. Set the same two qualification inputs to the original
pinned Grid executable and hash, then run it separately:
`crewship-heavy go test -tags craft_native_engine_qualification ./internal/mooring -run ^TestNativeCLIValidatorCanonicalSheetCreation$`.
It must accept the actual creation bytes and reject an authored extension that
the engine would discard. Both are qualification-only inputs, not server
configuration. These explicit runs fail when inputs are absent; ordinary unit
builds exclude them. Default CI is not evidence that either engine executed.

The human and agent transport boundaries have targeted API, original-engine,
private-process, retirement, cancellation and receipt regressions. Live editor
and genuine dispatched-agent acceptance must still qualify the exact release;
unit provider/model fixtures are not live agent evidence. Complete
visible-editor feature acceptance remains separate work.

## Agent proposals

When a person holds the lease, an agent never waits for, steals or retries it.
`craft_propose` runs the same allowlisted original-engine commands over the
exact `base_version` the agent read and stores the complete candidate in
`craft_native_proposals`; the document, its versions and the lease are
unchanged. At most 16 proposals per document may be open. Before counting, a
new proposal marks every open proposal whose base content differs from the
current head `stale` (decided by `system:superseded`; rows are kept), because
such a proposal can no longer be accepted. A proposal over an older version with
identical content stays open, since accept still applies it on the head. The stored idempotency key includes the authenticated run. A different run of
the same agent has a separate request namespace and cannot adopt its earlier
candidate; the display author remains the agent identity.

Apply and propose requests share a limit of 64 admitted change attempts per
run; reaching it returns 429 before another engine invocation. Exact retries
consume no further slot and never rerun the engine, including after the document
advances. Changing commands under the same request identifier conflicts. An
unknown save or proposal commit blocks new changes with 503 until that exact
request is reconciled. Only its pending candidate is retained for this purpose;
completed or definitely refused candidates do not accumulate in memory.

All retained proposal content, including rejected, stale and accepted rows,
counts toward its own per-document proposal allowance (by default 256 MiB plus 256 KiB for workbook Sheets and 64 MiB for other documents,
`NativeStoreConfig.MaxProposalBytes` for trusted host configuration). This
allowance is separate from human version history: filling it refuses additional
proposals while leaving the human's available history allowance intact. Accept
charges the newly saved version to version history and keeps the candidate in
the proposal allowance. Reject never replenishes either retained candidate space
or the human's version history.

Accounting uses exact bytes for older rows restored as TEXT and reserves decision
metadata up front. Native BLOB lengths use SQLite's metadata-only length path;
Read, View and Save do not scan retained candidate payloads. Insertion and the
proposal budget check share the authorized writer transaction; a refusal rolls
back the new candidate without deleting any confirmed candidate or version.
These are document allowances; aggregate workspace/disk reservations remain a
separate storage requirement.

A proposal is a successful task outcome: the work item and run succeed with
`native_outcome: "proposal"` and `native_proposal_id`, and the task status shows
`outcome: "proposal"` with `proposal_id`. Only a proposal recorded by this run's
own session counts. A different run may reuse a client `request_id`; it records
its own proposal instead of adopting an earlier run's candidate.

A person with an admitted session and private read reviews them
(`GET .../craft/proposals`, candidate bytes at `GET .../craft/proposals/{id}`)
and decides once. Accept is
the person's own fenced save: Page write rights, the immutable profile, this
admission's lease generation, base == latest and the open state are checked and
the version and decision commit in one transaction. The editor saves the
holder's state before accepting; versions that only repeat the base bytes do not
count as a change, and the proposal applies on the current head. If the document
content moved on, the proposal becomes `stale` and nothing is applied; it is
never rebased over changed content.
Reject needs write rights but no lease: any co-editor with current Page write
rights may reject a proposal while another person holds the lease, and the
document is never changed. Reading the list and a candidate uses the same
session-bound read gate as the document, so a Read-only admission can review
but not decide; Comment-only access is not admitted at all. A proposal id is
resolved only within the admitted page and workspace; another page's id
answers 404. The agent cannot decide its own proposal.

The bounded proposal review list puts all open proposals before decided history,
then orders each group by creation time. Newer decisions cannot hide a pending
proposal; the per-document open-proposal cap remains 16 and the list cap 50.

### Provenance of an accepted proposal

Accepting never turns the agent into the writer. The saved version's recorded
actor is the person who accepted it (`user:<id>`): that person is the approver
and the writer. The agent stays the proposal's author. Both are visible:

- Every proposal view (list, candidate, accept and reject responses) carries
  `decided_by` and `decided_at` once the proposal is no longer open.
  `decided_by` is a `NativeCraftDecider` (`actor_id`, `display_name`, `kind`).
  `kind: "human"` names the person who accepted or rejected it, and also the
  person whose accept found the document content changed: that accept records
  the proposal `stale` with the attempting person as decider. `kind: "system"`
  (`system:superseded`, display name `Crewship`) appears only when a new
  proposal's sweep marked an open proposal stale before anyone decided. Only
  the actor id and display name are returned, never other profile data.
- A version history entry (`GET .../craft/document/versions` and
  `GET .../craft/document/versions/{version}`) saved by accepting a proposal
  carries `proposal: {id, author}`, with `author` in the history's own author
  shape (`kind: "agent"`). The entry's own `author` is the accepting person.

The link is derived, not stored on the version: an accepted proposal row
matches a version when page, workspace and `result_version` agree and the
version's recorded actor equals the proposal's `decided_by`. A plain save is
never attributed to an agent. The provenance is read under the same live
private read authority as the history listing, before the administrator audit,
so a caller who cannot read the history sees neither the history nor its
proposals. No migration was needed.
