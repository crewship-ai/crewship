---
name: crewship-artifacts
display_name: Crewship Artifacts
version: 1.2.0
category: CODING
license: Apache-2.0
runtime: INSTRUCTIONS
description: Create and revise Crewship Project, Dashboard and Slides artifacts with complete manifests, data version checks, anchored agent feedback and restorable code versions, and edit selected Design canvases. Use for these artifacts, not native Craft documents or website deployment.
---

## When to Activate

Use this playbook for a multi-screen Project, an inert data-bound Dashboard,
a closed-profile Slides deck, or an existing Design canvas. The compiled
packages are `artifact-project`, `artifact-dashboard` and `artifact-slides`,
release 1.1.0 / contract 1; the `design` content type names this skill as its
authoring skill. Package
metadata describes shipped capabilities; it does not enable a backend or grant
access. Keep type instructions and host renderer sources separate from the
instance's files and datasets. Never attempt to replace a bundled skill or host
package through an artifact file upload. A package upgrade does not publish a
new instance version.

## Shared lifecycle and authority

Use the `artifact_create`, `artifact_versions`, `artifact_publish`,
`artifact_restore`, `artifact_comments` and `artifact_reply` tools from the
Crewship sidecar. Artifact projects are on by default, but an admin can turn
the workspace `artifact_projects` feature flag off; it (or server
`CREWSHIP_ARTIFACT_PROJECTS_ENABLED=true`) must be on, and the workspace must
allow this crew. A tool being listed does
not mean the feature is enabled. The owner must explicitly authorize the exact live chat
run for either one new project or one existing project. A captured conversation
identity alone is not permission. If permission is missing, ask the owner to
use the chat's authorization action; never switch credentials or nominate an
owner, workspace, audience or human identity in tool arguments.

## Project

For a new Project, supply `slug`, `name`, `entrypoint` and the complete `files`
array. Each file has `path`, UTF-8 `content` and `media_type`. Use relative paths
for linked HTML screens and local CSS. A three-screen prototype can use `index.html`,
`details.html` and `settings.html` with ordinary relative links. Include every
HTML/CSS file needed by the preview in one manifest. File paths must be relative,
non-traversing and unique. Keep selection targets stable with explicit element
IDs on every meaningful selectable element. Prefix them, for example
`artifact-hero-heading` or `artifact-primary-action`, so they stay unique;
positional selectors cannot authorize edits.
The Project is the whole page: Crewship shows it edge to edge and adds no margin,
font or menu inside it. Set `body { margin: 0 }`, give sections their own padding,
and put the same navigation, in the page's own style, on every screen. Do not draw
Crewship controls such as version, Share, Comment or full screen buttons, a Crewship
sidebar or its logo, unless the person asks for a mock-up of Crewship itself.
This Project preview executes no authored JavaScript. Use three HTML files with
inline CSS or `text/css` files and ordinary local links, rather than relying on
a React bundle or runtime script. The trusted preview bridge handles navigation
and selection.

For photos and documents put the files in your own `/output/<slug>/` or in
`/crew/shared/`, publish the screens, then attach the files together with
`artifact_files_add` (paths, not bytes). Never embed them as base64. Use them as
`<img src="photos/a.jpg">` and `<a href="docs/plan.pdf">`. They stay when you publish sources; `artifact_files_list` shows them and
`artifact_files_remove` drops them from a new version. A run that no person
started, such as a scheduled or webhook run, cannot add files
(`403 person_required`): leave the files in your folder and ask a person to
request it in a chat with you.

## Versioned edits and comments

When the host gives an immutable Page ID, use `@<page_id>` as the tools'
`slug` argument. An ordinary project slug also works.

Before changing a project, read `artifact_versions` and retain its exact version
and complete file set. Send the full proposed set to `artifact_publish` with
that version as `base_version`. Publication is atomic. Do not send only the
changed file: omitted files are absent from the new manifest.

Read `artifact_comments` before acting on a selected element. A comment addresses
an immutable `version`, file `path`, element `selector` and captured `quote`.
Read that version and verify the anchor identifies the intended element. If the
current version or anchor differs, ask for a fresh selection or explain the
comparison before editing; do not apply the old selection to another element.
After saving, call `artifact_reply` with the comment ID, the new version and a
concise account of the actual change. Ask for clarification in the thread when
the target is ambiguous: set `needs_clarification:true`, address the original
comment version and describe the fresh selection needed. This records no edit.

A 409 means another save won. Preserve your candidate, explain the conflict and
compare against the new version before proposing a reconciled save. Never
blindly replace `base_version` with the latest number. A full quota preserves
all previous versions; retain your unsaved candidate and report the storage
choice. An unavailable response is an uncertain outcome: inspect the project
before retrying creation or another write, because it may already have saved.

