import { LIBRARY_KINDS, repeatedSeries, type LibraryItem } from "./library-items"
import { needsAttention as attentionRule } from "./attention"
import { KIND_ORDER, KINDS, kindOf, type ArtifactKind } from "./kinds"

/** The places the panel offers. Empty, Clean up, Test items and Archive only show; changes go through a previewed bulk action, and only Archive offers deletion. */
export type LibraryView = "home" | "all" | "attention" | "opened" | "mine" | "favorites" | "empty" | "series" | "test" | "archive"

/** What only this person knows: when they last opened each item, what they starred and what they made here. Kept per user. */
export interface Personal {
  opened?: ReadonlyMap<string, number>
  favorites?: ReadonlySet<string>
  /** Slugs this person created from New artifact; a blank one of these is still theirs to find. */
  created?: ReadonlySet<string>
  /** Slugs with a recovered local draft in this browser (a Needs attention signal). */
  drafts?: ReadonlySet<string>
}

/**
 * Blank legacy storage stays out of the default views, but not a blank the
 * person made here and still owns: the library's own Page with panels starts
 * empty, and hiding it would lose what they just created. Ownership is the
 * server's (`reach` owner), so a slug another person now holds stays hidden.
 */
export const hiddenAsEmpty = (item: LibraryItem, personal: Personal = {}) =>
  item.empty && !(item.ownerLabel === "You" && personal.created?.has(item.slug) === true)

export type Access = "private" | "open"
export type VersionState = "shared" | "unshared" | "unversioned"

export interface LibraryFilters {
  view: LibraryView
  q: string
  /** UI kinds (kinds.ts), derived once by `kindOf` like every label, count and preview (#5152). */
  kinds: ArtifactKind[]
  access: Access[]
  version: VersionState[]
  owners: string[]
  /** Only what is recorded as created by an agent; the rest is of unknown origin, so there is no opposite. */
  byAgent?: boolean
  /** A folder slug, "" for Unfiled, or null for every folder. */
  folder: string | null
}

// Harbor 4 (rule 7): Artifacts has no home page; the section opens on All artifacts.
// "home" stays a known word so an old `?view=home` link lands there too.
export const EMPTY_FILTERS: LibraryFilters = { view: "all", q: "", kinds: [], access: [], version: [], owners: [], folder: null }

export type SortKey = "updated" | "name" | "kind"
export type GroupKey = "none" | "kind" | "folder"

/** Project, and Word or Sheet stored natively, carry a version head; only they can say what is shared. */
export const versioned = (item: LibraryItem) => item.projectBacked || item.native

/**
 * What a versioned item says about sharing, or null when the list does not
 * know: without a shared version, people may still have access through a crew,
 * a folder or a grant. A version keeps its mark after the artifact returned to
 * private. A private Word or Sheet only has a published preview, which need
 * not have been shared at all.
 */
export function sharedText(item: LibraryItem): string | null {
  if (item.private && (!item.sharedVersion || item.native)) return "Not shared"
  if (!item.sharedVersion) return null
  return `${item.private ? "Was shared" : "Shared"} v${item.sharedVersion}`
}
/** Others can open its shared version now. */
export const sharedNow = (item: LibraryItem) => Boolean(item.sharedVersion) && !item.private

/** Whether a shared version exists, as the server counts it; `sharedText` says who can open the item now. */
export function versionOf(item: LibraryItem): VersionState {
  if (!versioned(item)) return "unversioned"
  return item.sharedVersion ? "shared" : "unshared"
}

/** The fixed Needs attention rule (attention.ts): a recovered draft, a failed refresh, or stale data you own. Never "not shared". */
export const needsAttention = (item: LibraryItem, personal: Personal = {}) => attentionRule(item, { drafts: personal.drafts })

export const OWNER_NONE = "—"
const ownerKey = (item: LibraryItem) => item.ownerLabel ?? OWNER_NONE

export interface ParsedQuery {
  text: string
  kinds: ArtifactKind[]
  /** `kind:dashboard` (and the storage word `kind:page`): Apps that show data, next to any `kinds`. */
  dataApps?: true
  is: string[]
  owner: string[]
}

const word = (text: string) => text.toLowerCase().replace(/\s+/g, "")
/**
 * UI kinds by id, label and plural (`kind:apps`, `kind:design`). Older storage
 * words still work and land on the kind `kindOf` shows that storage as: a
 * project or a static app is an App (`kind:projects`). The UI words come last,
 * so `apps` means every App; `dashboard` and `page` narrow to Apps with data.
 */
