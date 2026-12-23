import type { CraftApplicationId } from "@/hooks/use-documents-availability"
import type { PageFolderRef, PageView } from "@/hooks/use-pages"

/**
 * The kinds the library shows: each has a backend that stores and opens it.
 * These are the server's words; people see the kinds of kinds.ts, where a
 * dashboard and a legacy Page of panels are both an App.
 */
export type LibraryKind = "project" | "dashboard" | "page" | "word" | "sheet" | "slides" | "design" | "file"

/** Web things run in a sandbox; documents are Crafts or decks. */
export type LibraryFamily = "web" | "document"

/**
 * Storage kinds, labelled in the UI's words (kinds.ts): a project is a static
 * App, a dashboard and a legacy Page with panels an App. "Page" is never a label (#5132).
 */
export const LIBRARY_KINDS: { kind: LibraryKind; label: string; plural: string; family: LibraryFamily }[] = [
  { kind: "project", label: "Static app", plural: "Static apps", family: "web" },
  { kind: "dashboard", label: "App", plural: "Apps", family: "web" },
  { kind: "page", label: "App", plural: "Apps", family: "web" },
  { kind: "word", label: "Word", plural: "Word", family: "document" },
  { kind: "sheet", label: "Sheet", plural: "Sheets", family: "document" },
  { kind: "slides", label: "Slides", plural: "Slides", family: "document" },
  { kind: "design", label: "Design", plural: "Designs", family: "document" },
  { kind: "file", label: "File", plural: "Files", family: "document" },
]

export const kindLabel = (kind: LibraryKind) => LIBRARY_KINDS.find(entry => entry.kind === kind)!.label
export const kindFamily = (kind: LibraryKind) => LIBRARY_KINDS.find(entry => entry.kind === kind)!.family

export interface LibraryItem {
  slug: string
  /** The immutable Page id, when the server sent a valid one. */
  pageId?: string
  name: string
  kind: LibraryKind
  family: LibraryFamily
  /** The version readers see; null when the kind has no version head or nothing is shared. */
  sharedVersion: number | null
  /** A Word or Sheet with a version head is a native Craft and carries an edit lease. */
  native: boolean
  /** The Craft application of a file (pdfcraft, cadcraft, figcraft, deckcraft), which names its kind. */
  craftApp?: string
  /** An explicit server kind backed by the artifact VersionStore, never legacy panels. */
  projectBacked: boolean
  /** Nothing in it yet: no kind, no document, no panels. Hidden unless asked for. */
  empty: boolean
  private: boolean
  ownerLabel: string | null
  /** Unfiled is null; a server without folders sends nothing and that is null too. */
  folder: PageFolderRef | null
  updatedAt: Date | null
  /** Hidden from every view but Archive; nothing is deleted. */
  archived?: boolean
  /** Made by a test or probe (the server's `created_by_test`); only the Test items view shows it. */
  test?: boolean
  /** Recorded as created by an agent (the server's `created_by_agent`); absent means unknown. */
  createdByAgent?: boolean
  /** The Page's `pages_version`, which archive and folder moves are confirmed against. */
  pagesVersion?: number
  /** A published application exists; an App without one is Static. */
  hasApplication?: boolean
  /** The server's profile of the selected version (#5152): a design system is a Design library… */
  designSystem?: boolean
  /** …and a project that runs its own scripts is an App, never Static. */
  interactive?: boolean
  /** The server says the version this person may open declares data collections; an interactive one keeps the kind `project`. */
  hasData?: boolean
  /** The server says whether the caller may move it; undefined on a server that does not say. */
  canMove?: boolean
  /** The caller reaches it as its owner (`reach` has `owner`). */
  ownedByMe?: boolean
  /** A crew the caller belongs to owns it: the server lets its members manage access. A crew that owns only a panel does not count. */
  ownedByMyCrew?: boolean
  /** Reached only through the administrator's role: the server gives no preview of it, so none is asked for. */
  roleOnly?: boolean
  /** Panels whose last refresh failed, and panels past their freshness window, from the catalog rollup. */
  failedPanels?: number
  stalePanels?: number
}

