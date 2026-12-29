# Crew files

The files a crew works with: each agent's home, the crew's shared tree, chat
attachments and run records. This page states what the file routes and the
crew runtime do today, and where the boundary between them is not yet
enforced.

[Specs index](README.md)

## Places and storage keys

The server stores crew files under `CREWSHIP_STORAGE_BASE_PATH`. A listing
answers with storage keys; the container sees the same bytes through bind
mounts (`prepareCrewDirs` and `buildMounts`, `internal/provider/docker`).

| Place | Storage key | In the container |
|---|---|---|
| Agent home (working outputs) | `<crewId>/<slug>/…` | `/output/<slug>/…` |
| Chat attachments | `<crewId>/<slug>/attachments/<chatId>/<attachmentId>/<file>` | `/output/<slug>/attachments/…` |
| Run records | `<crewId>/<slug>/runs/<runId>/…` | `/output/<slug>/runs/<runId>/…` |
| Crew shared | `crews/<crewId>/shared/…` | `/crew/shared/…` |
| Agent durable state, run homes | `crews/<crewId>/agents/<slug>/…`, `crews/<crewId>/runs/<slug>/<runId>/…` | `/crew/agents/<slug>/…`, `/crew/runs/<slug>/<runId>/…` |
| Workspace checkout | `workspaces/<crewId>/…` | `/workspace/…` |

### Two request shapes

The content routes (`files/save`, `files/download`, `files/delete`) take
`<crewId>/…` or `shared/…`. A listing's `subdir` is relative to that
listing's root: the crew's output root (plus `shared/…`) for
`GET /api/v1/crews/{crewId}/files`, the agent's home for
`GET /api/v1/agents/{agentId}/files`. The web client converts a storage key
with `lib/crew-files/paths.ts`, one function per shape;
`internal/server/routes_files_contract_test.go` pins the server side.

## Upload size

Admin → Infrastructure → Limits → Uploads sets the instance limit for one
new chat attachment, Files upload or Sheet workbook upload
(`uploads.file_mib`). The default is 80 MiB. Administrators may raise it
to 256 MiB for XLSX and XLSM. Other files retain the 80 MiB ceiling.
Uploads above 80 MiB require a matching workbook type and archive checks.
The minimum is 1 MiB. Changes apply to the next request and leave downloads
of existing files available. The API reports the current size in
`X-Crewship-Upload-Limit-MiB`.

Files sends one raw file per PUT. Chat uses multipart requests and reserves
another 1 MiB for form fields and framing. A first message accepts up to
eight files totaling at most 160 MiB or the configured workbook size,
whichever is larger. Files of up to 80 MiB together still have a 160 MiB
allowance. Issue attachments keep their own limit.

## Who writes what

| Place | People and scripts (file routes) | The runtime |
|---|---|---|
| Agent home, Crew shared | write, subject to the caller's role | the agent writes as UID 1001 |
| Chat attachments | the chat's audience (`internal/api/chat_attachment_paths.go`) | — |
| Run records | read only, never written or deleted | the run writes them |
| Generated agent configuration (eight names at the agent root or directly under `runs/<run-id>/`, see `authz.IsProtectedConfig`) | never read, never written | the orchestrator writes them |

The file routes refuse, with 403:

- a write or delete inside `<slug>/runs/` in any letter case;
- a delete of a folder that holds run records: the crew's output root, or an
  agent's home that has a `runs` folder;
- a write over the generated agent configuration.

The refusal sits in crewshipd's handlers (`refusedCrewWrite`,
`holdsRunRecords` in `internal/server/routes_files.go`), which every door
reaches: the web API, the CLI (`crewship crew files`, `crewship agent
file-write`) and chat attachments.

### Reading run records

