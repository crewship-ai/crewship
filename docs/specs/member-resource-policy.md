# Member resource policy: API and CLI

This is an administration surface for the authority introduced in #2717, not
activation of restricted model execution. An operator can explicitly restrict a
member and edit individual agent, project and routine operations. Unintegrated routes remain
denied; the policy does not bypass roles, token scopes or conversation audience.

Only a **current trusted OWNER/ADMIN** of the target workspace may read or replace
these policies. Scoped CLI tokens additionally require `workspace:admin` (or its
wildcard). Restricted administrators cannot administer policy. OWNER/ADMIN members
cannot be changed to restricted mode, and an account restricted anywhere cannot acquire OWNER/ADMIN in another workspace. An append-only database migration enforces both directions on membership insertion and role, identity or access-mode updates; handler checks return friendly conflicts. The current global
restricted-user boundary also applies to users with mixed trusted/restricted
memberships: adding a restricted membership closes unintegrated routes across
their session, including administration of another workspace.

Routes:

- `GET /api/v1/workspaces/{workspaceId}/members/{memberId}/access`
- `PUT /api/v1/workspaces/{workspaceId}/members/{memberId}/access`
- `GET /api/v1/workspaces/{workspaceId}/members/{memberId}/access/effective`

The path uses the membership row ID. CLI commands accept either that ID or the
user ID and resolve it through the workspace roster:

```sh
crewship --workspace WORKSPACE --format json workspace member access get MEMBER > policy.json
# Edit only mode and rights, retaining membership_id and revision.
crewship --workspace WORKSPACE --format json workspace member access set MEMBER --file policy.json
# --file - reads the complete replacement from stdin.
crewship --workspace WORKSPACE --format json workspace member access explain MEMBER
```

The replacement body is the same shape as the GET response:

```json
{
  "membership_id": "MEMBERSHIP_ROW_ID",
  "mode": "restricted",
  "revision": 1,
  "rights": [
    {"kind": "agent", "id": "AGENT_ID", "operation": "chat"}
  ]
}
```

`rights: []` explicitly revokes all resource grants in restricted mode. Omitted
or null rights are rejected, as are unknown body fields. `trusted` restores ordinary workspace access and also accepts explicit crew
`manage` shares for trusted MEMBER/MANAGER recipients. Other trusted resource
rights are rejected. It is not a narrower client setting. The actor always comes from authentication, not JSON.

Every accepted replacement advances the membership revision. Treat it as an
opaque version: grant/role triggers can advance it by more than one. A stale revision
returns 409 and the CLI neither refreshes it silently nor retries the update.
Removing/re-adding a member changes its membership ID; an old policy must not be
reused for the new membership. Membership, grants and administration authority
are checked transactionally by `access.Store`; old attempts do not regain rights
when the same grants are later restored.

## Model decision (2026-10-14, #3067)

Restricted access is presented as **Guest**, an access mode rather than a new
workspace role. One restricted membership places the entire account behind the
restricted route ceiling. Existing trusted memberships retain their defaults.
The resource policy is the same versioned `access_grants` model for agents,
projects and routines; the backend checks it on every integrated operation.
Changing a Guest's role to ADMIN/OWNER requires explicitly restoring trusted
access first. A role change cannot silently remove or bypass the restriction.

| Original PRD choice | Decision | Reason |
| --- | --- | --- |
| New GUEST workspace role | Changed: restricted access mode, Guest in UI, account-wide | The current global route fence has no mixed-mode bypass. Keeping one account ceiling avoids granting trusted routes through another workspace while per-resource integration is incomplete. Separate workspace-scoped guest accounts remain a future migration. |
| New resource_grants registry | Changed: extend versioned access_grants | Reuse the shipped membership revision, resource foreign keys and execution revocation fences rather than introduce two authorities. Pages moves last as originally planned. |
| Per-object sharing and meaningful type levels | Kept as target; agent operations, routine Run, definition View, explicit regular Results and project read/contribute supported | Full ordered View/Run/Edit, private-queue result audiences and crew/credential subjects need separate enforcement and UI work. Routine/project Share dialogs reuse the versioned member policy. |
| Pages model migration | Deferred, as in original phases | Preserve current Pages ACL, issuer checks and data during the first routine/project slice. |

Guest invitation acceptance, restricted provisioning and direct member policy
replacement refuse accounts that are OWNER or ADMIN anywhere, including
unclaimed accounts. Consent cannot override
this protection. A matching stale Guest invitation returns typed 409 and rolls
back signup or membership changes.

PRD Q2: an explicit administrator-issued routine grant authorizes invocation;
there is no second per-run administrator confirmation in this slice. Agent/provider
authority, inputs and budgets remain checked at invocation. Q3: no default grant
expiry is introduced; invitation proofs still expire after seven days, while
grant expiry is deferred pending its execution/revocation contract. Q4: Guest
members count under the existing member licensing limits; no billing exception
is introduced.

Unattended schedule, webhook, wake, nested-call and automation-rule runs require
the human author to remain active and a trusted member of the routine's own
workspace. Guest membership elsewhere does not revoke that workspace's unattended
routines. Agent/crew-authored routines retain their existing execution policy.

Settings › Members edits this policy and offers a server-derived explanation
of the **saved** policy. `access/effective` is administration-only, returns the
membership revision, account restriction scope and per-grant state/reason, and
never includes the member's private conversation or run contents. An execution
grant can be conditional or unavailable: provider/profile dependencies, inputs,
budgets and installed runtime still matter. Unshared resources remain denied.

Members can inspect the same explanation for themselves with
`GET /api/v1/workspaces/{workspaceId}/access/me` or
`crewship workspace access me`. The target identity comes only from authentication;
query parameters cannot select another member. This route requires current local
membership and a live account, is allowlisted for Guests, and fences the response
against membership revision changes. Guest Settings includes **Your access** with
current decisions and execution prerequisites. This explains saved grants rather
than enumerating unshared resources. Trusted members receive their role-based
explanation; the endpoint does not grant new authority.

Resource grants recheck their issuer at use time. The issuer must remain an
active, trusted OWNER/ADMIN in the resource's workspace and must not have an
account-wide Guest ceiling. This applies to discovery, Issues projections,
project inputs, chat audiences, private preflight, routine catalogs, admission,
recovery and dispatch. Stored grants remain visible in the saved policy but are
inert while the issuer lacks authority. This retains stored shares like Pages;
Pages currently has a narrower issuer check and is not yet unified with this model.
Role loss, removal, suspension or a Guest ceiling advances affected recipient
revisions transactionally. Restoring the issuer can authorize a new use of the
preserved grant; previously admitted work remains fenced and requires a fresh
admission. Changes in an unrelated workspace do not revoke valid local shares.
The upgrade preserves valid and inert grant metadata and fences work whose
issuer was already unavailable. Effective access explains an unavailable issuer.

### Ordered resource presets

Crew `crew-levels` v1 explicitly manages only View/Use: None clears those two
crew-root operations, View saves `view`, and Use saves `view,use`. The preview
explains the current/future agent audience and individual execution preflight.
Delegate, credential visibility, existing conversations, activity and crew
administration stay outside the bundle. Independent agent/resource grants and
inactive issuer provenance survive; lowering a crew preset does not revoke an
independent agent grant. Existing project/routine selections and their table stay unchanged; crew intent
uses separate informational storage read into the same policy projection, so
a prior crew-capable binary safely ignores the new metadata on rollback. Trusted crew Manage is outside this Guest preset.

