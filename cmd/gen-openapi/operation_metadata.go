package main

import "strings"

var dashboardRunOperations = map[string][2]string{
	"GET /api/v1/pages/{slug}/artifact/data-runs":                     {"List Dashboard producer runs", "For each collection declared by code `version` that has a retained run: the newest run, the last attempt and the last success. Readers see the same Dashboards and versions as for a data read; the failure reason is returned to the owner and editors only. Requires the `artifact_projects` and `artifact_dashboard_data` feature flags."},
	"POST /api/v1/pages/{slug}/artifact/data/{collection}/runs":       {"Start a Dashboard producer run", "Record that a producer started refreshing a declared collection. Needs exactly the authority of a data batch for a human caller (owner or a current Edit share; agent runs on the artifact tool path cannot record runs yet) and `base_version` equal to the latest code version. Repeating `idempotency_key` for the same collection and code version returns the same run with 200; a key used by another producer returns 409. The producer is the authenticated principal. The run records the collection's current data generation as `start_generation`. Configurable server defaults (`CREWSHIP_ARTIFACT_DATA_RUNS_*`), not contract: at most 4 running runs per collection (more return 409 `artifact_data_run_busy`), the newest 20 finished runs, the newest success and at most one additional overlapping partial failure are retained, a running run is never pruned, and the key of a finished run stays reserved until 24 hours pass or the run is pruned, whichever comes first. Runs never write data or code versions; batches apply as written."},
	"POST /api/v1/pages/{slug}/artifact/data/{collection}/runs/{run}": {"Finish a Dashboard producer run", "End a running run as `succeeded` or `failed` with the authority of a data batch. Only the producer that started the run can finish it as succeeded (another writer gets 403 `artifact_data_run_forbidden`), using the same code version and naming as `data_generation` the generation returned by its last batch linked with `run_id`; it must still be current, and a success without a data change needs `unchanged` with the start generation, otherwise 409 `artifact_data_run_generation`; a success while another run of the collection is running, or after one failed with changed data during this run, returns 409 `artifact_data_run_overlap` with the blocking runs in `blocking_runs`. Any writer can finish a run as failed on the current code version declaring the collection, including runs started on an earlier version; the finisher is recorded and a failed run whose data changed is `partial`. A run that is never finished stays `running`. Repeating the same outcome returns the stored run; a different outcome returns 409 `artifact_data_run_conflict`. An unknown run, including one of another Page or workspace, returns 404."},
	"POST /api/v1/pages/{slug}/artifact/data/{collection}":            {"Write Dashboard documents", "Atomically upsert up to 50 documents. `base_version` must equal the latest code version and each document's `ifVersion` must equal its stored version (0 for a new document); any mismatch returns 409 and nothing is written. Allowed for the owner, the agent run acting for the owner, and a human with a current Edit share or inherited folder write; a workspace role without a grant does not write. Read and Comment shares get 403 and callers who cannot see the Dashboard get 404. Exceeding a dataset limit returns 413 `artifact_data_quota`. The response carries the collection's data `generation` after the batch, which a producer names when it finishes a run. Set optional `run_id` to bind the batch to an active run of the same producer; an unknown or foreign run returns 404 and a broken generation chain returns 409."},
}

