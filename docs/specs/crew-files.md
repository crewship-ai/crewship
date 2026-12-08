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

## Who writes what

| Place | People and scripts (file routes) | The runtime |
|---|---|---|
| Agent home, Crew shared | write, subject to the caller's role | the agent writes as UID 1001 |
| Chat attachments | the chat's audience (`internal/api/chat_attachment_paths.go`) | — |
| Run records | read only, never written or deleted | the run writes them |
| Generated agent configuration (eight files, `protectedAgentConfigRelPaths`) | never read, never written | the orchestrator writes them |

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