The immutable v1 catalog defines routine View (`view,results`), Run
(`view,results,run`) and draft-only Edit (`view,results,run,edit`), plus project
View (`list,read`), Contribute (`list,read,contribute`) and Manage
(`list,read,contribute,manage`). Publication and `delete_issues` remain separate.
These bundles are available through administrative preview and confirmed apply
API/CLI operations and the Settings selector. Application is always explicit;
the catalog does not change existing grants or access mode.

An empty-on-upgrade `access_preset_selections` table preserves deliberately saved
choice provenance separately from canonical `access_grants`. Matching independent
grants remain Custom. Managed grant edits invalidate a saved label; orthogonal
rights, unrelated revisions and issuer liveness changes preserve saved intent.
Inactive grants stay inactive. Versioned definitions are immutable, with no
backfill or automatic reissue. Preview describes regular-results disclosure and
retained destructive consequences before confirmed application; the API/CLI
and Settings contracts are specified below.

An internal transaction-scoped planner now computes explicit before/after
operations, retained issuer/timestamp provenance, deliberate reissue intent and
independent Results, execution, destructive and file-role consequences. Its
confirmation digest binds the current member incarnation/revision, caller and
issuer authority, resource state and immutable definition in one snapshot.
The selected resource is validated live; FK-valid historical grants for unrelated
unavailable resources remain in the canonical before/after plan without regaining
resource authority. The planner performs no writes and the digest supplies no
authority. Administrative preview API/CLI and the confirmed apply API expose
these contracts; application recomputes the same snapshot inside its writer
transaction. The administrative apply CLI and Settings selector submit the same
reviewed, confirmed selection without silently refreshing or retrying a write.
An empty starting grant collection serializes as `before: []`, including in the
canonical confirmation fingerprint; preview collections remain JSON arrays.

Supported operations:

| Resource | Operations | Current scope |
| --- | --- | --- |
| Agent | discover, chat, run, delegate | Discovery is separate from conversation and execution authority. |
| Routine | view, results, run, edit | Explicit root-routine grant **and** run on every resolved agent; cross-agent delegation additionally needs delegate. Nested definitions are frozen dependencies. View exposes the stored definition; Edit with View allows collaborative draft changes, with trusted testing/review before publication. |
| Project | list, read, contribute, manage, delete_issues, write, delete | List exposes issue metadata; Read exposes shared issue details/comments and project source files. Contribute with Read permits configured intake requests, shared comments and arranging intake work. Manage with Read explicitly shares editable project details and milestones. Delete issues additionally requires Read/Manage and reviewed disposable work. Write/delete apply to project source files with their existing role floor. |

Routine grants replace the workspace-wide `routine.run` requirement for Guests.
Run alone does not grant definition or draft access. A new migration preserves existing
agent/project grants and trusted memberships, while advancing restricted member
revisions to fence jobs admitted before routine authority was bound. Operators
must explicitly add routine grants to existing Guests; no automatic broad grant
is created.

Both invitation creation and account provisioning accept `access_mode` and
`rights`. Omitted mode retains trusted compatibility; restricted mode may start
with an empty rights array. Initial grants, membership and invitation redemption
commit together, including signup redemption. Removed/cross-workspace resources
refuse redemption; an existing membership is not silently converted or regranted.
The Add member dialog can select Guest and initial resources before creating an invitation. Existing accounts explicitly accept the account-wide restriction; direct provisioning refuses to restrict an existing claimed account.
Invitation acceptance remains available to an already restricted account, but
still requires the matching token, live email and an unrestricted authentication
credential. Accepting another workspace does not remove its account ceiling.

Guest Issues use dedicated projections:

- `GET /api/v1/workspaces/{workspaceId}/restricted-issues`
- `GET /api/v1/workspaces/{workspaceId}/restricted-issues/{issueId}`

CLI: `crewship issue shared --project PROJECT_ID` lists a shared project;
`crewship issue shared ISSUE_ID` reads its current detail. `--limit` and
`--offset` page the catalog without using shared workspace issue endpoints.
`--search TEXT` filters shared issue titles and identifiers, without searching
private descriptions or comments. It is only valid for the collection command.
On a temporary 429 the browser preserves the current result view and search
draft, pauses collection polling and disables search/refresh/pagination until
the bounded Retry-After interval ends, then checks again. User/workspace
changes clear that state. Definitive 401/403/404 responses discard the result
projection; a subsequent 429 or failed query cannot restore its cached titles.
Only a fresh successful response restores results. Project metadata and
contribution forms retain their separate requests. CLI prints the server retry guidance, exits 6 and does not
retry automatically.

The list accepts `project_id`, `limit`, `offset` and optional `q` (up to 256
Unicode characters, trimmed). Search is a literal substring of title or identifier,
using SQLite ASCII case folding; `%` and `_` are literal characters. Search and
its total count use the same live project.list grants and workspace filter.
Live grants are materialized before searching issues by the project index, so
hidden workspace issues are not scanned. Issuer demotion or suspension returns
no list rows and a zero total. Read/Contribute without List remains excluded
from the catalog; Read still permits an individually authorized detail.
The list returns identifiers, titles, status and project identity. The detail
accepts an issue ID or identifier, requires project.read and adds its description. Neither returns crew/agent references, comments, activity, relations
or run history. Foreign and revoked details return 404. The shared workspace
issue board, global search and statistics routes remain closed to Guests;
searching this dedicated Guest projection does not open them. Collection
`X-Total-Count` counts the filtered total before pagination; the next-offset header
supports pagination.

Shared issue collection requests (including empty search and pagination) have a
per-process authenticated budget shared by browser sessions and CLI tokens of the
same user/workspace: default 20/minute, burst 15, plus 20/minute, burst 5 for
each explicitly authorized project or the all-project selection. Both budgets
are charged together only when admitted. Query text, offset and IP do not create
new budgets. Detail, comments and project metadata are outside this policy.
Invalid inputs and forbidden explicit projects retain their existing errors.
A refusal returns generic 429, `Cache-Control: no-store` and rounded-up
`Retry-After` seconds; it discloses no audience or workspace counts.

The lazy limiter retains at most 4096 user/workspace entries and 32768 audience
buckets globally. Each workspace may retain at most 256 entries and 2048 audience
buckets; each entry still supports 257 audiences (256 valid List projects plus
all-projects). These are process memory quotas, not product tiers or tenant
capacity guarantees. One workspace cannot consume the entire global allowance,
but multiple workspaces can fill it: a new entry or audience is then refused
with the same transient 429. Existing audiences remain usable subject to their
unchanged rate budgets. Capacity refusal allocates no empty account and spends
neither budget; active entries are never evicted or reset to grant a fresh burst.
The account rate budget is checked before a new audience is retained. Account,
workspace and audience entries are committed to the limiter only after both
rate budgets admit the request. Rejected requests neither allocate audience
capacity nor refresh idle timestamps; each user/workspace retains its existing
257-audience quota within the workspace quota.

Idle entries expire after at least five minutes and the configured full-refill
interval. Ordered idle lists retain exactly one node per entry and audience;
cleanup visits only the expired prefix, not all active maps on every full
request. Audience maps shrink after expiry halves their high-water mark, bounding
retained backing storage without copying a full active map on capacity denial.
Rate settings are exposed in Rate Limiters; process restart resets these
in-memory budgets and replicas enforce their own budgets. Rate limiting does not
truncate counts or bound the cost of one large authorized search.

The web catalog keeps an unsubmitted new-issue draft when the search changes.
A confirmed creation shows its identifier and, when readable, a detail link even
if the current filter hides the new row. An unconfirmed or other-project response
retains the draft for a retry under the same operation key.

Crews, credentials, direct routine publication, private restricted-output audiences, full Issues Manage, explicit
Page-action selection and a Pages grant migration remain separate work. This
contract does not claim complete resource-access PRD or release-1.0 acceptance.