// Operation prose is generated alongside schemas, not patched into the artifact.
// Curated descriptions cover workflows where a path alone misses the intent.
// The fallback deliberately describes HTTP/resource shape without inventing
// lifecycle, permissions, or completion guarantees.
func operationMetadata(rt route) (string, string, bool) {
	key := rt.method + " " + rt.path
	curated := map[string][2]string{
		"POST /api/v1/admin/instance/backups/restore/checks":         {"Check backup restore", "Check a backup restore request without performing the restore."},
		"POST /api/v1/admin/instance/backups/plans/preview-contents": {"Preview backup contents", "Preview the contents selected by a backup plan."},
		"POST /api/v1/oauth/discover":                                {"Discover OAuth endpoints", "Discover OAuth server metadata for the supplied provider."},
		"GET /api/health":                                            {"Get server health", "Check whether the server is responding."},
		"GET /api/v1/users/{id}/avatar":                              {"Get user avatar", "Retrieve the avatar for the selected user."},
		"GET /api/v1/workspaces/{workspaceId}/logo":                  {"Get workspace logo", "Retrieve the uploaded logo of the selected workspace."},
		"POST /api/v1/workspaces/{workspaceId}/logo":                 {"Set workspace logo", "Upload or replace the workspace logo (PNG, JPEG or WebP, at most 2MB)."},
		"DELETE /api/v1/workspaces/{workspaceId}/logo":               {"Remove workspace logo", "Remove the workspace logo; the workspace is drawn with its initials again."},
		"GET /api/v1/agents/{agentId}/avatar":                        {"Get agent avatar", "Retrieve the avatar for the selected agent."},
		"POST /api/v1/agents/{agentId}/chats/{chatId}/shares":        {"Create chat share", "Create a share for the selected agent conversation."},
		"GET /api/v1/agents/{agentId}/chats/{chatId}/shares":         {"List chat shares", "List shares for the selected agent conversation."},

		// Chat v5 answer versions and context.
		"POST /api/v1/agents/{agentId}/chats/{chatId}/answer-again":   {"Answer again", "Replace the last finished answer with a new run on the same question."},
		"POST /api/v1/agents/{agentId}/chats/{chatId}/edit-last":      {"Edit last message", "Replace the caller's last message and its answer, then run the edited message."},
		"GET /api/v1/agents/{agentId}/chats/{chatId}/context-summary": {"Get context summary", "Read the latest summary of older messages composed into the chat's context."},

		"GET /api/v1/agents":                                         {"List agents", "List agents visible to the authenticated caller in the selected workspace."},
		"POST /api/v1/agents":                                        {"Create agent", "Create an agent from the supplied configuration."},
		"POST /api/v1/agents/hire":                                   {"Hire agent", "Hire an agent using the supplied hiring configuration."},
		"GET /api/v1/crews":                                          {"List crews", "List crews visible to the caller in the selected workspace."},
		"GET /api/v1/workspaces/{workspaceId}/pipelines":             {"List routines", "List saved pipeline definitions (routines) in the selected workspace."},
		"POST /api/v1/crews/{crewId}/missions":                       {"Create mission", "Create a mission for the selected crew."},
		"GET /api/v1/runs":                                           {"List runs", "List recorded agent runs visible to the caller; inspect individual runs for status and diagnostics."},
		"POST /api/v1/crews":                                         {"Create crew", "Create a crew in the selected workspace."},
		"POST /api/v1/workspaces/{workspaceId}/pipelines/{slug}/run": {"Start routine run", "Start a routine execution. The response is a run receipt; inspect run status separately to determine completion."},
		"POST /api/v1/conversations/search":                          {"Search conversations", "Search conversation transcripts within the caller's authorized scope. This POST is a read operation."},
		"POST /api/v1/memory/search/hybrid":                          {"Search memory", "Search authorized memory using hybrid retrieval. This POST reads memory and may call the configured embedding provider."},
		"POST /api/v1/automations/preview":                           {"Preview automation matches", "Evaluate an automation matcher against recent journal events without saving a rule or triggering an execution."},

		// Artifacts. The routes live under /pages for compatibility; {slug} is the
		// artifact slug or "@" followed by its page ID. Every operation is off by
		// default; availability reports the gate without requiring it to be on.
		"GET /api/v1/pages/artifacts/availability":                      {"Check Artifacts availability", "Report whether Artifacts are enabled for the selected workspace. Artifact projects are on by default; `enabled` is false when the `artifact_projects` feature flag is off for this workspace (a workspace override, or the instance default turned off by an administrator). CREWSHIP_ARTIFACT_PROJECTS_ENABLED=true turns them on for every workspace on the instance. Pass the optional `agent_id` query parameter to also learn whether that agent may create artifact projects: `can_create` is false with `code` `artifact_crew_not_allowed` when its crew is outside the workspace artifact-creation policy."},
		"GET /api/v1/pages/artifacts/storage":                           {"Get artifact storage usage", "Report this workspace's aggregate artifact storage (used, in-flight reserved and limit bytes, plus warning levels). Workspace owners and admins only; members get 403 because workspace-wide usage reveals activity on Pages they cannot read. History is never deleted automatically; when full, writes are refused with 413 artifact_storage_quota and existing data is kept."},
		"POST /api/v1/pages/artifacts":                                  {"Create artifact", "Create an artifact and publish its first immutable version from `entrypoint`, `files` and an optional `message`. Requires a workspace OWNER, ADMIN or MANAGER (or the page-create capability) with a `pages:write` credential. A slug that is already used returns 409 `artifact_slug_taken`. Requires the `artifact_projects` feature flag or its instance bypass."},
		"GET /api/v1/pages/{slug}/artifact":                             {"Get artifact", "Read one consistent artifact snapshot: the selected version's files, latest and shared version numbers, history quota, comments and the caller's capabilities. The owner reads any version (optional `version` query) and the full history; an editor reads the latest version, or the shared one when `version` names it; other readers see only the shared version. An artifact the caller may not see returns 404."},
		"GET /api/v1/pages/{slug}/artifact/versions":                    {"List artifact versions", "Return the same authorized snapshot as Get artifact. Only the owner receives the complete version history; other callers receive the single version they may read."},
		"POST /api/v1/pages/{slug}/artifact/versions":                   {"Publish artifact version", "Publish a new immutable version. `base_version` must equal the current latest version (compare-and-swap); otherwise the request fails with 409 `artifact_version_conflict` and nothing is written. Allowed for the owner and for users with an Edit grant. A version above 32 MiB or a history above 256 MiB returns 413 `artifact_history_quota`; existing versions are kept."},
		"GET /api/v1/pages/{slug}/artifact/files":                       {"List artifact files", "List the photos, PDFs and other files attached to the version the caller may read. The owner reads any version, an editor the latest or the shared one and other readers, Guests included, only the shared one. `since` adds the difference from an older version (owner and workspace administrators). Where a file was copied from is returned to the owner and administrators only. Works while the crew is stopped."},
		"GET /api/v1/pages/{slug}/artifact/files/{sha256}":              {"Read artifact file", "Return the bytes of one attached file. The digest must be in the file list of a version the caller may read; any other digest returns 404. A listed file that the server's storage no longer holds, for example after a restore from an incomplete backup, returns 404 with code `artifact_file_missing`. Access is checked on every request. Supports ranges and `If-None-Match`. PNG, JPEG, GIF, WebP and PDF are served inline, everything else as a download."},
		"POST /api/v1/pages/{slug}/artifact/files":                      {"Change artifact files", "Copy files from a crew into the artifact, remove attached files, or both, as one new version. All changes land or none do, and the sources stay as they are. Needs write access to the artifact and, separately, read access to every source file; an agent run may use only its own output folder and its crew's shared folder, and the person it runs for must be able to read the file too. Limits are 32 MiB per file, 64 MiB per request, 256 files and 256 MiB per version and 1 GiB per artifact; 413 `artifact_files_limit` names the limit. A file only a running container can read returns 409 `source_unavailable`, or 409 `source_crew_outdated` when the crew must be restarted first; a file that no longer matches `sha256` 409 `source_changed`. Repeating a request whose response was lost returns the version it made with `replayed`."},
		"POST /api/v1/pages/{slug}/artifact/restore":                    {"Restore artifact version", "Publish a copy of an earlier `version` as the new latest version. History is never rewritten. `base_version` must equal the current latest version, otherwise 409 `artifact_version_conflict`. Owner only, or the agent run acting for the owner."},
		"POST /api/v1/pages/{slug}/artifact/share":                      {"Share artifact version", "Pin `version` as the shared version that workspace readers see and record an audit entry. `base_version` must equal the current latest version, otherwise 409 `artifact_version_conflict`. Owner only; an Edit grant or an agent run cannot change the shared version."},
		"GET /api/v1/pages/{slug}/artifact/library":                     {"Get library publication", "Report the Library's published version and whether the caller may publish. Any reader of the Library. `published_version` is 0 while nothing is published."},
		"POST /api/v1/pages/{slug}/artifact/library/publish":            {"Publish library version", "Point the Library's publication at a retained `version` that carries `design-system.json` (a JSON object of at most 32 KiB) and record an audit entry. Owner only: an Edit grant, a workspace owner or admin and an agent run get 403. Edits and restores never move the publication or change any pinned project."},
		"GET /api/v1/pages/{slug}/artifact/library-pin":                 {"Get pinned library copy", "Return the project's self-contained copy of a Library's design-system.json. Requires read access to this project only; the Library is not read, so the copy keeps working after the Library changes or the caller's access to it ends. The response lists the dependency files without their bytes; a damaged design-system.json copy is never served: 409 `artifact_library_pin_corrupt`. Font bytes, and their SHA-256 check, are served by `/library-pin/files`."},
		"PUT /api/v1/pages/{slug}/artifact/library-pin":                 {"Pin or update library copy", "Copy the Library's published design-system.json, its fonts that carry a redistributable licence (within 1 MiB each, and 4 MiB per pin including the licence files) and those licence files into this project. Requires Edit on the project (not an agent run) and the caller's own read access to the published version; the workspace admin read path does not count. `version`, `if_pinned_library` and `if_pinned_version` must match the published version and the current pin, otherwise 409 `artifact_version_conflict`; an `if_pinned_library` slug that no longer resolves is the same 409 (pass `@<library_page_id>`). Every reader of the project can read the copy, which survives unsharing the Library. Pinning the version already pinned returns `changed: false`. An absent, unpublished or unreadable Library returns the same 404."},
		"GET /api/v1/pages/{slug}/artifact/library-pin/update":          {"Review library update", "Compare the pin with the Library's published version and list the token paths an update adds, removes and changes, the dependency files (fonts and licences) it adds, removes and changes, and the fonts it would leave behind for their licence or size. A pin made before dependencies travelled, at the published version, reports `dependencies_missing` with `update_available`; applying the same version copies them. When the caller can no longer read the Library, `library_available` is false and nothing else about it is reported. A damaged stored design-system.json copy returns 409 `artifact_library_pin_corrupt`."},
		"GET /api/v1/pages/{slug}/artifact/library-pin/files":           {"Get pinned library files", "Return the fonts and licence files the pin carries, bytes in base64, so the project renders from the copy. Requires read access to this project only; the Library is not read. A font without a redistributable licence, or over 1 MiB (4 MiB per pin), is listed with status `licence` or `too_large` and no bytes. A file whose SHA-256 no longer matches is never served: 409 `artifact_library_pin_corrupt`."},
		"GET /api/v1/pages/{slug}/artifact/comments":                    {"List artifact comments", "Return the same authorized snapshot as Get artifact. The owner receives comments on every version; other callers receive only the comments on the version they may read."},
		"POST /api/v1/pages/{slug}/artifact/comments":                   {"Comment on artifact", "Anchor a comment to an element (`path`, `selector`, `quote`) of the version the caller currently sees. A stale version returns 409 `artifact_version_conflict`; an anchor that no longer matches returns 409 `artifact_anchor_mismatch`. Set `send_to_agent` to queue the comment for the artifact's agent."},
		"POST /api/v1/pages/{slug}/artifact/comments/{commentId}/reply": {"Reply to artifact comment", "Record a reply to a comment against a later `version`, or against the same version with `needs_clarification`. Owner only, or the agent run acting for the owner."},
		"GET /api/v1/pages/{slug}/artifact/data":                        {"List Dashboard collections", "List the data collections declared by `dashboard.json` in code `version`, with their document counts and sizes. A declared collection that has never been written to is not listed. The owner may pass any version, an editor the latest or the shared version and other readers only the shared version. Requires the `artifact_projects` and `artifact_dashboard_data` feature flags."},
		"GET /api/v1/pages/{slug}/artifact/data/{collection}":           {"Read Dashboard collection", "Read every document of one collection declared by code `version`. Data is shared by all versions of the artifact; the version only selects which collections are visible. Requires the `artifact_projects` and `artifact_dashboard_data` feature flags."},
		"GET /api/v1/pages/{slug}/artifact/slides":                      {"Read artifact Slides", "Return the Slides projection (deck and comment anchors) of an artifact whose code version contains `deck.json` and one file per slide. The `version` query is required: the owner may choose any version, an editor the latest or the shared version and other readers only the shared version. Unsupported content returns 422. Requires the `artifact_projects` and `artifact_slides` feature flags."},
		"GET /api/v1/pages/{slug}/artifact/export.pdf":                  {"Export artifact Slides as PDF", "Render the Slides projection of code `version` to PDF. Access rules match Read artifact Slides. Text that does not fit its frame returns 422 `artifact_slides_overflow`; an export over the size limit returns 413. Requires the `artifact_projects` and `artifact_slides` feature flags."},
		"GET /api/v1/workspaces/{workspaceId}/artifact-creation-policy": {"Get artifact creation policy", "Read the workspace ceiling for agent-created artifacts: whether it is enabled, which crews may create artifacts and the policy `version`. Workspace OWNER or ADMIN only."},
		"PUT /api/v1/workspaces/{workspaceId}/artifact-creation-policy": {"Update artifact creation policy", "Replace the agent artifact-creation ceiling. `base_version` must equal the current policy version, otherwise 409 `stale_policy`. Every crew must be an active crew of this workspace. Workspace OWNER or ADMIN only; the change is audited."},

		// Design canvases share the Artifacts version history but have their own
		// workspace flag (`artifacts_design`, or CREWSHIP_ARTIFACTS_DESIGN_ENABLED).
		"POST /api/v1/pages/design":                   {"Create Design", "Create a Design canvas and its first version. Requires a workspace OWNER, ADMIN or MANAGER (or the page-create capability) with a `pages:write` credential; agent runs cannot create one. Requires the `artifacts_design` feature flag."},
		"GET /api/v1/pages/{slug}/design":             {"Get Design", "Read the canvas or a retained checkpoint selected with `version`. Current Edit permission plus a browser session, or a CLI credential carrying both pages:read and pages:write (or pages:*, *, or an unscoped full-role token) plus Edit permission, permits latest and retained reads. Separately authorized workspace OWNER/ADMIN readers can also read latest/history; foreign administrator access is audited and read scope never grants write authority. Shared-only callers, including ordinary Read/Comment grantees and non-admin Page owners/Edit grantees narrowed to pages:read, receive only the shared pin, or 404 before a pin exists. Requires the `artifacts_design` feature flag."},
		"GET /api/v1/pages/{slug}/design/versions":    {"List Design versions", "List Design versions. Current Edit permission plus a browser session, or both CLI pages:read and pages:write scopes (or pages:*, *, or an unscoped full-role token) plus Edit permission, permits full history. Separately authorized workspace OWNER/ADMIN readers also receive full history, including with pages:read; foreign administrator access is audited and read scope never grants write authority. Shared-only callers, including ordinary Read/Comment grantees and non-admin Page owners/Edit grantees narrowed to pages:read, receive only the shared version, or 404 before a pin exists."},
		"GET /api/v1/pages/{slug}/document/export":    {"Export Docs as Markdown or Word", "Download the current confirmed Page content (excluding Canvas-only items/layout, unsent edits and selected History revisions) as one UTF-8 Markdown file or, with format=docx, one Word (.docx) package. Access is decided exactly as for Get document state: the engine reads the state with the caller's own credentials, private output follows current custodian and authorized audited workspace OWNER/ADMIN read access; unauthorized or unavailable documents return the same 404, and restricted members are denied. Mention names use current reader-scoped access; a concurrent document edit or restore returns 409 and requires a fresh export. Content the chosen format cannot express (Markdown: a code block inside a table; Word: lists nested deeper than nine levels) returns 422 with the reason instead of a lossy file."},
		"GET /api/v1/pages/{slug}/design/export":      {"Export Design as HTML", "Download one immutable Design version as a self-contained HTML file (inline CSS, embedded data: images, no script, no network) with prototype links as in-page anchors. Access is decided exactly as for Get Design: Edit authority (browser session, or CLI pages:read plus pages:write) and workspace OWNER/ADMIN readers may export any retained version (default: latest; foreign administrator access is audited with operation `export`), shared-only callers only the shared pin, or 404 before a pin exists. An export over 8 MiB returns 413 `design_export_limit`. Requires the `artifacts_design` feature flag."},
		"GET /api/v1/pages/{slug}/design/ws":          {"Open Design collaboration socket", "Upgrade to standard Yjs sync and awareness frames. Current Edit permission plus a browser session, or both CLI pages:read and pages:write scopes (or pages:*, *, or an unscoped full-role token) plus Edit permission, permits live document reads. Separately authorized workspace OWNER/ADMIN readers also receive live updates; foreign administrator access is audited and read-scoped credentials cannot write. Shared-only callers, including ordinary Read/Comment grantees and non-admin Page owners/Edit grantees narrowed to pages:read, receive the shared snapshot and presence when a pin exists, without live document updates. Before a pin exists, upgrade/presence can succeed but initial shared-state sync closes1008 Design permissions changed. CLI watch sends that sync; --count may finish on presence frames before observing the close. Changing the pin does not push replacement document state to already-open shared-only sockets; read again or reopen. Live edits do not publish a version."},
		"POST /api/v1/pages/{slug}/design/operations": {"Apply Design operations", "Apply up to 500 typed operations (upsert, delete, reorder) to the live canvas and publish the result as a new version in one transaction. A concurrent change returns 409. Requires edit rights."},
		"POST /api/v1/pages/{slug}/design/snapshots":  {"Create Design checkpoint", "Publish the current live canvas as a new immutable version. Requires edit rights."},
		"POST /api/v1/pages/{slug}/design/restore":    {"Restore Design version", "Replace the live canvas with an earlier `version` and publish it as a new version. Requires edit rights."},
		"GET /api/v1/pages/{slug}/design/comments":    {"List Design comments", "List Design comments permitted by current authority. Current Edit permission plus a browser session, or both CLI pages:read and pages:write scopes (or pages:*, *, or an unscoped full-role token) plus Edit permission or separately authorized workspace OWNER/ADMIN reads include comments across versions; foreign administrator access is audited, including with pages:read credentials. Shared-only callers, including non-admin Page owners and Edit grantees narrowed to pages:read, receive only shared-version comments (an empty list before a shared pin). A read-scoped credential grants no write authority."},
		"POST /api/v1/pages/{slug}/design/comments":   {"Comment on Design", "Anchor a comment to a node (`selector`) of an immutable Design `version`. Requires edit rights or a Comment grant."},
		"POST /api/v1/pages/{slug}/design/share":      {"Share Design version", "Pin `version` as the shared version that read-only callers see. Owner only; an Edit grant does not allow sharing."},
		"POST /api/v1/pages/{slug}/design/agent":      {"Connect Design agent", "Link the Design to one of the owner's private agent chats (`chat_id`) so the owner can send it work. Owner only; this grants the agent no access by itself."},

		// Craft agent tasks need the instance switches CREWSHIP_CRAFT_NATIVE_ENABLED
		// and CREWSHIP_CRAFT_NATIVE_AGENTS_ENABLED; otherwise they answer 503.
		"POST /api/v1/pages/{slug}/craft/tasks":                                             {"Start Craft agent task", "Ask an agent to edit the whole Craft document on behalf of the calling human. The body is exactly `chat_id`, `message_id` and `whole_document: true`. Returns 202 with a `work_id` in state `queued`; poll Get Craft agent task for progress. Answers 503 unless native Craft and Craft agents are enabled on the instance."},
		"GET /api/v1/pages/{slug}/craft/agent-access":                                       {"Check Craft agent access", "Say whether an agent may change this Sheet if the calling human attaches it to the next message of their own private chat, and the reason when not. Advice for a user interface, never a permission: every agent call checks everything again. A document the caller may not read answers 403 like one that does not exist."},
		"GET /api/v1/chats/{chatId}/artifact-refs":                                          {"List chat artifact references", "List the artifacts the person attached to messages of this chat, oldest first, each only while the caller may see that page; a hidden one is neither listed nor counted. A chat the caller may not read answers 404 like one that does not exist. Metadata only, never content."},
		"GET /api/v1/agents/{agentId}/chats/{chatId}/craft-confirmations/{confirmationId}":  {"Get Craft agent confirmation", "Read one question an agent's Craft tool call put to the person: run this exact change (tool, parameters, base version) that alters a document's original content. Only the person whose message started the run sees it; anyone else gets 404. state is pending, confirmed, declined, used or expired."},
		"POST /api/v1/agents/{agentId}/chats/{chatId}/craft-confirmations/{confirmationId}": {"Answer Craft agent confirmation", "Confirm or cancel one agent change that alters a document's original content. Only the person whose message started the run may answer, within ten minutes. A confirmation lets the agent run exactly that call once; repeating the same answer changes nothing, the other answer is 409."},
		"GET /api/v1/pages/{slug}/preview":                                                  {"Get page preview", "Read the small prepared preview a card draws: for a Sheet, up to 12 rows and 6 columns of its first visible worksheet as text, with the saved values of formulas. The page is checked on every request and the server picks the version: the latest for a caller who may read it, otherwise the shared one. Every refusal is the same 404. The workspace administrator's right to read other people's content is not used, so nothing is audited. state is pending until the preview is prepared (ask again after retry_after_ms), unsupported when this kind has none, failed for an unreadable file."},
		"POST /api/v1/pages/{slug}/craft/presence":                                          {"Send Craft presence heartbeat", "Say that this tab has a native Word or Sheet open, and get who else has it open, who holds the edit lease now (a person or an agent) and which version is current. Every heartbeat is authorized like a read at that moment and kept in memory only. Without read access it answers 404 and removes the caller. `version` is present only for a caller who may read the latest version."},
		"POST /api/v1/pages/{slug}/craft/document/share":                                    {"Share Craft document version", "Pin an existing version of a native Word or Sheet document as the shared version that Read and Comment callers see, and record an audit entry in the same transaction. Page owner only: an Edit grant, a folder ACL or a workspace role answers 403, and the lease reports the same answer as `can_share`. The caller must hold the current lease. A Sheet version whose formula results are not known answers 409 with calculating, not_calculated, restore_first or share_unconfirmed."},
		"GET /api/v1/pages/{slug}/craft/document/calculation":                               {"Get Sheet calculation state", "Say whether the formula results in the current file of a workbook Sheet can be used. A Sheet whose results are missing is calculated before it can be edited. A file nobody checked yet answers unchecked and this read has it checked. While one is pending or could not finish, changes by people and all access by agents are refused with 409 (calculating or not_calculated). A Sheet with formulas Crewship cannot calculate can be read by agents, but not changed by them."},
		"POST /api/v1/pages/{slug}/craft/document/calculation":                              {"Decide about a Sheet that is not calculated", "Answer for a Sheet that could not be calculated. retry calculates it again after a failure. A digitally signed workbook is not calculated by itself; calculate_signed does it and saves a new version whose signature is no longer valid, while the signed file stays in its own version. When Crewship cannot calculate some formulas, edit_anyway lets this person edit it in this editor until another formula has no result (when a function is unknown, a version whose formulas show #NAME? is saved first and the state is pending until then), and share_anyway lets the page owner share exactly this version. These decisions are recorded in the audit log, a retry is not. Needs Edit rights and the version the state was read for; 403 when share_anyway does not come from the owner, 409 conflict when the Sheet or its state changed."},
		"POST /api/v1/pages/{slug}/craft/document/undo":                                     {"Undo Craft agent change", "Undo one agent change of a workbook Sheet as the person's new version. The caller holds the edit lease (X-Craft-Session, X-Craft-Generation). Cells that still hold what the agent wrote get their old values back, formulas included; cells changed since are kept and counted in skipped. 201 for the new version, 200 for a repeat of the same operation_id (the same version) or when no cell was left to put back. 404 not_found for an unknown operation, 409 not_undoable when the server did not keep what the change replaced, 409 moved when the Sheet moved on meanwhile."},
		"GET /api/v1/pages/{slug}/craft/document/operations":                                {"List Craft document operations", "List the versions of a workbook Sheet after a base version up to the head, with the resolved operations of each version an agent change saved, so an editor holding unsaved work replays them over its own state and saves over the head. replayable is false when any version in between has no operations (a person's save of the whole file, a restore). Requires the private `X-Craft-Session` admission and the same read rule as List Craft document versions; operations carry cell content and are never logged. 400 for a from that is not a version, 413 too_many beyond 50 versions (reload), 404 for a Sheet not kept as its workbook file."},
		"GET /api/v1/pages/{slug}/craft/document/versions":                                  {"List Craft document versions", "List the saved versions of a native Word or Sheet document, newest first, with time, author (person or agent) and the current version marked. Requires the private `X-Craft-Session` admission and current Edit rights or the workspace OWNER/ADMIN read rule, exactly like Read Craft document; Read and Comment grantees get 403 and only the lease holder may restore through Restore Craft document. Answers 404 to permitted callers while the `craft_version_history` workspace feature flag is off."},
		"GET /api/v1/pages/{slug}/craft/document/versions/{version}":                        {"Read Craft document version", "Read the complete bytes of one saved version of a native Word or Sheet document, with its time, author and whether it is the current version, read-only. Same private `X-Craft-Session` admission, Edit-or-administrator authority and workspace OWNER/ADMIN read audit as Read Craft document; Read and Comment grantees are refused for every version. Never acquires the lease, writes or changes the shared version; restoring stays Restore Craft document. Answers 404 to permitted callers while the `craft_version_history` workspace feature flag is off or when the version does not exist."},
		"GET /api/v1/pages/{slug}/craft/document/export.xlsx":                               {"Export Sheet as xlsx", "Download a native Sheet as one Excel workbook (.xlsx) written by the Sheet engine: the confirmed head, or with `version` a saved version. Same private `X-Craft-Session` admission, Edit-or-administrator authority and workspace OWNER/ADMIN read audit as Read Craft document; whoever that read refuses gets the same answer and nothing is converted. Each export is audited as `artifact.sheet_exported` with the version, size and digest prefix, never cell values. The file is named after the Page (Content-Disposition) and X-Craft-Version names the exported version. A Word document answers 422, a workbook over the export limit 413, a busy server 503 with Retry-After."},
		"GET /api/v1/pages/{slug}/craft/tasks/{workID}":                                     {"Get Craft agent task", "Read the state, recorded tool events and last committed save receipt of a Craft agent task. Only the human who started the task can read it; document content is never included."},
		"POST /api/v1/pages/{slug}/craft/tasks/cancel":                                      {"Stop Craft agent task", "Stop the agent that currently holds the Craft lease for this document, revoke its grant and request cancellation of its run. The body must be an empty object. Only the human who started the task may stop it. Returns 200 when the run stopped, or 202 while the stop is still pending."},
	}
	read := rt.method == "GET" || rt.method == "HEAD" || rt.method == "OPTIONS"
	// Explicit audit: ConversationHandler.Search, MemoryHybridSearchHandler.Search,
	// AutomationHandler.PreviewMatch, OAuthHandler.Discover and the instance backup
	// PreviewContents/RestoreChecks handlers. CheckBundle is NOT read-only: it
	// updates the catalog proof. Never infer safety from names such as preview.
	switch key {
	case "POST /api/v1/oauth/discover", "POST /api/v1/admin/instance/backups/restore/checks", "POST /api/v1/admin/instance/backups/plans/preview-contents", "POST /api/v1/conversations/search", "POST /api/v1/memory/search/hybrid", "POST /api/v1/automations/preview":
		read = true
	}
	if v, ok := curated[key]; ok {
		return v[0], v[1], read
	}
	if v, ok := dashboardRunOperations[key]; ok {
		return v[0], v[1], read
	}
	parts := strings.Split(strings.Trim(rt.path, "/"), "/")
	if len(parts) > 0 && parts[0] == "api" {
		parts = parts[1:]
	}
	if len(parts) > 0 && parts[0] == "v1" {
		parts = parts[1:]
	}
	words := []string{}
	for i, part := range parts {
		if part != "" && !strings.HasPrefix(part, "{") {
			if i+1 < len(parts) && strings.HasPrefix(parts[i+1], "{") {
				part = metadataSingular(part)
			}
			words = append(words, strings.NewReplacer("-", " ", "_", " ", ":", " ").Replace(part))
		}
	}
	resource := strings.Join(words, " ")
	if resource == "" {
		resource = "API resource"
	}
	last := ""
	if len(parts) > 0 {
		last = parts[len(parts)-1]
	}
	// A final identifier selects one resource. Singleton subresources such
	// as avatar, health and status also use Get, even after an identifier.
	action := "Get"
	switch rt.method {
	case "GET":
		if metadataCollection(last) {
			action = "List"
		}
	case "HEAD":
		action = "Inspect"
	case "OPTIONS":
		action = "Get supported methods for"
	case "DELETE":
		action = "Delete"
	case "PATCH", "PUT":
		action = "Update"
	case "POST":
		if verb, ok := metadataAction(last); ok {
			action = verb
			if len(words) > 1 {
				resource = strings.Join(words[:len(words)-1], " ")
			} else {
				resource = "API resource"
			}
		} else if metadataCollection(last) {
			action = "Create"
		} else {
			// A POST is not necessarily a create. Unknown singleton/action
			// routes get a neutral label, not invented business semantics.
			action = "Submit"
		}
	}
	summary := strings.Join(strings.Fields(action+" "+resource), " ")
	// Fallback prose deliberately contains only the public operation and
	// route. Never publish arbitrary Go comments or implementation names.
	return summary, summary + " (" + rt.method + " " + openAPIPath(rt.path) + ").", read
}