const DATA_WORDS: ReadonlySet<string> = new Set(["dashboard", "dashboards", "page", "pages"])
const KIND_WORDS = new Map<string, ArtifactKind>([
  ...LIBRARY_KINDS.flatMap(({ kind, label, plural }) => {
    const shown = kindOf({ kind, native: kind === "word" || kind === "sheet" }).kind
    return [[kind, shown], [`${kind}s`, shown], [word(label), shown], [word(plural), shown]] as [string, ArtifactKind][]
  }),
  ...KIND_ORDER.flatMap(kind => [[kind, kind], [word(KINDS[kind].label), kind], [word(KINDS[kind].plural), kind]] as [string, ArtifactKind][]),
])
const uiKind = (item: LibraryItem): ArtifactKind => kindOf(item).kind

/** `kind:word is:private owner:you budget` — operators first-class, the rest is free text. */
export function parseQuery(q: string): ParsedQuery {
  const parsed: ParsedQuery = { text: "", kinds: [], is: [], owner: [] }
  const words: string[] = []
  for (const token of q.trim().split(/\s+/).filter(Boolean)) {
    const match = /^(kind|is|owner):(.+)$/i.exec(token)
    if (!match) { words.push(token); continue }
    const [, op, raw] = match
    const value = raw.toLowerCase()
    if (op.toLowerCase() === "kind") {
      const kind = KIND_WORDS.get(value)
      if (DATA_WORDS.has(value)) parsed.dataApps = true
      else if (kind) parsed.kinds.push(kind)
      else words.push(token)
    } else if (op.toLowerCase() === "is") parsed.is.push(value)
    else parsed.owner.push(value)
  }
  parsed.text = words.join(" ").toLowerCase()
  return parsed
}

function matchesIs(item: LibraryItem, is: string): boolean {
  switch (is) {
    case "private": return item.private
    case "shared": return versionOf(item) === "shared"
    case "unshared": case "draft": return versionOf(item) === "unshared"
    case "empty": return item.empty
    case "agent": return item.createdByAgent === true
    default: return true
  }
}

/** Every filter but the view; facet counts use it with their own facet left out. */
export function matches(item: LibraryItem, filters: LibraryFilters, skip?: "kinds" | "access" | "version" | "owners" | "agent"): boolean {
  const query = parseQuery(filters.q)
  if (query.text && !item.name.toLowerCase().includes(query.text) && !item.slug.toLowerCase().includes(query.text)) return false
  if ((query.kinds.length || query.dataApps) && !query.kinds.includes(uiKind(item)) && !(query.dataApps && kindOf(item).data)) return false
  if (!query.is.every(is => matchesIs(item, is))) return false
  if (query.owner.length && !query.owner.some(owner => (item.ownerLabel ?? "").toLowerCase().includes(owner))) return false
  if (skip !== "kinds" && filters.kinds.length && !filters.kinds.includes(uiKind(item))) return false
  if (skip !== "access" && filters.access.length && !filters.access.includes(item.private ? "private" : "open")) return false
  if (skip !== "version" && filters.version.length && !filters.version.includes(versionOf(item))) return false
  if (skip !== "owners" && filters.owners.length && !filters.owners.includes(ownerKey(item))) return false
  if (skip !== "agent" && filters.byAgent && !item.createdByAgent) return false
  if (filters.folder !== null && (item.folder?.slug ?? "") !== filters.folder) return false
  return true
}

/** What a view holds before filters: empty, test and archived items each only in their own view. */
export function inView(items: LibraryItem[], view: LibraryView, personal: Personal = {}): LibraryItem[] {
  const kept = items.filter(item => !item.archived)
  const live = kept.filter(item => !hiddenAsEmpty(item, personal) && !item.test)
  switch (view) {
    case "archive": return items.filter(item => item.archived)
    case "test": return kept.filter(item => item.test)
    case "empty": return kept.filter(item => item.empty && !item.test)
    case "series": return repeatedSeries(live).flatMap(series => series.items)
    case "attention": return live.filter(item => needsAttention(item, personal))
    case "mine": return live.filter(item => item.ownerLabel === "You")
    case "favorites": return live.filter(item => personal.favorites?.has(item.slug))
    case "opened": {
      const opened = personal.opened
      return opened ? live.filter(item => opened.has(item.slug)).sort((a, b) => opened.get(b.slug)! - opened.get(a.slug)!) : []
    }
    default: return live
  }
}