## What a restricted session's shell offers

For an account with a restricted membership, every row of `GET /api/v1/workspaces`
carries `restricted_session: true` and `restricted_surfaces`: the screens the
selected workspace membership may open, narrowed within the server route allowlist
(`internal/api/restricted_surfaces.go`). A surface is listed only when **every**
route it needs is allowlisted. Chat navigation requires a discover grant on a live
agent; only a chat grant offers the composer. Issues navigation requires list
on a local project. Authorized recipes and declared actions enable Routines and
Artifacts under the same graph, provider and Page policies as their catalogs.
A Guest also gets Artifacts when a project has a shared version and a live
grant naming their account in this workspace. The [Guest catalog](pages.md)
checks the same grant as the version read, independently of routine access.
Runtime installation
is independent: an unavailable executor does not revoke otherwise authorized
navigation. Account security remains available without resource grants. A trusted
account's rows carry neither field.

The web app shows only those screens in the sidebar, the phone menu and the phone
tab bar. Any other URL shows "&lt;Screen&gt; isn’t part of your access" (the screen
named by its navigation label) with one way on to the first available surface,
without mounting the screen, so none of its requests are sent. `/` goes to the first available
surface (Chat when authorized). Selection uses the current workspace row, never
another membership's projection. Settings shows
only account security: password, browser sessions, revoking CLI tokens and
own CLI bootstrap from a verified browser session. Profile edits and minting
successor credentials from a CLI bearer are not on the allowlist. A restricted row
without `restricted_surfaces` allows nothing (fail closed).

Navigation is an existence projection: it stops after the first authorized
routine or Page action rather than constructing every frozen execution contract.
Denied candidates may still require a scan; this is not a constant-cost promise.
A workspace-local catalog failure omits that workspace row, while healthy rows
remain usable. `X-Workspace-Directory-Complete` is false for such a partial
projection. Only a complete directory permits automatic recovery from a missing
preference during a fresh login; active drafts still require a guarded selection. Failure of every workspace projection returns an error, never an
empty grant projection. Logs contain no resource names or session credentials.
A chat grant alone still permits direct access to a known agent's private chat;
it does not grant directory discovery. Assign discover and chat for navigable chat.
Installed adapters' static profile declarations constrain navigation. Missing
runtime installation preserves known declaration authority; unknown profiles
remain denied. Operational readiness checks stay at execution time.

Complete policy saves preserve the id, issuer and creation time of unchanged
rights, including inactive shares. `grant_details` is read-only administrative
metadata with `issuer_id`, `created_at` and `live`; submitted metadata never
confers authority. To deliberately issue an inactive share under the current
administrator, include that exact right in both `rights` and `reissue`.
The Settings editor labels inactive shares and offers “Reissue as me”; an
unrelated edit never silently reissues them. A reissue uses the authenticated
actor and fresh metadata and participates in the same revision check.
Issuer triggers fence only live-to-inactive transitions, not later changes to
an already inactive issuer. Role, suspension and membership changes preserve
stored provenance. Hard deletion of an issuer account is an exception: its
grants are deleted to satisfy the user foreign key.

Policy replacement and deliberate reissue append `member.access_changed` atomically with the policy, recording previous/current rights, issuers, revisions and mode. API and CLI may explicitly reissue live shares; Settings offers reissue for inactive shares.
Guest Page actions retain the Pages ACL checks and additionally require an explicit `routine:run` grant and the routine’s agent grants. Existing `routine.run` capabilities are not backfilled into routine grants.

## Sharing from a routine or project

Trusted workspace OWNER/ADMIN members can open **Share** on the routine or project
identity card. The dialog lists trusted role-based members and each Guest's
explicit shares on that object, including inactive issuer state. Routine sharing
currently offers Run; project sharing offers independent List and Read. It does
not introduce routine Edit or full project Manage; project Contribute is described below. Definition View is a separate explicit operation, described below.

Each Guest save retains their membership ID, access mode and revision, preserves
all other resources and unsupported future operations, and sends only writable
policy fields. The backend preserves unchanged issuer provenance. An inactive
share remains inactive unless explicitly selected for **Reissue as me**. A 409
blocks further saves until the administrator reloads and reviews current shares;
there is no automatic retry or account conversion. The existing versioned member-policy API remains the transport.
The object-oriented CLI offers `share`, `share list` and `unshare` for routine
Run and project List/Read. It uses the same member-policy endpoint, preserves
unrelated rights, never converts account mode and never retries a conflict.
`share --reissue` deliberately changes selected share authority. The member
may be identified by membership ID, user ID or exact email; resource arguments
are IDs. See [the CLI contract](../cli/share.mdx).


## Guest CLI authentication bootstrap

A verified interactive session may create its own standard CLI token through
the self-scoped token endpoint. The middleware supplies verified identity and
authentication kind to the restricted classifier before evaluating this rule.
CLI bearer credentials cannot use this new Guest minting entrypoint, preserving
their scope ceiling. Minted tokens retain account restriction, object grants,
existing tier/scope checks and ordinary self-revocation behavior. Browser device
pairing start/poll uses the same verified-session boundary. The account menu
offers Connect CLI to trusted and Guest accounts once access mode is resolved;
it does not expose trusted-only profile, notification or system-version reads.


Pages’ existing grant resolver now also requires an active trusted issuer account, including no Guest restriction elsewhere. This applies to workspace administrators, user owners and owning crew members. Stored Page grants remain available to administrators with an account-status reason when inactive. The two Pages ACL models have not yet been migrated to access_grants.
## Project contributions and explicit comment audiences

Project `contribute` supplements `read`, independently of source-file `write`.
Dedicated Guest routes create unassigned Backlog requests in an administrator's
versioned project intake crew, post shared comments and arrange intake between
BACKLOG and TODO. They recheck live issuer grants, membership and active account
inside the mutation transaction. Content changes commit activity and durable journal outbox intents atomically, following the issue mutation contract; journal projection retries after commit. Intake configuration keeps its synchronous atomic journal. Guest-authored issues and comments carry explicit unavailable execution origins, so Contribute cannot become autonomous execution authority. Unknown mutation
fields are refused; there is no agent/crew/assignee/routine override or trusted
board route exposure. Review/execution states and project reassignment stay
behind the existing trusted workflow. Full Issues Manage is not implemented.
Intake changes return 409 while a linked routine is queued, running or waiting,
even if its issue execution has become superseded. The same transactional
active-work check protects the deletion preview and DELETE; rejected requests
preserve the issue and execution. Completed runs do not keep work busy.

Every historical comment stays private. Trusted authors may explicitly mark a
new comment as shared with Guests; Guest contributions are explicitly shared.
Each publication is bound to the issue's project at that time. A later project
move does not expose the original client's thread. Guest responses contain only
shared bodies, timestamps, comment IDs and generic author labels, with no
member email, agent metadata, mention expansion or private comment count.

The Share dialog configures intake and grants Contribute; Settings and CLI offer
the same grant. Guest forms preserve failed drafts, explain unconfigured intake
and never offer trusted execution or deletion controls. The new endpoints have
CLI equivalents and built-binary acceptance, and join the route-walking leak test.

Shared comments confirm their expected project in the request. Staff use `expected_project_id` with `guest_visible`; Guest comments require `project_id`. A move returns 409 rather than silently changing the audience. Both composers preserve the draft and require an explicit new audience choice.

Guest issue mutations accept optional actor-scoped idempotency keys; creation replay also rechecks the created issue’s current project and live grants. Content, operation receipt and durable audit intent share one transaction. This does not grant agent execution authority.