/** The version head names projects, dashboards, slides, Word and Sheet; older storage names the rest. */
function kindOf(page: PageView): LibraryKind {
  if (page.artifactKind) return page.artifactKind
  if (page.hasWorkbook) return "sheet"
  if (page.hasSlides) return "slides"
  if (page.hasDocument) return "word"
  return "page"
}

/** The Craft application that opens an item, if one does. */
function craftApplicationOf(item: LibraryItem): CraftApplicationId | null {
  if (!item.native) return null
  if (item.kind === "word") return "wordcraft"
  if (item.kind === "sheet") return "gridcraft"
  return (["pdfcraft", "cadcraft", "figcraft", "deckcraft"] as const).find(app => app === item.craftApp) ?? null
}

/** The applications of these items, the open one's first and then as listed. */
export function craftApplicationsOf(items: readonly LibraryItem[], open: LibraryItem | null): CraftApplicationId[] {
  const found = [...(open ? [open] : []), ...items].map(craftApplicationOf)
  return [...new Set(found)].filter(app => app !== null)
}

/** Legacy storage with nothing to open: no typed kind, no Craft, no deck, no panel. */
function isEmpty(page: PageView): boolean {
  return !page.artifactKind && !page.hasWorkbook && !page.hasSlides && !page.hasDocument && page.tally.total === 0
}

/** A crew by name and the caller as You; another person's account id is not a name, so it is left out. */
function ownerOf(page: PageView): string | null {
  if (page.ownerRef?.startsWith("crew/")) return page.ownerLabel
  return page.reach?.includes("owner") ? "You" : null
}

/**
 * Every Page the caller can read, typed or not; `visibleItems` decides what the default views show.
 * `keepOrder` is for a server window, which is already sorted by the chosen key.
 */
export function libraryItems(pages: PageView[], options: { keepOrder?: boolean } = {}): LibraryItem[] {
  const items: LibraryItem[] = pages.map(page => {
    const kind = kindOf(page)
    const typedKind = page.artifactKind
    return {
      slug: page.slug, name: page.name, kind, family: kindFamily(kind),
      ...(page.immutablePageId ? { pageId: page.immutablePageId } : {}),
      sharedVersion: page.artifactSharedVersion ?? null,
      native: typedKind === "word" || typedKind === "sheet" || typedKind === "file",
      ...(page.nativeCraftApplication ? { craftApp: page.nativeCraftApplication } : {}),
      projectBacked: typedKind === "project" || typedKind === "dashboard" || typedKind === "slides" || typedKind === "design",
      empty: isEmpty(page),
      // Only the server's explicit classification; ownership or a missing folder is not privacy.
      private: page.privateAudience === true,
      ownerLabel: ownerOf(page),
      folder: page.folder ?? null,
      updatedAt: page.updatedAt,
      // The server's catalog flags, exactly as sent; nothing is inferred from the name.
      ...(page.archived ? { archived: true } : {}),
      ...(page.createdByTest ? { test: true } : {}),
      ...(page.createdByAgent ? { createdByAgent: true } : {}),
      ...(typeof page.pagesVersion === "number" ? { pagesVersion: page.pagesVersion } : {}),
      ...(page.hasApplication ? { hasApplication: true } : {}),
      ...(page.artifactProfile === "design_system" ? { designSystem: true } : {}),
      ...(page.artifactProfile === "interactive" ? { interactive: true } : {}),
      ...(page.artifactHasData ? { hasData: true } : {}),
      ...(page.canMove === undefined ? {} : { canMove: page.canMove }),
      ...(page.reach?.includes("owner") ? { ownedByMe: true } : {}),
      ...(page.ownerRef?.startsWith("crew/") && page.reach?.includes(`crew:${page.ownerRef.slice(5)}`) ? { ownedByMyCrew: true } : {}),
      ...(page.reach?.length && page.reach.every(path => path === "role") ? { roleOnly: true } : {}),
      ...(page.tally.failed > 0 ? { failedPanels: page.tally.failed } : {}),
      ...(page.tally.stale > 0 ? { stalePanels: page.tally.stale } : {}),
    }
  })
  if (options.keepOrder) return items
  // The server already orders by last edit; keep a stable newest-first order if it did not.
  return items.sort((a, b) => (b.updatedAt?.getTime() ?? 0) - (a.updatedAt?.getTime() ?? 0))
}

