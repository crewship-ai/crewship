/**
 * Frontend feature flags. Backed by `NEXT_PUBLIC_*` env vars so they work
 * under static export (values are inlined at build time).
 *
 * Default is always OFF — call sites must opt in explicitly.
 */

export function crewsUnifiedUI(): boolean {
  return process.env.NEXT_PUBLIC_CREWS_UNIFIED_UI === "true"
}

/** Typed VersionStore Slides previews; requires the backend artifact_slides capability. */
export function artifactSlides(): boolean {
  return process.env.NEXT_PUBLIC_ARTIFACT_SLIDES === "true"
}

/**
 * Gates the legacy self-hosted MCP-server Integrations UI.
 *
 * Default OFF: the hand-rolled MCP connector management at `/integrations`
 * is being retired in favour of a managed integration platform (Composio).
 * While that rework lands, the page shows a "managed integrations coming
 * soon" placeholder instead of the legacy connector list.
 *
 * Set `NEXT_PUBLIC_LEGACY_MCP_INTEGRATIONS=true` at build time to bring the
 * old UI back (e.g. a developer who still needs to drive the existing MCP
 * endpoints while the managed path is built). Flipping the env var is a full
 * rollback — no legacy code is deleted.
 */
export function legacyMcpIntegrations(): boolean {
  return process.env.NEXT_PUBLIC_LEGACY_MCP_INTEGRATIONS === "true"
}

/**
 * Gates the chat artifact-context surfaces (work result cards, linked
 * viewer switching, composer artifact context, conversation library).
 *
 * Default OFF: the server run-state, library and output-link endpoints they
 * read are a proposed contract and not yet served.
 */
export function chatArtifactContext(): boolean {
  return process.env.NEXT_PUBLIC_CHAT_ARTIFACT_CONTEXT === "true"
}

/**
 * Gates Duplicate and the atomic move into a working folder. Both need
 * endpoints that are only proposed (coordination entries FE-REQ-F4-1/2), so
 * the controls stay hidden until the server ships them.
 *
 * Set `NEXT_PUBLIC_ARTIFACT_COPY_MOVE=true` at build time to show them.
 */
export function artifactCopyMove(): boolean {
  return process.env.NEXT_PUBLIC_ARTIFACT_COPY_MOVE === "true"
}

/**
 * Gates the static HTML App preview (`StaticAppPreview`).
 *
 * Default OFF: no Page endpoint returns publication HTML yet, so nothing
 * mounts the preview in app routes. A mount site must also pass a freshly
 * authorized publication; this flag only keeps the component dark until then.
 */
export function staticAppPreview(): boolean {
  return process.env.NEXT_PUBLIC_STATIC_APP_PREVIEW === "true"
}

/**
 * Gates Document revert and proposal review (client for endpoints that
 * the backend has not shipped yet; see the F3 coordination requests).
 * Default OFF.
 */
export function documentReviewActions(): boolean {
  return process.env.NEXT_PUBLIC_DOCUMENT_REVIEW_ACTIONS === "true"
}

/**
 * Chat search "Files" tab (CH-25). There is no file-search endpoint yet; with
 * the flag on, the tab runs against a fixture client so the states can be
 * reviewed. Default OFF: the tab then says plainly that file search is not
 * available.
 */
export function chatSearchFilesFixtures(): boolean {
  return process.env.NEXT_PUBLIC_CHAT_SEARCH_FILES_FIXTURES === "true"
}

/**
 * Chat sidebar smart sections without a data source yet (CH-26: Mentions,
 * Threads, Saved, Drafts, Waiting for you, Review). Default OFF; with the flag
 * on they render from fixtures.
 */
export function chatSidebarSmartSections(): boolean {
  return process.env.NEXT_PUBLIC_CHAT_SIDEBAR_SMART_SECTIONS === "true"
}

/**
 * Chat sidebar view chips (Unreads, Agents running) and the "hold rows still
 * under the pointer" behaviour (CH-26). Both change live sidebar behaviour, so
 * default OFF.
 */
export function chatSidebarViews(): boolean {
  return process.env.NEXT_PUBLIC_CHAT_SIDEBAR_VIEWS === "true"
}

/**
 * Mounts the native Slides editor on `/pages/<slug>` for a Page the server
 * reports as `has_slides`. Default OFF: the page then behaves exactly as before.
 *
 * Mounting alone never writes. The server has Slides Read and Initialize only
 * (behind CREWSHIP_SLIDES_ENABLED); there is no save route, so editing stays a
 * local draft (coord FE-REQ-F5-1).
 */
export function slidesEditorMount(): boolean {
  return process.env.NEXT_PUBLIC_SLIDES_EDITOR === "true"
}

/**
 * Gates artifact project cards and the side viewer in chat (multi-screen
 * HTML projects with versions and anchored comments).
 *
 * Default OFF: the `/pages/{slug}/artifact` routes are still in review. Even
 * with the flag on, nothing renders until the server reports the feature
 * available for the workspace.
 */
export function chatArtifactProjects(): boolean {
  return process.env.NEXT_PUBLIC_CHAT_ARTIFACT_PROJECTS === "true"
}

/**
 * Gates the Craft edit-lease bar, agent proposals and local draft recovery
 * in chat. Default OFF: the native lease routes (#4374) are opt-in per Page.
 */