## Explicit routine definition View

Routine `view` is an independent additive operation alongside `run`. It grants
read access to the current stored definition, including prompts and defaults,
for that one nondeleted routine. It does not require an execution runtime,
agent Run/Delegate grants or an active runnable graph. The Guest navigation and
self/admin access explanations expose View independently of invocation.
Run keeps the existing root-routine plus every agent/provider dependency checks.

| PRD model | Kept / changed / deferred | Reason |
| --- | --- | --- |
| View without Run | Kept for definition inspection | A reviewer can understand a routine without execution authority or a runtime. |
| Run automatically implies definition View | Changed for existing operations | Existing Run shares deliberately exposed only a minimal invocation contract. Automatically revealing prompts/defaults would expand their disclosure without administrator review; View is explicit. |
| Regular routine run history and outputs | Kept through deliberate Results with View | Existing definition-only and invocation-only shares are not widened. The new share exposes past/future regular results while retaining every inherited private conversation audience. |
| View includes other participants’ private outputs | Deferred to an explicit result-audience contract | A routine share must not grant access to another client’s private execution/chat. Existing private run receipts keep their current actor and execution fences. |
| Edit and version publication | Draft editing delivered; direct Guest publication deferred | The collaborative draft shares current View/Edit authority. Trusted publication retains testing, exact revision review, author provenance and unattended execution protections. |

`GET /workspaces/{workspaceId}/restricted-routine-library` returns only live
routine View/Run shares, with `can_view`, `can_results` eligibility, current graph `can_run`, and runtime
installation metadata. The detail route adds definition/hash/version only with
a live View share. Both use the authenticated Guest and selected workspace;
the envelope includes no issuer/member identity or run records. Stored definition literals are deliberately shared as authored; vault credentials are never resolved. Revoked,
foreign and deleted definitions return 404. View does not imply credentials,
crew/agent directory access, publication or execution.
## Guest project details management

An explicit project `manage` share combined with `read` permits changing the
project name and description through dedicated thin Guest routes. Manage explicitly shares that description; existing Read shares retain their prior issue/file projection. It does not
imply Contribute, source-file writes, intake configuration or access administration.
The UI preserves failed drafts and requires explicit reload after a changed
snapshot; CLI requires the reviewed version and never automatically retries it.
Live account, local membership, Read/Manage issuers, update and journal entry
share one transaction. Other client projects and private metadata remain hidden.

Known-project metadata and milestones also open at
`/issues/manage?project=<known-project-id>` with Read+Manage and no List share.
The exact route checks only that resource through the dedicated API before
showing protected fields; it adds no Issues navigation, selector, issue list,
search or count. Query data never grants access or selects another workspace.
User/workspace/project changes require fresh verification and reset protected
drafts; current credential hints still control mutation affordances. Temporary
workspace-directory loss preserves the existing draft behind the availability
boundary; it cannot admit another resource. Actual resource access loss clears
protected fields. An optional explicit `issue_id` opens only that issue's fresh
deletion preview after project verification, with matching project and current
Read+Manage+`delete_issues`. Successful confirmed deletion stays on this route
and preserves the project draft; it never opens an issue collection.

Milestones and explicit issue deletion use dedicated scoped routes. Remaining
project settings require further scoped enforcement. The original
PRD's level hierarchy remains a target: current operations are explicit, additive
shares, so administrators must choose the lower operations they intend to share.


## Guest milestone management

Project Read+Manage also authorizes milestone metadata through dedicated scoped
routes. Each write uses current account, local grants, live issuers, a reviewed
version and atomic journal. Lists are paginated with a filtered total and current
credential mutation hint. These routes never expose issue internals or member
identity. Only empty milestones can be deleted: linked issue work, including
legacy cross-project references, is never unlinked by a Guest. Issue deletion uses the separate explicit share below. Additional project
settings and original PRD level inheritance remain open.

UI edits preserve drafts, block stale snapshots and pin a deletion confirmation
to the version actually reviewed. CLI drives the same projection and requires
version/confirmation for deletion, with no conflict refresh or retry.
## Explicit Guest issue deletion

Project `delete_issues` is a separate destructive share and requires Read and
Manage on the issue's current project. The dedicated preview and DELETE use that
intersection; existing Manage and source-file `delete` grants do not imply it.
Deletion requires a reviewed opaque snapshot, matching project and explicit
confirmation. Only Backlog or Cancelled issues without active work or sub-issues are eligible.
Authority, version, row cascade, human chat receipts and audit commit atomically.
The historical receipt audience remains trusted; Guest chat/operation access does
not expand. No deleted comment bodies or private execution metadata are returned.
Attachment storage cleanup follows commit and targets exact orphaned digests.

| PRD model | Kept / changed / deferred | Reason |
| --- | --- | --- |
| Project managers may remove disposable issues | Kept with current Backlog/Cancelled and active-work guards | Preserves the ordinary issue lifecycle and avoids interrupting trusted execution. |
| Manage automatically includes deletion | Changed to explicit `delete_issues` | The earlier Manage increment was presented as metadata editing; a destructive capability requires a deliberate new share. |
| A single inherited project-level preset | Deferred | Current explicit operations preserve saved grant provenance; a later level UI must describe and apply its full bundle deliberately. |


## Shared routine draft editing

An explicit routine `edit` share supplements `view`. It shares the existing
collaborative unpublished draft with that editor, including unfinished prompts
and defaults. View alone continues to expose only the published definition.
Existing Run grants gain neither disclosure nor editing rights automatically.

- `GET /api/v1/workspaces/{workspaceId}/restricted-routine-library/{routineId}/draft`
- `PUT /api/v1/workspaces/{workspaceId}/restricted-routine-library/{routineId}/draft`

The projection contains `draft_id`, `revision`, `base_revision`, `name`,
`description`, `definition` and the credential's `can_edit` hint. No author,
issuer, execution origin, trigger or gate-override metadata is returned. PUT
accepts only the six content/snapshot fields; it does not accept `can_edit`.
Current local Guest membership, active account, live issuers and both rights
are read with the draft write and content-free journal event in one transaction.
PUT additionally requires the existing `workspace:admin` token scope.

A missing draft starts at revision zero against the published recipe. Every
save checks the exact draft ID/revision and publication base. A stale editor or
changed published base receives 409 without automatic refresh or retry; an audit
failure rolls back the edit. Saving does not change executable bytes or version
history, create a trigger, run a test or approve risk. Server-owned draft metadata
and origin remain intact. The trusted authoring workflow retains its own review
and test gates. Direct Guest publication uses a separate current Publish share
and exact saved-revision review; structural validation is not a test receipt.

The Guest definition view offers **Edit shared draft** only with current View,
Edit and mutation scope. Transient errors/conflicts retain local work; hard
access loss clears the editor. The CLI reads the same JSON snapshot with
`crewship routine shared-draft ROUTINE` and saves it with
`crewship routine shared-draft save ROUTINE --file draft.json` (or `--file -`).
Read-only `can_edit` and `can_publish` are removed before PUT; the CLI performs no hidden GET or
conflict retry.


### Explicit routine history and outputs

The `results` operation is a deliberate addition to definition View. Existing
View and Run shares are not widened or backfilled. Administrators can select
**View runs and outputs** in routine Share or the member editor; it also needs
current View and active issuers. The share exposes past and future regular
pipeline run metadata and outputs for this routine, including runs invoked by
other people or automation. Review authored/output content before sharing.
Inputs are not shown directly; outputs may contain them. It does not grant execution or disclose requester identities, errors,
costs, transcripts, internal origin IDs or credentials resolved from the vault.