export function applyFilters(items: LibraryItem[], filters: LibraryFilters, personal: Personal = {}): LibraryItem[] {
  return inView(items, filters.view, personal).filter(item => matches(item, filters))
}

export function sortItems(items: LibraryItem[], sort: SortKey): LibraryItem[] {
  const byUpdated = (a: LibraryItem, b: LibraryItem) => (b.updatedAt?.getTime() ?? 0) - (a.updatedAt?.getTime() ?? 0)
  const kindRank = (item: LibraryItem) => KIND_ORDER.indexOf(uiKind(item))
  return [...items].sort(sort === "name" ? (a, b) => a.name.localeCompare(b.name) || byUpdated(a, b)
    : sort === "kind" ? (a, b) => kindRank(a) - kindRank(b) || byUpdated(a, b)
      : byUpdated)
}

export function groupItems(items: LibraryItem[], group: GroupKey): { key: string; label: string; items: LibraryItem[] }[] {
  if (group === "none") return [{ key: "all", label: "", items }]
  const groups = new Map<string, { key: string; label: string; items: LibraryItem[] }>()
  for (const item of items) {
    const key = group === "kind" ? uiKind(item) : item.folder?.slug ?? ""
    const label = group === "kind" ? KINDS[uiKind(item)].plural : item.folder?.name ?? "Unfiled"
    const entry = groups.get(key) ?? { key, label, items: [] }
    entry.items.push(item)
    groups.set(key, entry)
  }
  return [...groups.values()]
}

export interface FacetCounts {
  kinds: [ArtifactKind, number][]
  access: [Access, number][]
  version: [VersionState, number][]
  owners: [string, number][]
  byAgent: number
}

/** Counts over the view with every other facet applied, so a value's count is what choosing it would show. */
export function facetCounts(items: LibraryItem[], filters: LibraryFilters, personal: Personal = {}): FacetCounts {
  const base = inView(items, filters.view, personal)
  const count = <K extends string>(skip: "kinds" | "access" | "version" | "owners", key: (item: LibraryItem) => K) => {
    const counts = new Map<K, number>()
    for (const item of base) if (matches(item, filters, skip)) counts.set(key(item), (counts.get(key(item)) ?? 0) + 1)
    return counts
  }
  const kinds = count("kinds", uiKind)
  const access = count("access", item => (item.private ? "private" : "open") as Access)
  const version = count("version", versionOf)
  const owners = count("owners", ownerKey)
  return {
    kinds: KIND_ORDER.map(kind => [kind, kinds.get(kind) ?? 0] as [ArtifactKind, number]).filter(([kind, n]) => n > 0 || filters.kinds.includes(kind)),
    access: (["open", "private"] as const).map(key => [key, access.get(key) ?? 0] as [Access, number]),
    version: (["shared", "unshared", "unversioned"] as const).map(key => [key, version.get(key) ?? 0] as [VersionState, number]).filter(([key, n]) => n > 0 || filters.version.includes(key)),
    owners: [...owners.entries()].sort((a, b) => b[1] - a[1]),
    byAgent: base.filter(item => item.createdByAgent && matches(item, filters, "agent")).length,
  }
}

/** One server window of the All view (#4471). */
export const SERVER_PAGE_SIZE = 50

/**
 * The All view as `GET /api/v1/pages` parameters, or null when only the browser
 * can express it: another view, query operators, owner labels (the server
 * takes canonical owners, the panel shows names), or a kind filter or kind
 * sort: the server's `kind` is the storage kind, and UI kinds come from one
 * derivation (`kindOf`) in the browser (#5152). Archived and test items stay
 * out by the server's defaults, empty ones by `empty=exclude`, as in `inView`.
 */
export function serverCatalogParams(filters: LibraryFilters, sort: SortKey): URLSearchParams | null {
  if (filters.view !== "all" || filters.owners.length || filters.kinds.length || sort === "kind") return null
  const query = parseQuery(filters.q)
  if (query.kinds.length || query.dataApps || query.is.length || query.owner.length) return null
  const params = new URLSearchParams({ empty: "exclude", sort })
  if (query.text) params.set("q", query.text)
  if (filters.access.length) params.set("access", filters.access.join(","))
  if (filters.version.length) params.set("version", filters.version.join(","))
  if (filters.byAgent) params.set("created_by_agent", "only")
  if (filters.folder !== null) params.set("folder", filters.folder === "" ? UNFILED : filters.folder)
  return params
}