/** Archive, test origin and a pending move, from the server's fields or the sharing mock. */
/** A positive safe integer `?version=` pin, or undefined. */
export function versionPin(raw: string | null | undefined): number | undefined {
  const value = Number(raw)
  return raw && Number.isSafeInteger(value) && value > 0 ? value : undefined
}

/**
 * The Artifacts address of one project in a workspace, optionally pinned to a
 * version: what the API returns for create, share and restore (#4995) and
 * where an old /pages/<slug>?artifact=1 link moves.
 */
export function artifactsProjectHref(id: string, workspaceId: string, version?: number, edit?: boolean): string {
  const query = new URLSearchParams({ workspace_id: workspaceId })
  if (version !== undefined) query.set("version", String(version))
  if (edit) query.set("edit", "1")
  return `/artifacts/${encodeURIComponent(id)}?${query}`
}

/**
 * Whether the Artifacts frame opens this item as a versioned project: an App,
 * an App or Slides. Every one of them opens in the frame, in its kind's
 * view or, while that view's build switch is off, in the project's own
 * read-only view; never on Pages. A Design is a project too, but opens in
 * its canvas, read-only while Design is off.
 */
export function opensAsProject(item: Pick<LibraryItem, "projectBacked" | "kind">): boolean {
  return item.projectBacked && item.kind !== "design"
}

export function withLibraryState(items: LibraryItem[], state: {
  archived: ReadonlySet<string>; test: ReadonlySet<string>; deleted?: ReadonlySet<string>; moved?: ReadonlyMap<string, { slug: string; name: string } | null>
}): LibraryItem[] {
  return items.filter(item => !state.deleted?.has(item.slug)).map(item => {
    const moved = state.moved?.get(item.slug)
    const folder = moved === undefined ? item.folder : moved && { slug: moved.slug, name: moved.name, icon: null, color: null }
    return { ...item, folder, archived: state.archived.has(item.slug), test: state.test.has(item.slug) }
  })
}

/** The default views leave empty items out; the Empty view shows only them. Nothing is deleted. */
export function visibleItems(items: LibraryItem[], view: "default" | "empty" = "default"): LibraryItem[] {
  return items.filter(item => (view === "empty" ? item.empty : !item.empty))
}

export function kindCounts(items: LibraryItem[]): [LibraryKind, number][] {
  return LIBRARY_KINDS.map(({ kind }) => [kind, items.filter(item => item.kind === kind).length] as [LibraryKind, number]).filter(([, n]) => n > 0)
}

export interface ItemSeries {
  /** The shared name with the run marker taken off, e.g. "Smoke test". */
  stem: string
  kind: LibraryKind
  items: LibraryItem[]
}

/** A trailing run marker: "#12", "12", "run 4", "v3", "(2)", a date or a time stamp, a UUID or a long hex id, always set apart from the name: "Q3" keeps its 3. */
const RUN_MARKER = /(?:[\s_-]+(?:[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}|(?=[0-9a-f]*\d)[0-9a-f]{10,}|#?\d+|run\s*\d+|v\d+|\(\d+\)|\d{4}-\d{2}-\d{2}(?:[t\s_]\d{2}[:.]?\d{2}(?:[:.]?\d{2})?z?)?))+$/i

export function seriesStem(name: string): string {
  return name.trim().replace(RUN_MARKER, "").trim()
}

/**
 * Repeated runs of the same thing — "Smoke test 1 … Smoke test 9", or one
 * name made again and again — so the owner can tidy them up. Only a
 * suggestion for a view: it never archives or deletes, and a series needs
 * `min` items of one kind with one stem.
 */
export function repeatedSeries(items: LibraryItem[], min = 3): ItemSeries[] {
  const groups = new Map<string, ItemSeries>()
  for (const item of items) {
    const stem = seriesStem(item.name)
    if (!stem) continue
    const key = `${item.kind}\u0000${stem.toLowerCase()}`
    const group = groups.get(key) ?? { stem, kind: item.kind, items: [] }
    group.items.push(item)
    groups.set(key, group)
  }
  return [...groups.values()].filter(group => group.items.length >= min).sort((a, b) => b.items.length - a.items.length)
}