Dedicated GET collection/detail routes under the Guest definition library use
one read transaction for local active membership, live View/Results grants,
recipe existence, origin audience, filtered count and response projection.
Lists contain only run ID, routine ID, status, mode and timestamps; selected
results additionally expose final output and `pipeline_run_step_outputs`.
Counts and pagination use the same visibility predicate before pagination.
The run, its pinned version and the live recipe retain inherited conversation
read audiences; a routine share cannot override a private chat or make a
missing/non-chat origin readable. Detaching a live recipe does not erase a
historical run/version origin. No execution runtime or agent Run grant is
needed for an ordinary shared history read.

Private restricted-runtime receipts retain their separate actor/attempt/proof
ceiling and existing own-result surface; they are not read from raw output
storage through the history projection. Generalizing those result audiences,
full ordered View/Run/Edit presets and direct Guest publication remain open.
UI hard 401/403/404 responses remove result data, while transient refresh errors
retain the last successful authorized projection with a notice.

Shared history excludes issue-triggered runs and their replays. NULL-origin
runs also require valid start-journal evidence and the common autonomous-run
predicate; recorded human authority, missing requester authority, malformed
payloads, missing evidence and unknown-origin replays are hidden. Replay
preserves its original origin and any compatible trusted caller origin.
Selected output content is capped at 256 KiB before loading; the encoded
response is capped at 1 MiB. Oversized details return 413 while list metadata
remains available. Final and step outputs are credential-scrubbed on read,
including historical stored content; final output is also scrubbed on persist.

Preset selection workspace, membership, resource and selector foreign keys have leading indexes. The workspace index also covers member lookups, so parent cleanup and scoped backup reads avoid scanning every selection.

### Administrative preset catalog

The read-only `/workspaces/{workspaceId}/access/presets` catalog and `workspace member access presets` CLI expose immutable definitions and hashes. Both retain the existing administrative member-policy credential and live authority checks; listing writes no grants, selection metadata, audit entries or membership revisions. Applying a selection is a separate explicit operation described under Explicit preset application.

The OpenAPI `MemberAccessAgentRight` component names the existing agent-right variant for reuse in administrative policies. It preserves exact operation choices, required IDs and rejection of undeclared fields, without changing grants or runtime authority.

OpenAPI also names `MemberAccessProjectRight`, `MemberAccessRoutineRight` and their complete `MemberAccessRight` union. The schemas preserve existing primitive operation choices, IDs and closed objects exactly; naming them does not add inheritance or alter grant authority.

### Saved selection in administrative policies

Administrative member-policy GET/PUT responses include `preset_selections`, a complete array of informational saved intent. An empty array means no saved preset choice; matching permission bits alone never fabricate a choice. Every item carries the immutable definition reference, saved level/hash/time and optional historical selecting actor. `selected` describes supported saved intent, while `custom` marks unsupported definitions or inconsistent managed bits; neither state grants effective authority. The grant issuer and original creation time remain canonical in `grant_details`.

Only a current trusted workspace administrator can read these choices. Personal `OwnPolicy` responses omit the field. The manual policy PUT accepts the read-only field when round-tripping a GET but ignores its contents: it changes only the explicitly supplied canonical rights, and returns freshly computed selection metadata. Managed-grant changes invalidate the saved choice; unrelated rights and issuer liveness do not rewrite intent. Reading metadata performs no application or automatic backfill; application uses the separate confirmed endpoint.

OpenAPI names the unchanged `MemberAccessGrant` provenance shape for reuse. This retains every original issuer, timestamp and liveness field and changes no policy inputs or effective authority.

### Transactional selection recorder

The internal recorder accepts only a caller-owned transaction, a live trusted administrator, an existing restricted membership with the expected post-replacement incarnation/revision, a supported immutable definition and exact matching canonical managed operations. It records the authenticated selecting actor and server time without changing canonical grant rows, issuers, timestamps or membership revisions. The caller must first perform fresh preview/digest checks, canonical replacement and transactional audit, then record selection last and commit once. Any failure must roll back the whole transaction. The helper alone exposes no apply endpoint and performs no backfill.

### Read-only preset preview transport

The administrative POST `/workspaces/{workspaceId}/members/{memberId}/access/presets/preview` and `workspace member access preset preview MEMBER --file selection.json` expose the transaction-scoped planner. They retain the existing administrative GET credential boundary, require current trusted OWNER/ADMIN authority and an existing restricted membership, reject unknown/trailing/oversized JSON and return no-store responses. Explicit membership incarnation/revision and deliberate reissue rights are never silently refreshed. Complete before/after provenance, saved choice, independent consequences and the confirmation digest are read-only; no apply endpoint is enabled by this slice.

The reusable OpenAPI `MemberAccessPolicy` names the same complete administrative policy envelope used by existing GET and PUT. This documentation refactor preserves closed fields, required incarnation/revision/mode/rights and all grant/provenance constraints; it introduces no endpoint or permission change.

The preset CLI uses one shared bounded decoder for explicit JSON documents. File/stdin handling, unknown/trailing-field rejection, exact integer revisions and the absence of automatic consent repair remain unchanged.

Preset application uses a transaction-scoped managed-subset writer. It validates the selected resource and fresh operator/member authority, changes only the immutable definition’s managed operations, and leaves orthogonal grant IDs, issuers and creation timestamps untouched even for FK-valid inactive historical resources. It neither revives unavailable resources nor changes ordinary complete-document PUT validation. Failed audit or selection writes roll back managed changes and revision together.

The managed-subset writer is used by the confirmed apply API; the existing complete-document policy API is unchanged. Transactional journal acknowledgement requires one inserted row before any post-commit notification is available.

### Explicit preset application

The administrative apply endpoint takes only the preview’s exact normalized selection and digest. Current operator authority, membership incarnation/revision, immutable definition, resource/issuer state and consequences are recomputed in one writer transaction. The digest is confirmation data, never authorization. Managed replacement preserves unrelated rights and unchanged rows, including historical unavailable resources; deliberate retained managed reissue uses the authenticated actor. Audit records exact before/after provenance, preset ID/version/level/hash and reissue intent. Selection metadata is written last; all writes roll back together. Conflicts require a new reviewed preview, with no silent retries or account conversion. The administrative `workspace member access preset apply MEMBER --file confirmed.json` command submits this consent once and does not refresh or retry it. The Settings selector exposes the same reviewed selection explicitly.

### Settings preset selection

For an existing restricted member, Settings resource access offers an explicit ordered preset after choosing a project or routine. The server catalog supplies exact immutable versioned operations; matching manual bits remain Custom without a saved choice. Save/discard manual drafts first. Preview lists managed changes, retained original/inactive issuers, unrelated rights, Results history and conditional destructive eligibility. Optional reissue explicitly names only retained managed rights. A separate confirmation submits the same normalized selection and digest, never inferred authority. Selection changes clear consent. Conflicts and uncertain apply outcomes require reloading saved policy before a new preview; explicit reload discards editor drafts and stale consent even if the membership revision is unchanged, because resource/authority state can invalidate a digest independently; the UI never refreshes or retries writes automatically and never converts trusted accounts.

Known policy-read 401/403/404 responses remove the member editor and its reviewed preset consent. A later transient read failure cannot restore that consent; a fresh successful read starts a new editor. A mutation response from an older verified read cannot overwrite a newer policy read or revive controls after access loss. Transient failures without an earlier access denial retain an existing manual draft.

Switching the member or resource scope invalidates both pending reads and mutation confirmations immediately. Returning to a previously cached scope requires a fresh successful read before an old response can affect visible controls or saved-policy state.

### Client stream credential lifetime

