# Artifact version store

Status: current contract. Experimental and off by default; see
[Availability](#availability).

The artifact version store keeps the confirmed content of an artifact as a
sequence of immutable, numbered versions. Multi-file project artifacts (HTML
projects, Dashboard and Slides content), Design canvases and native Word and
Sheet documents all persist their confirmed content through this one store. A
version is always the complete content of the artifact, never a diff. Live
collaborative state, such as the Design Yjs document, is kept separately and
becomes a version only when it is saved (see
[Design Yjs authority](artifacts-design-yjs.md)).

## Availability

Each content family has its own gate. Projects and Dashboard data are on by
default; the others are off.

| Family | Server gate | Browser build switch |
|---|---|---|
| `artifact_project` (projects, Dashboard, Slides) | workspace flag `artifact_projects`, or `CREWSHIP_ARTIFACT_PROJECTS_ENABLED=true` for every workspace | none |
| `design` | workspace flag `artifacts_design`, or `CREWSHIP_ARTIFACTS_DESIGN_ENABLED=true` | `NEXT_PUBLIC_ARTIFACTS_DESIGN` |
| `wordcraft`, `gridcraft` | instance setting `craft_native.enabled` / `CREWSHIP_CRAFT_NATIVE_ENABLED=true` and a qualified profile | see [Native Craft](craft-native.md) |

Enable a workspace flag with `crewship feature-flag enable artifact_projects`
or `crewship feature-flag enable artifacts_design`. The `NEXT_PUBLIC_*` switches
are off unless set to `true` at build time. Dashboard data has its own workspace
flag, `artifact_dashboard_data`; `artifact_slides` guards only new decks.

When a project or Design family is disabled, its routes answer `404` as if the
artifact did not exist. Native document routes answer `503`.

## Data model

Five tables hold the history of one artifact. All rows are scoped to a
workspace and a Page and are deleted with them.

| Table | Purpose |
|---|---|
| `artifact_version_heads` | One row per artifact: `content_type` (the family), `latest_version` and `shared_version`. |
| `artifact_versions` | One row per version: the manifest, message, actor, creation time and `restored_from`. |
| `artifact_version_blobs` | Source file contents keyed by SHA-256 hash. |
| `artifact_version_files` | The attached files of each version: path, media type, SHA-256 and where the file was copied from. |
| `artifact_file_blobs` | Which attached bytes a Page owns, and their size. The bytes themselves are on disk. |

A manifest lists every file path with its media type and content hash. Files
with identical bytes are stored once per artifact, so an unchanged file costs
nothing in a new version.

A native Craft save goes through `ApplyChanged`: when its base is the head and
the head already holds exactly its files, nothing is written or charged and the
receipt names the head. An earlier version with the same content does not count.

### Attached files

Photos, PDFs and other binaries are attached files. They are not part of the
manifest, whose contents are text. Their bytes are stored once per workspace in
the attachment tree, `attachments/<workspace>/<sha[:2]>/<sha>`, and are never
read from a container after they are attached.

Changing attached files appends a version that keeps the sources, and
publishing sources keeps the attached files: a client that does not know about
them cannot drop them. Removing a file is always explicit. Restore brings back
the files of the restored version. All files of one change are added or none
are. Repeating a change whose response was lost returns the version it made.
A source and an attached file cannot share a path.

The bytes are written, synced and renamed into place before the version that
names them commits, and the attachment sweep cannot run between the two. A file
stays on disk until its Page is deleted. Workspace and instance backups include
it; a missing file is reported like a missing attachment.

The crew and path a file was copied from are for the owner and workspace
administrators only. Erasing a person's data forgets it for the files they
added; the files stay.

The family is fixed by the first publication. A later attempt to write the same
artifact through another family is refused, and the database refuses to change
`content_type` in place.

`shared_version` is `0` until an owner shares a version.

## Durability

Every read and write runs in one database transaction that first checks the
SQLite `synchronous` setting. If it is below `FULL`, the store refuses the
operation rather than accept a version that a power cut could lose. Project
routes then answer `503` and ask the user to keep the draft and contact the
operator. The server opens its database with `FULL` by default.

## Authority

The caller's authority is checked twice inside the same transaction: before the
work starts and again immediately before commit. Both checks must return the
same actor, otherwise the write is refused with `403`. A grant that is removed
while a request is running therefore cannot be used to finish that request.
The actor that is recorded with the version is the human user ID, or
`agent:<agent-id>:<run-id>` for an admitted agent run.

## Publishing and conflicts

Publishing is a compare-and-swap on the latest version. The request names
`base_version`, the latest version the caller read. The store accepts the
publication only when `base_version` equals the current `latest_version`, and
the new version is `latest_version + 1`. Creating an artifact uses
`base_version` `0`.

When another writer published first, the store refuses with a conflict. Project
routes answer:

```json
{"error": "This project changed. Read the current version and compare your changes before publishing again. Your draft has not been discarded.", "code": "artifact_version_conflict"}
```

with status `409`. The server never merges or retries. Clients keep the draft,
read the current version and publish again with the new `base_version`.

An agent run is held to its own starting point as well. Its `base_version` must
equal the version the owner selected when the run was requested, or the last
version this same run published. A version published by someone else in the
meantime is a conflict for the agent too.

## Limits and quota

| Limit | Value | Result when exceeded |
|---|---|---|
| Files per version | 256 | `400` |
| File path | 512 bytes, relative, normalised, no `..`, `\`, `?`, `#` or NUL | `400` |
| Media type | 255 bytes, single line | `400` |
| Version message | 4096 bytes | `400` |
| Total file bytes in one version | 32 MiB | `413` |
| History per artifact | 256 MiB (16 GiB for native Word and Sheet) | `413` |
| Project request body | 36 MiB | `413` |
| Attached files per version | 256 | `413` |
| Attached 3D model (`.glb`) | 1,000,000 triangles and 5,000 separate parts as drawn; textures 4096 px on a side and 48 Mpx together | `422` |
| One attached file | 32 MiB | `413` |
| Attached bytes added in one change | 64 MiB | `413` |
| Attached bytes in one version | 256 MiB | `413` |
| Attached bytes kept per artifact | 1 GiB | `413` |

History usage counts every stored blob once plus the size of every version
record. A warning flag is set from 80% of the history limit.

The history per artifact counts sources and version records. Attached files have
the separate limits above. The list of attached files that every version repeats
counts toward neither, only toward the workspace and instance budget below.

When the history quota is full, project routes answer `413` with code
`artifact_history_quota`. Every existing version is kept; only new versions are
refused. Design routes answer `413` with "Design capacity is full; existing
work is retained", and native document routes with "native history quota
reached; existing versions retained". There is no command that deletes old
versions or raises the limit for one artifact.

### Aggregate workspace and instance storage

Every artifact family also counts against one shared storage budget per
workspace (default 32 GiB) and per instance (default 64 GiB), plus a free-disk
reserve (default 2 GiB beyond one copy of the database). The budget counts
retained bytes of versions and blobs, native proposals, Design canvases,
Dashboard data, documents and their journals, Slides, GridCraft and Mooring
rows. SQLite triggers keep the counters in the same transaction as the write,
so concurrent writers on different Pages cannot overshoot the limit together.

Large uploads reserve their maximum size before the body is read. The
reservation is held until the write commits or the request ends, and expires
after two minutes. A binary workbook upload above 32 MiB has up to 15 minutes
while bytes arrive, with a two-minute idle timeout. A shorter request deadline
still applies. At most eight uploads (four per workspace) may be in flight;
beyond that, routes answer `503` with code `artifact_storage_busy` and
`Retry-After`, without writing anything.

When the aggregate budget is full, routes answer `413` with code
`artifact_storage_quota`. The whole transaction is refused, so no partial
version, blob or proposal is written, every confirmed version is kept, and
reads stay available. Nothing is deleted to make room. A Design live socket
closes with code `4009` and the browser keeps its local changes.

The free-disk reserve is checked inside the same writer transaction, before
the first row is written, by every write that grows stored content: artifact
versions and restores, native proposals, Design, Dashboard data, and the
legacy document (initialize, edit, checkpoint, checkpoint restore, schema
upgrade) and Slides writes, GridCraft workbook writes (checked before the
engine runs and again with the real candidate at commit), and Mooring writes
(legacy JSON document create and commands, collaboration initialize, task
registration and batch commits, WordCraft command create and commits). When
free disk would drop below the reserve, the write is refused with the same
`413` `artifact_storage_quota` response (a live collaboration socket closes
with the shared storage-full code) and writes nothing. GridCraft and Mooring
collaboration probe again after the engine with the rows they really persist;
this includes a terminal rejection from the engine, which is then not recorded:
the client gets the storage refusal and keeps the change as a draft. Reads, exact retries of
confirmed requests, document lease renewal, the Mooring owner lease (acquire,
renew, release) and task cancellation stay available, so an open session keeps
its draft and saves it once space returns.

The per-Page proposal budget (`MaxProposalBytes`) stays separate from human
history: running out of proposal space never blocks a human save and is not
reported as `artifact_storage_quota`. Proposal bytes do count toward the
aggregate budget, because they occupy the same disk.

Read responses carry `quota.storage_level` (`none`, `near` from 80%,
`critical` from 95%, `full`) as an advance warning to every writer who sees a
quota. It contains no byte counts. Workspace owners and admins read the byte
counts with `GET /api/v1/pages/artifacts/storage`
(`crewship page artifact storage`). Members get `403`, because
workspace-wide usage would reveal activity on Pages they cannot read; the
instance's byte counts are never returned, only `instance_level`.

## Retention

The store keeps every version. Nothing expires or is pruned. The instance
retention settings (`crewship admin instance retention`) do not apply to
artifact versions.

The `quota.retention` field in a project read describes what the caller can see:

| Value | Caller |
|---|---|
| `keep-all` | The owner. The response includes usage, limit and the full version list. |
| `latest-version-only` | A user with an explicit Edit grant. The latest version is readable, and the shared one by its number. |
| `shared-version-only` | A reader. Only the shared version is readable and no usage is reported. |

Retention reflects visibility, not deletion: all versions remain stored.

## Restore and share

Restore reads an earlier version and publishes its files as a new version, with
`restored_from` set to the source version and the message
`Restore version <n>`. History is never rewritten. Restore uses the same
`base_version` check as publishing.

Share sets `shared_version` to an existing version. It also requires
`base_version` to equal the latest version, but it does not create a version.
For projects, sharing ends the private audience of the Page and writes an audit
entry. Restore on projects requires the Page owner or an admitted agent run
acting for the owner. Share requires the Page owner; an agent run can never
share.

## Project HTTP routes

All routes require authentication and workspace membership. `{slug}` is the
Page slug, or `@<page-id>`. Mutations require a token with the `pages:write`
scope; reads require `pages:read`.

| Route | Who | Notes |
|---|---|---|
| `GET /api/v1/pages/artifacts/availability` | Members | `{"enabled": true\|false}` for the workspace. With `?agent_id=<id>` (CLI: `crewship page artifact availability --agent <id>`) it adds `can_create`; `false` with `code: "artifact_crew_not_allowed"` when that agent's crew is outside the workspace artifact-creation policy. A send refused for that reason emits a chat `error` event with the same `code` and no run starts. |
| `POST /api/v1/pages/artifacts` | Page creators, admitted agent runs | Creates a private Page and version 1. `201`. A workspace at its Page limit answers `422` with code `pages_limit`. A taken slug answers `409` with code `artifact_slug_taken`. |
| `GET /api/v1/pages/{slug}/artifact` | Owner, editors, readers | Optional `version`. Owners can read any version; editors the latest or the shared version; readers only the shared version. Workspace owners and admins can read all versions through the audited administrative read path. |
| `GET /api/v1/pages/{slug}/artifact/versions` | Same as above | Same response as the read; the version list is complete for the owner and for workspace owners and admins through the audited administrative read path. |
| `POST /api/v1/pages/{slug}/artifact/versions` | Owner, editors, admitted agent runs | Body: `base_version`, `entrypoint`, `files` (`path`, `content`, `media_type`), `message`. |
| `POST /api/v1/pages/{slug}/artifact/restore` | Owner, the owner's agent run | Body: `base_version`, `version`. |
| `POST /api/v1/pages/{slug}/artifact/share` | Owner | Body: `base_version`, `version`; for a private artifact also `confirm` and the `review_token` read with `dry_run`. Returns `shared_version` and a link. |

A Page that does not exist, is not an artifact, or is not visible to the caller
answers `404`. A reader who can see the shared version but tries to write gets
`403`.

The matching CLI commands are `crewship page artifact create`, `publish`,
`get`, `versions`, `restore` and `share`; see the [Page CLI](../cli/page.mdx).

## Native Word and Sheet documents

Native documents store each saved document as one version in the `wordcraft`
or `gridcraft` family, with a 16 GiB default history budget. Writes additionally
require the current edit lease and its generation. Their routes map a conflict
or a changed lease to `409`, a full history to `413` and an invalid document to
`422`. The lease protocol is specified in [Native Craft](craft-native.md).