export const activeFacetCount = (filters: LibraryFilters) =>
  filters.kinds.length + filters.access.length + filters.version.length + filters.owners.length + (filters.byAgent ? 1 : 0) + (filters.folder !== null ? 1 : 0)

const VIEWS: readonly LibraryView[] = ["home", "all", "attention", "opened", "mine", "favorites", "empty", "series", "test", "archive"]
const UNFILED = "~unfiled"
const list = (value: string | null) => (value ? value.split(",").map(entry => entry.trim()).filter(Boolean) : [])

/** The filters as URL parameters, so a view survives reload and can be shared. Defaults are left out. */
export function filtersToParams(filters: LibraryFilters, params: URLSearchParams = new URLSearchParams()): URLSearchParams {
  const next = new URLSearchParams(params)
  for (const key of ["view", "q", "kind", "access", "version", "owner", "created_by", "folder"]) next.delete(key)
  if (filters.view !== EMPTY_FILTERS.view) next.set("view", filters.view)
  if (filters.q) next.set("q", filters.q)
  if (filters.kinds.length) next.set("kind", filters.kinds.join(","))
  if (filters.access.length) next.set("access", filters.access.join(","))
  if (filters.version.length) next.set("version", filters.version.join(","))
  if (filters.owners.length) next.set("owner", filters.owners.join(","))
  if (filters.byAgent) next.set("created_by", "agent")
  if (filters.folder !== null) next.set("folder", filters.folder === "" ? UNFILED : filters.folder)
  return next
}

/** Reads what `filtersToParams` wrote; an unknown value is dropped, never guessed. */
export function filtersFromParams(params: URLSearchParams | null | undefined): LibraryFilters {
  if (!params) return EMPTY_FILTERS
  const view = params.get("view") as LibraryView | null
  const folder = params.get("folder")
  const kinds = list(params.get("kind")).map(kind => kind.toLowerCase())
  // An old link to Dashboards alone keeps its narrower list, as a search the person can see and clear.
  const dashboards = kinds.length > 0 && kinds.every(kind => DATA_WORDS.has(kind))
  return {
    view: view && VIEWS.includes(view) && view !== "home" ? view : EMPTY_FILTERS.view,
    q: [dashboards ? "kind:dashboard" : "", params.get("q") ?? ""].filter(Boolean).join(" "),
    // A UI kind, or an older storage word for one (`kind=project` is Apps); duplicates fold.
    kinds: dashboards ? [] : [...new Set(kinds.flatMap(kind => { const shown = KIND_WORDS.get(kind); return shown ? [shown] : [] }))],
    access: list(params.get("access")).filter(access => access === "private" || access === "open") as Access[],
    version: list(params.get("version")).filter(version => version === "shared" || version === "unshared" || version === "unversioned") as VersionState[],
    owners: list(params.get("owner")),
    ...(params.get("created_by") === "agent" ? { byAgent: true } : {}),
    folder: folder === null ? null : folder === UNFILED ? "" : folder,
  }
}

/** What each view is called in the panel and in the path. */
export const VIEW_LABEL: Record<LibraryView, string> = {
  home: "All artifacts", all: "All artifacts", attention: "Needs attention", opened: "Recently opened", mine: "Mine",
  favorites: "Favorites", series: "Clean up", test: "Test items", empty: "Empty", archive: "Archive",
}

export interface TrailStep { label: string; filters: LibraryFilters }

/**
 * The path inside Artifacts (Harbor 4, rule 2): the view (left out for All
 * artifacts when something narrower follows), then the folder, then a single
 * kind. Each step carries the filters of its own level, so a crumb opens
 * exactly that list; the last step keeps everything set (search, facets).
 */
export function libraryTrail(filters: LibraryFilters, folderName: (slug: string) => string | undefined): TrailStep[] {
  const view = filters.view === "home" ? "all" : filters.view
  const steps: TrailStep[] = []
  const base: LibraryFilters = { ...EMPTY_FILTERS, view }
  if (view !== "all") steps.push({ label: VIEW_LABEL[view], filters: base })
  if (filters.folder !== null) steps.push({ label: filters.folder === "" ? "Unfiled" : folderName(filters.folder) ?? "Folder", filters: { ...base, folder: filters.folder } })
  if (filters.kinds.length === 1) steps.push({ label: KINDS[filters.kinds[0]].plural, filters: { ...base, folder: filters.folder, kinds: filters.kinds } })
  if (!steps.length) steps.push({ label: VIEW_LABEL.all, filters: base })
  steps[steps.length - 1] = { ...steps[steps.length - 1], filters }
  return steps
}