Browser and CLI WebSockets, journal SSE and run NDJSON retain the authenticated
session or CLI-token row ID and its original expiry. Successful API revocation
invalidates matching in-memory stream leases after commit and wakes idle streams;
every frame is fenced again at delivery, including replay and control frames.
An admission snapshot captured before database authentication compares only
the selected session/token and the applicable user revocation epochs. Revoking
another identity cannot reject a valid concurrent request. Snapshot cleanup also
covers failed/canceled authentication; counters disappear when no earlier
admission can need them. This prevents late registration with a pre-revocation
validation result. No TTL or batch skips
extend access. The registry retains active requests/connections and pending authentications only.
Repeated signout still updates the stored revocation reason/timestamp, but only
a committed active-to-revoked session transition sends a notification. An empty
bulk session revocation does not advance a user epoch. Custom session stores
without atomic transition reporting retain their existing notification contract.

Container terminals share that same source-credential authenticator and registry.
They fence PTY output, terminal input, resize and ping replies; credential loss
also wakes idle connections and closes the PTY. Restricted chat/run text streams,
including native project-file requests, check the credential before each text or
done frame and emit no error body after credential loss. This does not permit
restricted accounts to open terminals or widen their workspace access.

Terminals additionally recheck the active account, live crew and workspace,
trusted membership with MEMBER-or-higher role, crew membership (workspace
OWNER/ADMIN excepted, as for the crew's files), and global restricted-profile
ceiling in one fresh SQL snapshot before each PTY input/output data frame,
resize or pong, and resource-bound info/error response. Container preparation
is followed by another check before starting the PTY. Database errors refuse
use and close the connection; they do not revoke the source credential.
The same watcher checks idle CLI and browser shells on a 30-second cadence.
Resource queries configure a five-second context deadline, but native SQLite
busy handling can outlast cancellation; this is not a hard maximum closure
bound. A failed check releases no frame. These checks also observe database
mutations made outside HTTP, without relying on a post-commit notification in
this process.
Already authorized or in-flight operations cannot be recalled. This is a
security fallback costing one resource query per data/control frame, not the
H1 zero-SQL authority design; that performance goal remains open. Other users'
credentials and streams are not revoked by another user's membership change.


Revocation stops admission of the next frame; already authorized or in-flight
bytes cannot be recalled. Ordinary logout does not cancel an already started
routine: its account and grant authority is a separate execution contract.
CLI-token revocation now also closes an existing CLI WebSocket. Older CLI tickets
without a source token ID must be replaced through the normal ticket endpoint.
A short WS ticket lifetime limits admission; it never extends the source expiry.
Already-issued browser tickets with a session ID use the live persisted session's
expiry. New browser tickets additionally retain the access JWT's expiry and its
existing five-second validation grace. Legacy CLI tickets without a source token
ID cannot establish a connection. This does not change routine run authority.
Access-token authentication keeps its existing five-second validation grace.
A non-null malformed CLI-token expiry is invalid and cannot open a stream.
Offline administrative writes require the exclusive-writer path; this registry
is an in-process API invalidation mechanism, not cross-process messaging.

A storage failure or conservative stream-admission race rejects the upgrade with
a generic error; it does not claim the session was revoked. Operational errors
retain their class for server-side handling and logging.

## Audit signing authority and recovery

New workspace journal and instance audit rows identify a v2 signing key. The
immutable boot keyring retains old verification keys; NULL-key historical rows
keep the legacy MAC algorithm. Normal server boot creates a private random
active key once in its data directory, independent of vault-key rotation.
An explicit `CREWSHIP_AUDIT_KEYRING_PATH` or YAML `audit.keyring_path` is loaded
without rewriting the supplied file. Keyring changes require a restart.

The age-encrypted instance recovery kit carries the signing keyring, including
retained keys that no credential envelope references. Normal instance recovery
preserves old MACs; workspace/crew forks retain their explicit new-genesis
contract and never export keys. Unverifiable source compaction checkpoints
cannot become authenticated just because a fork remaps their IDs.

An audited append verifies the chain in its writer transaction after insert
triggers. A missing verification key or invalid current segment refuses commit;
no new quarantine state or fork protocol is introduced.
Verification reports historical integrity failures without changing the database.
Missing signing keys, database contention and cancellation are not proof of tampering. `GET /api/v1/admin/audit/head`, exposed by `crewship audit head`,
returns the stored tail sequence/hash for explicit inspection and does not
claim integrity. `POST /api/v1/admin/audit/reseal`, exposed by `crewship audit reseal`,
requires the live configured instance OWNER with `instance:admin`, or a live
trusted workspace OWNER with `workspace:admin`. Suspension and the account-wide
restricted ceiling still apply; instance ADMIN alone cannot reseal. The body
selects exactly one scope, supplies the reviewed old tail sequence/hash and an
8–512 byte reason, rejects unknown fields and is bounded to 4096 bytes.
The transaction rechecks authority, compares the tail, appends a purpose-bound
OWNER checkpoint naming the reviewed old tail and reason. A stale tail
returns 409; a failed append, final readback or commit rolls back the operation.

An explicit checkpoint never rewrites old history or upgrades its proof status.
`continuation_verified` qualifies the new segment; `historical_unverified` and
`historical_invalid` remain distinct from whole-history verification. Legacy
unchained rows remain unverified; they never bridge a chained sequence gap.
They do not prevent appending to an otherwise authenticated current segment. Workspace
verification and the CLI preserve a non-success verdict for unverified history.
This does not add MFA/step-up or anchor an audit tail outside the database.

## Capability and membership audit

Adding an existing account to a workspace or provisioning a new or existing account
commits the membership and `member.added` chained audit together. Both provisioning
commit paths recheck the live trusted administrator and OWNER-only ADMIN grant
boundary inside their writer transaction. The internal event records the stored,
normalized initial rights after Guest policy replacement; public GET/SSE/WS
serialization exposes only opaque member/subject IDs and the action, never role,
rights, email or setup material. Audit or commit failure rolls back the membership,
new account and setup-token writes; notification occurs only after commit.
The same public whitelist is applied before automation preview samples, matcher
explanations and observer matching/template rendering. Canonical rights remain
unchanged. This does not cover onboarding creation.

A workspace role update appends `member.role_changed`, a changed capability
set appends `member.capabilities_changed`, and a removed workspace membership
appends `member.removed`, in the same transaction as the mutation. Role and
capability changes revalidate the caller's live account, workspace membership
and account-wide trusted ceiling inside the writer after reading the request
body. Existing role ladders, the last-OWNER guard and immutable OWNER capability
rules still apply. The role event identifies the membership and subject user
and records the previous and resulting role.

The existing `member.role_change` / `WorkspaceMember` record in `audit_logs`
is retained in the same transaction for Settings Audit category filters, CSV
and IP/UA presentation. Its actor, subject and from/to metadata keep their
existing shape. Both audit records and the role must survive final readback;
an ignored or altered audit write rolls back the entire change.

Capability events retain sorted `previous_capabilities` and `capabilities`
sets in their durable, keyed journal payload. These are the effective sets
used by the mutation, including the existing role-default interpretation of
NULL or empty storage. The shared GET, SSE and WebSocket journal serializer
omits both sets without altering the retained event or its chain. Automation
preview samples, matcher diagnostics and observer matching/template inputs use
the same public projection before evaluating an event. Page grant snapshots
(`previous_grant`, `grant`) and folder ACL snapshots (`previous_acl`, `acl`,
`previous_acl_version`) are also canonical-only; existing public event fields
remain available. The feed
continues to expose only the subject and action for capability changes.
Current values remain available through the existing ADMIN-only capability
endpoint; this change adds no administrative historical-values API.

Search compatibility limit: journal `q` searches only the summary for
`member.added`, `member.owner_created`, `member.access_changed`, `member.capabilities_changed`, `page.grant_added`, `page.grant_removed` and
`page.folder_acl_changed`, including historical rows. Previously public payload
IDs, actions and ACL versions therefore no longer match free-text search for
these types. Explicit filters and non-search reads remain available; other event
types retain summary-and-payload search. List and Count use the same boundary,
without rewriting canonical payloads, FTS indexes or keyed audit history.
Transactional journal appends acknowledge the exact surviving native INSERT
tuple, including its configured-key hash, before the business transaction can
commit; post-insert removal or alteration aborts the mutation and notification.
Background batching retains its existing query path.


Role and capability writes acknowledge their final stored state after the
audit append. An append or commit failure rolls back the mutation; observers
are notified only after commit. Member removal requires exactly one deleted
membership row and rolls back page transfers and crew cleanup with its event.
An unchanged capability set or already absent membership does not append a
duplicate event. This scoped contract does not establish complete audit
coverage for crew memberships, owner transfers or Page grants
and folder ACL mutations; those remain separate authorization paths. The crew audit below covers the three explicit membership handlers only; onboarding insertion and crew-deletion cascades remain outside this cut.

### Crew membership mutation audit

The crew member add, remove and role-update HTTP handlers append a keyed
`crew.member_changed` event in the same transaction as the membership write.
They recheck the live caller, workspace and crew on that writer, retaining the
existing role floors and grant ceilings. The event identifies the actor, crew,
membership and subject user, with `previous_membership` and `membership` role
snapshots. A missing membership is NULL; a present membership with a NULL role
inherits the workspace role. Those states are distinct. No credential or user
profile data is included.

The final membership must survive audit append and readback before commit.
Audit insert/commit failures, ignored writes or audit-trigger state changes
roll back the entire mutation. Observers are notified only after commit; an
unchanged role override emits no change event. Existing response shapes and
duplicate/not-found behavior remain. These events use the general journal;
this change adds no dedicated Settings Audit projection or history endpoint.
The separate onboarding initial-membership writer and other F1 mutation paths
remain outside this scoped contract.

### Initial workspace ownership audit

Workspace creation, signup without a redeemed invitation, and initial bootstrap
append the dedicated `member.owner_created` event with `action=owner_created` in the same transaction
as the first OWNER membership. The actor and subject are the actual inserted
owner. The stored event has `old_membership=null`, the exact new membership
(including native timestamp defaults and nullable capabilities), its sorted
effective capabilities, and `creation_path` identifying the three entry points.
Guest `POST /api/v1/workspaces` returns 403 without creating a workspace.
Workspace creation rechecks the current account and global trusted ceiling in
that transaction; the new OWNER row is not evidence of a prior grant.

Audit failure, ignored writes, altered final membership or commit failure roll
back creation. Notifications run only after commit, including bootstrap's
committed `session_pending` response. Bootstrap retains its instance CLI-token
audit and final token acknowledgement; invitation signup still joins the invited
workspace without a personal-owner event. Generic signup responses retain their
existing anti-enumeration behavior.

General journal GET/SSE/WebSocket serialization, automation preview samples,
predicates and template inputs expose only `member_id`, `subject_user_id`,
`action` and `creation_path` for this event. The public projection leaves the
canonical payload unchanged and provides no new administrative snapshot reader.

Journal text search uses only the summary for `member.owner_created` and the entire
`member.access_changed` family, including historical owner events and other actions. Previously searchable public
payload fields in this family no longer match journal List or Count queries;
unfiltered reads and canonical payloads are unchanged.
The creation helper acknowledges the decoded audit snapshot semantically, rather
than requiring JSON object byte order; the writer retains its signed native INSERT check.
No email, password, token or invitation proof enters the owner audit. This does
not add audit coverage to onboarding crew creation or Page/folder ACL writers.

### Per-frame realtime authorization cost

Workspace, keeper, journal, crew, files, agent, mission and page channels resolve
live account eligibility, the global restricted-profile ceiling and the selected
resource's workspace membership in one SQL snapshot for every frame. Private
page channels additionally require the current page owner or live workspace
OWNER in that snapshot; ownership bypasses neither membership nor account
eligibility. Shared page channels retain their membership audience. Session and
chat-hints channels retain their existing single audience snapshot. Definitive
denials remain distinct from storage or cancellation errors; both refuse delivery.
There is no TTL cache or skipped batch check. Stream credential revocation and
expiry retain their separate per-frame fence described above.

`BenchmarkChatDeliveryAuthorization` measures workspace, agent and private-chat
frames with 1×1, 16×8 and 64×16 concurrent clients and channels sharing a
five-connection pool. It reports time per authorization, SQL statements per
frame, and pool wait count and duration per frame. These are concurrent
throughput measurements, not end-to-end socket latency or p99 claims.


### Revocable backups and private Page custody

Workspace and instance bundle downloads verify credential, suspension and current
role before each chunk. Browser stream delivery additionally verifies its exact
persisted session, so a separate local password recovery process can revoke an
already open stream. Logout/revocation never waits for the whole file copy.

Private Page versions, exports, document reads, project sources/history and chat
context use the private custodian policy. An active custodian restricted in a
different workspace retains custody; unrelated grants do not widen private
audiences. Another current workspace OWNER must produce the existing audit
before private output is released. Metadata snapshot fences remain in place.

### Atomic password and destructive permission changes

The existing password change and reset endpoints write `auth.password_changed`
and `auth.password_reset` to the chained instance audit. Password storage,
reset-proof consumption, session revocation and requested CLI-token revocation
share the mutation transaction. Audit and revocation failures preserve the old
password and the reset proof; there is no partial-success response. The current
browser session is retained on password change, while reset revokes all browser
sessions. Existing CLI commands use the same endpoints and request fields.
A concurrent change of the verified password returns 409 instead of overwriting
the newer password. Only revocation counts and the subject identifier enter the password audit,
never hashes, passwords, reset proofs or session credentials. Session stores
default to the handler database when omitted. Custom stores must support
transaction-scoped revocation; unsupported custom stores fail
before a password mutation commits. Disconnect notifications run after commit.

Workspace deletion appends `workspace.deleted` to its workspace journal in the
same transaction as its membership/crew cascade, recording the actor, the number
of removed workspace members and the affected crew IDs. The current active trusted
OWNER is checked again after acquiring the writer transaction. Workspace member
removal similarly rechecks its current active trusted administrator and the
selected non-OWNER membership before transferring pages or deleting membership.

Folder ACL set/reissue/removal appends the existing `page.folder_acl_changed`
event through the configured transactional journal writer, together with the
ACL row and version fence. The canonical event retains old/new ACL snapshots
and the previous version; public feeds and automation projections remove those
private fields. Failure rolls back both, and observers are notified
only after commit. This does not claim completion of the remaining F1 mutation
inventory or the audit-key rotation/recovery contract.


Host-side `crewship admin reset-password --local` retains its local database
recovery path and appends the same `auth.password_reset` instance event with no
invented human actor and `source: local_recovery`. Password/session final state
is checked after the audit, before the same commit. An unavailable or invalid
audit chain refuses recovery and rolls back the password and lockout changes;
this does not implement the separate F6 keyring/reseal contract. The separate
CLI process does not send in-process stream notifications. Existing browser
streams use the persisted-session checks described above; WS and terminal retain
their credential liveness polling. This password audit adds no separate stream
notification mechanism.

Deleting a folder records its ACL removals and `page.folder_changed` deletion
in the same writer transaction. Current human authority and owning-crew
membership are reloaded after the writer fence. Final ACL sets/version fences,
folder/workspace cascade state, membership absence, password hashes, the final
active session set, selected token revocations and reset-proof consumption are
checked after the last audit. Folder deletion also compares every audit row it
created after the final append. Ignored or undone writes roll back without
observer notifications.
### Settings, session administration and membership provenance audit

Workspace settings (including privileged credentials), crew settings and crew
deletion commit their compliance row and configured chained journal entry in
the same writer transaction. The writer checks current authority and final
stored values before commit; audit or commit failure rolls back the mutation.
Privilege and capability edits record explicit previous/current non-secret
values, without copying runtime environments or complete configuration files.

Administrative single-session revocation, bulk revocation and account unlock
use the same boundary, with fresh actor/target authority. Instance-wide actions
use the instance chain. Revocation notifications follow commit only; repeated
single-session revocation preserves its original timestamp/reason and emits no
new revocation signal. Canonical device and lockout metadata stays private in
public projections and full-text List/Count queries.

Member departure retains the previous role, access mode, stored resource rights
and workspace-scoped crew memberships before deletion. Invitation create,
reissue, revoke and acceptance retain stored mode/rights without proofs, hashes
or addresses. Provisioned member events record only booleans for account
creation and setup-link issuance, never the link or token. These canonical
policy snapshots are removed from public feeds and payload search; summaries
remain searchable, and unrelated audit payload search is unchanged.

Blank first-run Setup records its inherited (NULL-role) crew membership in the
same transaction as onboarding creation, using current crew-creation authority
and the configured chain key. Audit failure leaves Setup retryable; observers
run after commit. This boundary covers blank Setup, with proposal/template
application governed by their existing separate contracts.
## Routine Publish right

`routine.publish` is an explicit restricted member share, valid only with Edit
on the same routine; it implies neither View nor Run. Effective Publish also
requires live View and active account/issuers. Policy, invitation, provisioning
and preset preview/apply reject Publish without Edit with 422 before writes.
The v1 preset catalog is unchanged.

The immutable `routine-levels` v2 definition explicitly manages only Edit and
Publish, with the ordered levels `none` (removes both), `edit` (keeps Edit,
removes Publish) and `edit_publish` (**Edit + Publish**). It adds neither View,
Results nor Run; existing grants and their issuers remain orthogonal and
unchanged unless explicitly reissued. Preview shows these consequences, including
a `PUBLISH_REVOKED` warning when Publish is removed, before the existing
confirmation/apply flow. Revoking Publish therefore needs no raw policy replace.

Saved preset choices are recorded per member, resource, preset and version.
Applying v2 never rewrites a v1 record; each record stays `selected` only while
its own managed operations match. A change to a record's managed operations
deletes that record, so a v1 choice disappears when v2 removes Edit. A v1 level
without Edit cannot be applied while Publish is held (422 `Publish requires
Edit`); apply v2 `none` or `edit` first. Routine Share and the person's Access
card reject saving Publish without Edit.

Per-version records (migration `20261022114610`) are a downgrade boundary.
Earlier builds update a choice per member and resource without a version
filter, so they must not run against this schema; the version-skew guard
refuses them. Downgrade restores the pre-upgrade snapshot instead.

In Shared definitions, an editor saves the draft, selects **Check saved draft
structure**, then—with a current Publish hint—**Publish reviewed draft**. The
check is the `structure_only` validation, not a test run. Both POSTs carry the
saved draft ID/revision/base revision. Editing or saving again clears the check;
unsaved content cannot be checked or published. A 422 refusal (unsupported
steps or profiles, existing triggers, saved `call_pipeline` callers) shows the
server's reason and changes nothing. A conflict or uncertain publication
requires explicit reload/review without hidden retry. Hard access loss clears
cached draft content. Publication acknowledges its version without starting a
run. Hints never replace the endpoint's live checks.

Publication refuses a routine that other saved routines target through
`call_pipeline` (at any nesting depth), mirroring the existing refusal to save a
caller of an already published routine.

Publication archives retain physical authority across backup/restore. Generic
Run, nested calls and trigger writers refuse bounded publication authority;
trusted archives retain their existing behavior. Shared publication captures an
exact draft ID/revision/base revision and live explicit rights in one writer
transaction with audit. Validation is structural only; publishing creates no
run, chat or attempt. Bounded manual runs of a published routine are described
in [restricted workflows](restricted-workflows.md#guest-published-routines).


## Explicit crew inheritance

The existing member-policy GET/PUT and `crewship share|unshare crew CREW_ID`
accept explicit `view` or `use` rights for an existing Guest. Only a current
trusted workspace OWNER/ADMIN can issue them. A crew in another workspace or
an unsupported crew operation is refused; this does not change crew roles.

Crew View inherits `discover` on its current, non-retired agents. Crew Use
inherits `discover`, `chat` and `run`, and never `delegate`, credential Use or
Reveal. Agent list/detail remain the existing metadata-only Guest projection;
overlapping direct and crew grants produce one agent row. Crew retirement,
agent moves/removal, grant revocation and issuer loss invalidate admitted work;
restoring the same source cannot revive an old attempt. New agents inherit
from the current crew share without persisting individual agent grants.

Saved policy/provenance lists only explicit crew grants. Access explanations
read all granted crew names in one query; snapshots for private context/files
contain the distinct effective leaf grants. Crew Share and person Access
editors can add and remove Guest crew shares, including explicit crew-levels
v1 presets. Trusted additive crew management remains a subsequent slice.
Credential grants and Pages migration are not added by this slice.

```sh
crewship share crew CREW_ID --with MEMBER_ID --operation use
crewship share list crew CREW_ID
crewship unshare crew CREW_ID --with MEMBER_ID --operation use
```

## Explicit trusted crew management

Trusted OWNER/ADMIN operators can add `{kind:"crew",id:"CREW_ID",operation:"manage"}`
to a trusted MEMBER/MANAGER's versioned policy. No shares are added on upgrade.
VIEWER and OWNER/ADMIN targets do not receive additive management shares. Any
Guest membership elsewhere keeps the account ceiling closed. Guest crew View/Use
and agent derivation remain unchanged; Manage never derives agent Run or Delegate.

This API/CLI slice permits PATCH/PUT crew profile/configuration and ordinary
crew membership add/remove without explicit crew role overrides. Removing a
role-bearing membership retains its administrator floor. It does not permit
crew role assignment, crew deletion,
private-network egress opt-in, budgets, policy administration, credential reveal
or workspace administration. Existing token scopes and workspace runtime privilege
ceilings still apply. Authority is checked on the writer and after audit hooks;
settings/membership and the authorization audit commit or roll back together.
The existing Access editor displays saved trusted shares and permits deliberate
removal/reissue; creation and the crew's management affordances remain CLI/API work.

Switching an account to Guest while it holds any trusted-only crew share returns
422, including shares in another workspace or from an inactive issuer. First
explicitly remove those shares, save the trusted policy, then change the mode. Retained
inactive shares remain visible after a recipient role change, can be revoked
individually without reissuing the others, and cannot be newly granted or
reissued while the recipient is ineligible.
The same policy cannot silently remove a trusted-only share while downshifting.

The timestamp migration rebuilds only the canonical child grant table, preserving
all existing grant IDs, scope, provenance, timestamps, indexes and dependent
views/triggers. It fails transactionally on an unknown schema or incoming foreign
key. A rollback binary predating trusted Manage does not support these shares;
remove them explicitly before reverting that feature. Existing crew grants and
informational preset metadata remain intact. No runtime image or provider changes.