`artifact_restore` creates a new version from an older retained version. Pass
both the exact current `base_version` and the retained `version`. It does not
erase history. The shared version is separate from latest; publishing or
restoring must not silently change what readers see. Return the project URL and
confirmed version only after the tool acknowledges success.

CLI equivalents use `crewship page artifact create|publish|versions|get|restore|comments|reply`
and `crewship page artifact files add|remove|list|status`.
Use `--file manifest.json` for a complete manifest and `--base-version N` for
publish/restore. An agent run uses the scoped tools above rather than a human
CLI profile. The owner can pin a retained version with `page artifact share`.


## Dashboard

Require both `artifact_projects` and `artifact_dashboard_data` plus the exact
workspace/crew policy and live run mandate. `artifact_dashboard_data` is on by
default; an admin can turn it off. Discover `artifact_data_batch`,
`artifact_data_read` and `artifact_data_collections` before relying on them.
The preview must opt in to Dashboard mode; never deliver dataset values to an
ordinary Project's authored JavaScript.

Publish `dashboard.json` with exactly
`{"schema_version":1,"collections":["sales"]}` alongside the HTML and local
CSS files in one code manifest. A Dashboard declares at most 32 collections.
Collection and row IDs match `[A-Za-z0-9][A-Za-z0-9_-]{0,127}`. Bind a value with
`data-source="sales" data-row="north" data-field="revenue"`. A flat field key is
not a JavaScript expression or path; use only an own key from the JSON object.
Use an inert `data-row="*"` repeat template for rows added later. Keep static
comment labels outside data-bound descendants; repeated clones lose authored
IDs. Native `<meter>` supports simple charts with static `min` and `max`.
Scripts, external requests, SVG/canvas and arbitrary SDKs are not supported by
this inert profile.

Optionally publish `datasets.json` in the same manifest to describe each
declared collection:
`{"schema_version":1,"datasets":{"sales":{"title":"Open deals","description":"…","mode":"planned","max_age_seconds":7200}}}`.
`mode` is required and one of `fixed`, `planned`, `live`; `sample: true` marks
sample values; `max_age_seconds` (60 to 31622400) only with `planned` or
`live`. Keys must be declared collections; any unknown key or bad value
rejects the whole file. Never state who wrote the data or when: the server
supplies that. Keep `dashboard.json` at `schema_version` 1.

For data changes, read the current documents and send `artifact_data_batch`
with the exact code `base_version`, `collection`, and `documents` entries
`{"id":"north","ifVersion":N,"value":{"revenue":42}}`. Use `ifVersion:0` only
for an absent document. A batch checks all document versions atomically; retain
the candidate and re-read after a conflict rather than incrementing versions
blindly. The server owns actor/timestamp attribution. Each JSON object is at
most 256 KiB; a batch has at most 50 writes and 1 MiB; a collection has at most
4096 documents and 8 MiB of values. The preview has a separate aggregate 16 MiB
wire budget and 16 MiB expanded text budget, plus 100,000 estimated elements;
valid storage can exceed preview capacity and must show a refusal, not partial
data. Unsafe integer values are unavailable in the browser, never rounded.

Rows in an App or a Dashboard are a snapshot: they change only when a person
asks you to write them, and no routine can. When the request is for live
numbers, a status board or a regular report, say in your first answer, before
you build anything, that an App would show numbers from one moment. Offer the
ready way instead: a Page whose panels a routine refreshes on a schedule with
the `page.write` step (see Routine Author). Build the App when the person
still wants it, and show in it the time its numbers are from.

Data-only writes do not publish a new code version, answer a design comment,
or move the shared code pin. A selected static design comment instead uses
the common publish/reply lifecycle. Readers see the current data only for
collections declared by their current shared code version, under their own
identity. Source labels and freshness are host-projected, never an invented
connector lineage. Restoring code does not restore an older dataset.

## Slides

Require `artifact_projects`. Creating a new deck also needs `artifact_slides`,
which is off by default (server override: `CREWSHIP_ARTIFACT_SLIDES_ENABLED=true`;
`403 artifact_slides_disabled` without it); reading, publishing and exporting an
existing deck do not. Discover
`artifact_slides_read` and `artifact_export_pdf`; both require an explicit
positive selected code version. A reader's version must match the current
shared pin. Do not use a native Slides editor or write native slide storage.

Publish exactly `deck.json` plus one `slides/<id>.html` for each unique entry
in `{"schema_version":1,"order":["intro","details"]}`. No extra files,
network resources, scripts, CSS imports, custom fonts or unknown styles are
accepted. Do not attach a Dashboard index to a Slides manifest. Use 1920×1080
with integer, contained `left/top/width/height` in `px`; use literal `#RRGGBB`
colors and the fixed `Go Regular` font (`sans-serif` is a canonical alias).
The profile supports plain text `<p>`, rectangle/ellipse `<div data-shape="rectangle">` or
`<div data-shape="ellipse">`,
and `<table>` primitives. Start with this complete slide file:

```html
<section id="intro"><p id="artifact-intro-title" style="left:80px;top:80px;width:1600px;height:180px;font-size:48px;color:#112233;text-align:left">Morning report</p><aside id="artifact-intro-notes">Speaker notes</aside></section>
```

Every authored primitive (`p`, shape `div`, `table`), section and optional
`<aside>` requires an explicit quoted ID, unique across the deck. Keep table
structure (`tbody`, `tr`, `td`) plain, without extra attributes. Notes are at most 4000
Unicode code points. Use at most 100 slides, 200 elements per slide and 1000
across the deck; canonical typed JSON is bounded to 2 MiB. Tables are at most
30×20 with 4096 bytes per cell, 2000 cells per slide and 10,000 per deck.
Plain text is limited to 32 KiB per element. Leave
ample text space: PDF export rejects unsupported glyphs or text that does not
fit, rather than clipping or silently substituting a font. PDF output is
bounded to 8 MiB.

Read the server's typed projection and authored anchor map before editing a
selected slide element. Reuse its exact `slide_id`, `path`, `selector` and
canonical quote; do not invent selectors from generated SVG/canvas nodes.
Then publish the complete deck with the existing manifest CAS and reply to
the saved comment. Export only the explicit authorized code version; report
an unsupported or unavailable response honestly. Presentation, thumbnails and
PDF are host capabilities, not custom scripts inside the slide HTML.

## Design

Design canvases are disabled by default. They require the workspace
`artifacts_design` feature flag (or server `CREWSHIP_ARTIFACTS_DESIGN_ENABLED=true`);
when it is off the host answers 404. Discover `design_get`, `design_apply`,
`design_snapshot`, `design_versions` and `design_restore` before relying on them.
An agent cannot create a Design: a human creates it (`crewship page design create`),
the owner connects a private chat (`crewship page design agent <slug> --chat-id`)
and the run must carry the owner's exact-run permission for that Page. `slug`
accepts the Page slug or that bound Page ID, with or without `@`; it never selects
another Page.

Read `design_get` first. It returns `nodes`, `order`, `can_edit`, `version`,
`latest_version` and `shared_version`. Without `version`, it reads the
currently permitted view: live state requires current Edit authority or
separately authorized workspace OWNER/ADMIN access, audited for foreign
Designs. Shared-only readers see the shared snapshot, or get 404 before a
pin exists. A positive `version` selects a permitted retained snapshot.
Edit only when `can_edit` is true; read access alone does not permit a write.
The exact run mandate and original human authority checks still apply.
Then call `design_apply` with 1–500
`operations`:

```json
{"slug":"checkout","operations":[{"op":"upsert","node":{"id":"cart","type":"frame","name":"Cart","x":20,"y":20,"width":390,"height":844,"fill":"#ffffff"}}],"message":"Add cart frame"}
```

`{"op":"delete","id":"cart"}` removes a node; `{"op":"reorder","order":[...]}`
replaces the whole order and may name only existing nodes. Node fields are
limited to `id`, `type` (`frame`, `rect`, `text`, `image`), `name`, `x`, `y`,
`width`, `height`, plus `name`, `fill`, `parentId`, `text`, `src`, `linkTo`, `fontFamily`, `fontWeight`, `fontSize`, `lineHeight`, `textAlign`, `textWrap`, `overflow`, `hidden`, `locked`, `radius`, `stroke` and `strokeWidth`; any other field is
rejected. An upsert of an existing ID changes only the supplied fields; a new
node needs `type` and numeric geometry. Geometry is finite with absolute value
at most 1,000,000 and non-negative size. Keep existing node IDs when changing
color, text or geometry. A canvas holds at most 2000 nodes and 4 MiB of
encoded state; arguments are bounded to 1 MiB.

Leave text style fields out unless asked to change the look. Change `hidden`
or `locked` only when asked to hide or lock a layer; change `radius`, `stroke`
or `strokeWidth` only when asked for corners or a border.

`design_apply` changes the live Yjs document seen by live-authorized people, also without an
open browser, and each successful call publishes a new retained version
returned as `version`. `design_snapshot` saves the current live canvas,
including browser edits, as a retained version. `design_restore` takes only the
retained `version` and creates a new version from it. None of these deletes
history or moves the shared version.

A 409 (`Design changed; reload and reapply`) means the canvas moved: read
`design_get` again and reapply intentionally rather than blindly. A 413 means
capacity is full and existing work is retained. An unavailable or 503 outcome
is uncertain: inspect with `design_get` before retrying. When the run was
started from a Design comment sent to the agent, the comment addresses an exact
version and a stable node ID; the first successful `design_apply` records the
reply and marks that task answered. Report success only with the returned
version.