A run's records have the audience of the run's chat, as the run journal
records it (`chat_id` of the run's `run.started` entry). A run without a chat — schedule,
pipeline, trigger — is the crew's. A run folder that no run of the workspace
explains is reserved to workspace OWNERs and ADMINs, like an orphaned
attachment folder. Listings drop the folders a caller may not read; a single
file answers 404.

## Uploads into an idle crew

A provisioned crew's trees belong to UID 1001, so the server writes there
through the running container. A crew is idle most of the time, so a write
that needs the container while it is stopped is staged instead of refused:

1. The bytes are stored server-side under `.staged-uploads/<crewId>/`
   (`<slug>/…` for an agent's home, `.crew-shared/…` for the shared tree;
   `internal/stagedupload`). Run records and the crew root's own files are
   never staged.
2. The save answers `200 {"status": "staged", "detail": "…"}`: accepted, not
   yet visible to the agent.
3. Listings show the file with `"pending": true`; a pending version that
   replaces a stored file carries its own size and time. A download returns
   the pending version. Deleting the path removes the staged copy too.
4. Whatever starts the crew runtime next — a chat turn, a routine, a webhook,
   the terminal, `crewship crew start` — runs the runtime-ready hook
   (`crewstart.SetRuntimeReadyHook`), which writes each staged file to its
   path as UID 1001 with the same fenced script as a direct save, oldest
   first, and removes the staged copy. A file that fails stays staged for
   the next start.
5. A later direct write of the same path removes the older staged copy, so
   the next start cannot put the previous version back. A write and the
   delivery of the same path exclude each other (`stagedupload.LockPath`,
   which covers a path and everything beneath it); a delivery skips a path
   that is being written instead of waiting, so a slow upload never holds up
   a crew's start or a write of another path.

## Who may do what

One decision answers every door that goes through the API (web, CLI):
`authz.Decide(principal, action, place)` in `internal/files/authz`. The API
loads the principal (`internal/api/files_authz.go`: workspace role, crew
membership and crew role, the token's scopes, live grants) and classifies the
item's place; every listed item carries the actions allowed on it (`actions`),
the listed folder its own in `X-Crewship-Folder-Actions`, and the clients
offer exactly those. The server decides again on every request.

### Level

| Person | Level |
|---|---|
| Workspace OWNER, ADMIN | Manager of every crew |
| Crew member | by the higher of workspace role and crew role: MANAGER → Manager, MEMBER → Editor, VIEWER → Viewer |
| Workspace member outside the crew | none, except on an item shared with them (a grant) |
| Grant on the item or a folder above it | the grant's level, if higher |

Two ceilings apply after that: a workspace VIEWER never gets more than
Viewer, and an API token caps the level by its scopes (`*` none;
`workspace:admin` Manager; `crews:write` or `agents:write` Editor; any other
scope Viewer).

### Actions

| Action | Means | Needs |
|---|---|---|
| read | see, open, download, add to a chat, copy out | Viewer |
| write | upload, create a folder, edit | Editor |
| organize | rename, move, move to the trash | Editor |
| restore | restore from the trash | Editor |
| share | grant access to someone outside the crew | Manager |
| purge | delete for good | Manager |

### Places narrow it

| Place | Rule |
|---|---|
| Generated agent configuration | never served (`protected`) |
| Chat attachments | only the chat's audience sees them, anyone else gets 404; never shared, a copy to Crew shared is the way to give them to the crew |
| Run records | read only, for the audience of the run's chat |
| Crew root | read only; its loose files follow the level |
| Trash | read, restore and purge only, for those who could read where the item was |
| A place's own folder (a home, `attachments`, `runs`, `shared`) | keeps its name and position: no organize; purge only by OWNER or ADMIN without a token cap |

A grant opens the item and what is in it, nothing else: not its siblings and
not the names of the folders above it (a grant-only person lists the item
through Shared with me, not by browsing down to it).

## Explorer operations

All under `/api/v1/crews/{crewId}/files`, documented in
`docs/api-reference/crews.mdx`:

- `mkdir`, `move` (with `copy` for a copy), `trash`, `trash` (list),
  `trash/{id}/restore`, `trash/{id}` (purge), `activity`, `grants`,
  `shared-with-me`.
- A move needs organize on the source and write at the target; a copy needs
  read on the source. Run records, a place's own folder and an agent's home
  as a whole do not move; a run record or an attachment may be copied out.
- crewshipd does the file work (`internal/server/routes_files_ops.go`): on
  the host when it may, else in the crew's container as UID 1001 by a fenced
  script that refuses a path climbing out through a link, and an idle crew is
  started for it. A save into an idle crew still waits staged.
- The trash is a folder per tree (`<crewId>/.trash/<id>/`,
  `crews/<crewId>/shared/.trash/<id>/`) that listings leave out; the row in
  `crew_file_trash` remembers where the item was. Nothing deletes from the
  trash by itself yet.

### Versions and retries

- Every listed file has an `etag` (size and modification time). A save or a
  move with `If-Match` answers 412 `version_changed` when the file changed;
  a save with `If-None-Match: *` answers 409 `name_taken` when the name is
  taken. The explorer asks Replace, Keep both or Skip on a 409; the CLI
  refuses unless `--replace` or `--keep-both`.
- Every mutation takes an `Idempotency-Key`. The first answer is kept in
  `crew_file_events`, and a retry with the same key gets it back with
  `Idempotent-Replayed: true` instead of doing the work twice.

### Activity

`crew_file_events` records what people did through the routes (actor, web or
CLI, from, to). Agent writes come from the run journal (`file.written`). The
activity route merges both and shows each event only to those who may read
its item; a removed item is shown to those who could read where it was.

## Clients

- Web, Crews dock: `components/features/crew-files/crew-files.tsx`, places
  on the left (the agent's home, Crew shared, Runs read only, other agents'
  homes, Trash) and a sortable list. Crew and agent pages have no Files tab:
  `?tab=files` opens the dock.
- Web, chat side panel: `components/features/crew-files/crew-files-panel.tsx`,
  one list with three parts (This chat, the agent's files, Crew shared), each
  saying who sees it. In a chat, This
  chat is one folder: what people attached and what the agent made in all the
  chat's runs, merged by path (`GET /agents/{agentId}/chats/{chatId}/files`),
  each file once with its older versions under it. Runs are never listed there.
  Trash opens from the footer, and so do Run records on the agent's Files page. An upload
  shows the target, its audience and a check of each file before it is sent.
- CLI: `crewship files` with `agent:`, `crew:`, `chat:` and `run:`
  addresses (`docs/cli/files.mdx`). `crew files` and `agent files` stay.

## Not delivered yet

- Resumable uploads above the configured file limit, file versions, and the
  per-file (5 GiB) and per-crew (20 GiB) limits.
- An agent principal at the API: agents do not call the file routes, so
  "another agent reads only working outputs" holds for nothing yet (see the
  runtime boundary below).
- Open in WordCraft; GridCraft opens .xlsx and .xlsm as a new Sheet.
- Who is editing a file now.
- An item's `id` is a hash of its crew and path: stable while it stays put,
  new after a move.
- Chat attachments stored as blobs outside the crew tree (variant C1) are
  not in This chat yet; it lists the attachments folder.
- The trash is not emptied by age.

## The runtime boundary

What the API enforces does not bind a process inside the container. Today:

- One container runs every agent of a crew. Agent processes run as UID 1001
  (`provider.ExecConfig.User` `1001:1001`), the sidecar as UID 1002.
- `/output`, `/crew` and `/workspace` are bind-mounted read-write for that
  container, so any agent process can change any file in them with ordinary
  file operations: another agent's home, run records, the shared tree.
- File-system events (fsnotify, `internal/server/file_journal.go`) refresh
  the UI and attribute a write to a run by its path. They do not prove which
  process made a write.

Open, not delivered by the file routes:

- giving each agent only its own slice of `/output` writable, other agents'
  working outputs read-only, and run records a path only the runtime can
  publish to (needs per-agent mounts or containers; UID 1001 is fixed);
- the same for `/crew/shared` and `/workspace`.

Until then, "the runtime alone writes run records" holds for every request
through the file routes and does not hold against an agent process in the
crew's container.