func metadataCollection(segment string) bool {
	if segment == "people" {
		return true
	}
	if strings.ContainsAny(segment, "{}") {
		return false
	}
	switch segment {
	case "status", "aux-status", "container-status", "crews-status", "image-status", "setup-status", "access", "metrics", "mission-metrics", "stats", "settings", "preferences", "notification-prefs", "capabilities", "progress":
		return false
	}
	return strings.HasSuffix(segment, "s")
}

func metadataAction(segment string) (string, bool) {
	verbs := map[string]string{
		"test_run": "Test", "step_run": "Run step for", "run_batch": "Run batch for", "run": "Run", "start": "Start", "stop": "Stop", "restart": "Restart", "resume": "Resume", "cancel": "Cancel",
		"search": "Search", "preview": "Preview", "preview-contents": "Preview contents of", "discover": "Discover",
		"approve": "Approve", "reject": "Reject", "resolve": "Resolve", "complete": "Complete", "review": "Review",
		"enable": "Enable", "disable": "Disable", "activate": "Activate", "reactivate": "Reactivate", "suspend": "Suspend",
		"publish": "Publish", "unpublish": "Unpublish", "upload": "Upload", "import": "Import", "export": "Export",
		"clone": "Clone", "fork": "Fork", "restore": "Restore", "rollback": "Roll back", "rebuild": "Rebuild",
		"refresh": "Refresh", "sync": "Synchronize", "rotate": "Rotate", "revoke": "Revoke", "revoke-all": "Revoke all",
		"connect": "Connect", "auto-connect": "Automatically connect", "bind": "Bind", "install": "Install", "deploy": "Deploy",
		"check": "Check", "verify": "Verify", "test": "Test", "self-test": "Test", "probe": "Probe", "dry_run": "Preview execution of",
		"apply": "Apply", "save": "Save", "reset": "Reset", "generate": "Generate", "fetch": "Fetch", "read": "Read",
		"ask": "Ask", "hire": "Hire", "rehire": "Rehire", "pin": "Pin", "unpin": "Unpin", "mute": "Mute", "unlock": "Unlock",
		"prune-crew-runtimes": "Prune crew runtimes for", "prune-legacy-resources": "Prune legacy resources for", "reap-orphan-containers": "Reap orphan containers for",
		"container-start": "Start container for", "container-stop": "Stop container for", "restart-agents": "Restart agents for",
	}
	verb, ok := verbs[segment]
	return verb, ok
}

// Singularize resource names only when the next path segment selects one item.
func metadataSingular(resource string) string {
	switch resource {
	case "people":
		return "person"
	case "status", "access", "metrics", "settings", "news":
		return resource
	case "statuses":
		return "status"
	case "addresses":
		return "address"
	}
	if strings.HasSuffix(resource, "ies") {
		return strings.TrimSuffix(resource, "ies") + "y"
	}
	if strings.HasSuffix(resource, "s") && !strings.HasSuffix(resource, "ss") {
		return strings.TrimSuffix(resource, "s")
	}
	return resource
}