export function chatCraftLease(): boolean {
  return process.env.NEXT_PUBLIC_CHAT_CRAFT_LEASE === "true"
}

/**
 * Gates the Artifacts library at /artifacts: a gallery of versioned projects,
 * Word, Sheet, Slides and dashboards with their shared version and a project
 * history detail. It is also the single home (#5129): with it on, an old
 * /pages address opens its artifact at /artifacts/<id>. Default OFF;
 * /artifacts then sends saved links to /pages.
 */
export function artifactsLibrary(): boolean {
  return process.env.NEXT_PUBLIC_ARTIFACTS_LIBRARY === "true"
}

/**
 * Pages the library's All view on the server (`GET /api/v1/pages` filters,
 * sort, `limit`/`offset`, #4471) instead of filtering the whole list in the
 * browser. Only with the library itself on; views and filters the server
 * cannot express stay client-side. Default OFF.
 */
export function artifactsServerCatalog(): boolean {
  return artifactsLibrary() && process.env.NEXT_PUBLIC_ARTIFACTS_SERVER_CATALOG === "true"
}

/**
 * Runs Share, Access, folder settings, archive and bulk actions in the
 * Artifacts library against an in-browser mock of the agreed interface,
 * until the server serves `/pages/{slug}/access`, `/pages/bulk`, the
 * `comment` level and `default_audience`. Default OFF.
 */
export function artifactsSharingMock(): boolean {
  return process.env.NEXT_PUBLIC_ARTIFACTS_SHARING_MOCK === "true"
}

/** Inert live-data Dashboard previews. Opt-in at build time; no data requests while off. */
export function artifactDashboards(): boolean {
  return process.env.NEXT_PUBLIC_ARTIFACT_DASHBOARDS === "true"
}

/** Collaborative Design canvas. Default off. */
export function artifactsDesign(): boolean {
  return process.env.NEXT_PUBLIC_ARTIFACTS_DESIGN === "true"
}

/**
 * Prototype playback of linked Design screens (#4449). Default off. Only has
 * an effect together with `artifactsDesign()`; while off the editor offers no
 * link field and no Play mode, and stored links stay inert data.
 */
export function artifactsDesignPrototype(): boolean {
  return process.env.NEXT_PUBLIC_ARTIFACTS_DESIGN_PROTOTYPE === "true"
}

/**
 * Text style controls in Design Properties (#5161). Default off for one release:
 * a server from before #5161 refuses any Design whose layers carry text style,
 * so the controls only turn on once no rollback past that server is expected.
 * Stored text style is always drawn, whatever this flag says.
 */
export function artifactsDesignTextStyle(): boolean {
  return process.env.NEXT_PUBLIC_ARTIFACTS_DESIGN_TEXT_STYLE === "true"
}

/**
 * Hide and lock buttons in the Design Layers list (#5218). Default off: an
 * older server refuses the new `hidden`/`locked` fields, so the controls stay
 * off until every server that may serve a rollback accepts them. A document
 * that already carries them is drawn and edited correctly either way.
 */
export function artifactsDesignHideLock(): boolean {
  return process.env.NEXT_PUBLIC_ARTIFACTS_DESIGN_HIDE_LOCK === "true"
}

/**
 * Corner radius and stroke controls for Design rectangles and images
 * (#5219). Default off, for the same rollback reason as hide and lock: an
 * older server refuses `radius`, `stroke` and `strokeWidth`. Stored values
 * are drawn and exported either way.
 */
export function artifactsDesignShapeStyle(): boolean {
  return process.env.NEXT_PUBLIC_ARTIFACTS_DESIGN_SHAPE_STYLE === "true"
}

/**
 * "Export HTML" in the Design editor (#4449). Default off. Only has an effect
 * together with `artifactsDesign()`. The server export route itself follows the
 * Design workspace flag; this only hides the button.
 */
export function artifactsDesignExport(): boolean {
  return process.env.NEXT_PUBLIC_ARTIFACTS_DESIGN_EXPORT === "true"
}

/** Read-only Design System token preview for artifacts with `design-system.json`. Default off. */
export function artifactDesignSystem(): boolean {
  return process.env.NEXT_PUBLIC_ARTIFACT_DESIGN_SYSTEM === "true"
}

/** localStorage key of the per-browser Chat v5 preview opt-in. */
export const CHAT_V5_PREVIEW_KEY = "crewship.chatV5"

/**
 * Chat v5 (PRD chat, 2 Dec 2026): the new chat layout, thread and states.
 *
 * On when the build says so (`NEXT_PUBLIC_CHAT_V5=true`), or when this browser
 * opted into the preview: `?chat_v5=1` in the address stores the opt-in,
 * `?chat_v5=0` clears it. Storage can be blocked (private window, embedded
 * frame), so every read and write is guarded and a refusal means off.
 * Default OFF: with it off the chat behaves exactly as before.
 */
export function chatV5(): boolean {
  if (process.env.NEXT_PUBLIC_CHAT_V5 === "true") return true
  if (typeof window === "undefined") return false
  try {
    const param = new URLSearchParams(window.location.search).get("chat_v5")
    if (param === "1") window.localStorage.setItem(CHAT_V5_PREVIEW_KEY, "1")
    else if (param === "0") window.localStorage.removeItem(CHAT_V5_PREVIEW_KEY)
    return window.localStorage.getItem(CHAT_V5_PREVIEW_KEY) === "1"
  } catch {
    return false
  }
}
