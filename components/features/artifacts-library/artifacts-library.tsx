"use client"
import { useEffect, useMemo, useRef, useState } from "react"
import { useQuery } from "@tanstack/react-query"
import { toast } from "@/lib/toast"
import { ArrowLeft, ArrowUpDown, Bot, LayoutGrid, Library, List, Lock, Maximize2, Plus, Share2, Star, Table2 } from "lucide-react"
import { Button } from "@/components/ui/button"
import {
  DropdownMenu, DropdownMenuContent, DropdownMenuLabel, DropdownMenuRadioGroup, DropdownMenuRadioItem, DropdownMenuSeparator, DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu"
import { Segmented } from "@/components/ui/segmented"
import { StatusPill } from "@/components/ui/status-pill"
import { SubBar } from "@/components/layout/sub-bar"
import { SecondaryPanel } from "@/components/layout/secondary-panel"
import { QuietList, QuietRow, useQuietOpen } from "@/components/layout/quiet-row"
import { PageEmpty, PageError, PageLoading, PageNoResults } from "@/components/layout/page-state"
import { useEditorCodeAhead } from "@/hooks/use-editor-code-ahead"
import { usePageCatalogWindow, usePages, type PageCatalogFilter } from "@/hooks/use-pages"
import { usePageFolders } from "@/hooks/use-page-folders"
import { useSessionSafe } from "@/hooks/use-auth"
import { useTypedText } from "@/hooks/use-typed-text"
import { useUserPreference } from "@/hooks/use-user-preference"
import { formatRelativeShort } from "@/lib/time"
import { artifactsServerCatalog, artifactsSharingMock } from "@/lib/feature-flags"
import { cn } from "@/lib/utils"
import { readLocalDraft } from "@/components/features/chat/artifact-context/craft/local-draft"
import { creatableKinds } from "@/components/features/chat/artifact-context/new-artifact/artifact-kinds"
import { useArtifactCapabilities } from "@/components/features/chat/artifact-context/new-artifact/use-artifact-capabilities"
import { craftApplicationsOf, libraryItems, withLibraryState, type LibraryItem } from "./library-items"
import { sharingKeys, useSharingApi } from "./sharing/sharing-api"
import { BulkBar } from "./sharing/bulk-actions"
import {
  applyFilters, EMPTY_FILTERS, filtersFromParams, filtersToParams, groupItems, hiddenAsEmpty, inView, libraryTrail, serverCatalogParams, SERVER_PAGE_SIZE, sortItems, sharedNow, sharedText, versioned,
  type GroupKey, type LibraryFilters, type Personal, type SortKey, type TrailStep,
} from "./library-filter"
import { attentionItems, attentionReason } from "./attention"
import { LaterArtifactDetail, LaterFolderSettingsDialog, LaterNewArtifactDialog, LaterNewDocumentDialog, LaterShareDialog, useFetchLater } from "./later"
import { ArtifactFrame, NO_FRAME_CAPABILITIES } from "./frame"
import { kindAccent, kindOf, KINDS, kindText, uiKindCounts, type ArtifactKind } from "./kinds"
import { KindBadge, KindTile } from "./kind-tile"
import { creatableUiKinds, type LibraryCreationFlow } from "./library-home"
import { NewArtifactButton, NewArtifactGuide, newArtifactReasons, useNewArtifactPrefs } from "./new-artifact-button"
import { ArtifactLevelPanel, LibraryPanel } from "./library-panel"
import { KindThumb } from "./kind-thumb"
import { ContentPreview } from "./content-preview"
import { useArtifactAccess } from "./use-artifact-access"
import { useTryAgain } from "./use-try-again"
import { UnfinishedImportsNotice } from "./unfinished-imports-notice"

/** The server leaves archived and test-made Pages out unless asked (#4444); the Archive and Test items views need them. */
const CATALOG: PageCatalogFilter = { archived: "include", testItems: "include" }

/** While a dialog's code is on its way. */
const opening = <p role="status" className="fixed bottom-6 left-1/2 z-50 -translate-x-1/2 rounded-card border bg-background px-3 py-2 text-sm text-muted-foreground shadow-md">Loading…</p>
const notOpened = (what: string) => toast.error(`${what} could not be opened. Reload the page and try again.`)

const meta = (item: LibraryItem) => [item.ownerLabel, item.folder?.name, item.updatedAt ? formatRelativeShort(item.updatedAt.toISOString()) : null].filter(Boolean).join(" · ")

/** The Craft kinds a card asks a preview for. */
const PREVIEWED: ReadonlySet<ArtifactKind> = new Set(["sheet", "word", "pdf", "cad", "fig", "presentation"])

/** A picture of the content where there is one: a Sheet's first cells, an App's or a document's first page, a presentation's first slide, a drawing. An App shows without its code. Every other item shows its kind's drawing. */
function ItemThumb({ workspaceId, item, className }: { workspaceId: string; item: LibraryItem; className?: string }) {
  const { kind } = kindOf(item)
  const drawing = <KindThumb kind={kind} className="absolute inset-0 aspect-auto" />
  const source = { workspaceId, pageRef: item.pageId ? `@${item.pageId}` : item.slug, revision: item.updatedAt?.toISOString() }
  if (!item.empty && !item.roleOnly && (PREVIEWED.has(kind) || item.kind === "project" || item.kind === "dashboard" || item.kind === "page")) return <ContentPreview {...source} panels={item.kind === "page"} fallback={drawing} className={cn("aspect-[16/10]", className)} />
  return <KindThumb kind={kind} empty={item.empty} className={className} />
}

/** Recorded as created by an agent. Nothing is shown otherwise: a missing record is not "by a person". */
function AgentMark({ item }: { item: LibraryItem }) {
  return item.createdByAgent
    ? <span title="Created by an agent" className="inline-flex shrink-0"><Bot aria-hidden className="size-3.5 text-muted-foreground" /><span className="sr-only">Created by an agent</span></span> : null
}

/** The one state a card names; everything else stays in the item itself. */
function CardState({ item, drafts }: { item: LibraryItem; drafts?: ReadonlySet<string> }) {
  const reason = attentionReason(item, { drafts })
  if (reason) return <StatusPill tone="warn" label={reason === "draft" ? "Recovered draft" : reason === "failed" ? "Refresh failed" : "Stale data"} />
  if (item.archived) return <StatusPill tone="muted" label="Archived" />
  if (item.test) return <StatusPill tone="muted" label="Test" />
  const shared = versioned(item) ? sharedText(item) : null
  if (shared) return <span className="text-xs text-muted-foreground" title={item.private ? "Private: only the owner and workspace administrators can open it" : `People with access see version ${item.sharedVersion}`}>{shared}</span>
  return item.private ? <span title="Private"><Lock aria-hidden className="size-3.5 text-muted-foreground" /><span className="sr-only">Private</span></span> : null
}

function GalleryCard({ workspaceId, item, onOpen, drafts }: { workspaceId: string; item: LibraryItem; onOpen: () => void; drafts?: ReadonlySet<string> }) {
  return <li className="min-w-0">
    <button type="button" aria-label={`Open ${item.name}`} onClick={onOpen} data-library-item={item.slug}
      className="block h-full w-full min-w-0 overflow-hidden rounded-xl border bg-card text-left transition-[border-color,box-shadow,transform] hover:-translate-y-0.5 hover:border-foreground/20 hover:shadow-md focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-primary motion-reduce:transition-none motion-reduce:hover:translate-y-0">
      <ItemThumb workspaceId={workspaceId} item={item} />
      <span className="grid min-w-0 gap-1.5 border-t px-3 pb-3 pt-2.5">
        <span className="flex min-h-5 min-w-0 items-center gap-2.5">
          <h3 className="min-w-0 flex-1 truncate text-sm font-semibold">{item.name}</h3>
          <span className="flex shrink-0 items-center"><CardState item={item} drafts={drafts} /></span>
        </span>
        <span className="flex min-w-0 items-center gap-2">
          <KindBadge resolved={{ kind: kindOf(item).kind }} pill />
          <small className="min-w-0 flex-1 truncate text-xs text-muted-foreground">{meta(item)}</small>
          <AgentMark item={item} />
        </span>
      </span>
    </button>
  </li>
}

/** The kinds in this list, as one row of choices. */
function KindChips({ counts, kinds, onKinds }: { counts: readonly [ArtifactKind, number][]; kinds: readonly ArtifactKind[]; onKinds: (kinds: ArtifactKind[]) => void }) {
  const chip = "inline-flex h-8 shrink-0 items-center gap-1.5 rounded-full border px-3 text-sm text-muted-foreground hover:bg-accent hover:text-foreground aria-pressed:border-foreground aria-pressed:bg-foreground aria-pressed:text-background coarse:h-[44px]"
  return <div role="group" aria-label="Show kind" className="-mx-1 flex gap-1.5 overflow-x-auto px-1 py-0.5 [scrollbar-width:none]">
    <button type="button" className={chip} aria-pressed={!kinds.length} onClick={() => onKinds([])}>All</button>
    {counts.map(([kind]) => {
      const Icon = KINDS[kind].icon, on = kinds.length === 1 && kinds[0] === kind
      return <button key={kind} type="button" className={chip} aria-pressed={on} onClick={() => onKinds(on ? [] : [kind])}>
        <Icon aria-hidden className={cn("size-3.5", !on && kindAccent(kind).fg)} />{KINDS[kind].plural}
      </button>
    })}
  </div>
}

type Selection = { has: (slug: string) => boolean; toggle: (slug: string, range: boolean) => void; any: boolean }

/** What the list already names in its path, so a row does not say it again (rule 1). */
interface RowContext { kind: boolean; folder: boolean }

/** The row's short reason: the kind, then what needs the person or what is shared, then the folder. */
function rowReason(item: LibraryItem, drafts?: ReadonlySet<string>, context?: RowContext): string {
  const reason = attentionReason(item, { drafts })
  const state = reason === "draft" ? "Recovered draft" : reason === "failed" ? "Refresh failed" : reason === "stale" ? "Stale data"
    : versioned(item) ? sharedText(item) : null
  return [context?.kind ? kindOf(item).badge : kindText(kindOf(item)), state, item.private ? "Private" : null, item.createdByAgent ? "Created by an agent" : null, context?.folder ? null : item.folder?.name].filter(Boolean).join(" · ")
}

/**
 * One artifact as a quiet row (Harbor 4, rule 4): dot · name · kind and state ·
 * owner · time; the detail opens under the row with a preview, the facts and
 * Open (rule 6). It reads nothing beyond the list's own data.
 */
function ArtifactRow({ workspaceId, item, open, onToggle, onOpen, selection, favorite, onFavorite, drafts, context }: {
  workspaceId: string; item: LibraryItem; open: boolean; onToggle: () => void; onOpen: () => void; selection?: Selection
  favorite: boolean; onFavorite: () => void; drafts?: ReadonlySet<string>; context?: RowContext
}) {
  const [sharing, setSharing] = useState(false)
  const attention = attentionReason(item, { drafts }) !== null
  const facts: [string, React.ReactNode][] = [
    ["Version", versioned(item)
      ? sharedText(item) === null ? "—" : <StatusPill tone={sharedNow(item) ? "success" : "muted"} label={sharedText(item) ?? ""} />
      : "No versions"],
    ["Folder", item.folder?.name ?? "Unfiled"],
    ["Who can open", <>
      {item.private ? "Private" : "Everyone with access"}
      <Button type="button" variant="link" size="sm" className="h-auto p-0 text-xs" onClick={() => setSharing(true)}>Manage</Button>
    </>],
    ["Owner", item.ownerLabel ?? "Someone else"],
    ...(item.createdByAgent ? [["Created by", "An agent"] as [string, React.ReactNode]] : []),
  ]
  return <div data-library-item={item.slug}>
    <QuietRow id={item.slug} tone={attention ? "attention" : "neutral"} title={item.name} reason={rowReason(item, drafts, context) || undefined}
      who={item.ownerLabel ?? undefined} time={item.updatedAt ? formatRelativeShort(item.updatedAt.toISOString()) : undefined}
      open={open} onToggle={onToggle}
      select={selection ? { checked: selection.has(item.slug), shown: selection.any, label: `Select ${item.name}`, onToggle: range => selection.toggle(item.slug, range) } : undefined}>
      <div className="grid gap-3 pt-1 sm:grid-cols-[160px_1fr]">
        <ItemThumb workspaceId={workspaceId} item={item} className="rounded-card border" />
        <div className="grid min-w-0 content-start gap-2.5">
          <dl className="m-0 grid grid-cols-[6.5rem_1fr] gap-x-3 gap-y-1.5 text-xs">
            {facts.map(([term, value]) => <div key={term} className="contents">
              <dt className="text-muted-foreground">{term}</dt>
              <dd className="m-0 flex min-w-0 flex-wrap items-center gap-1.5">{value}</dd>
            </div>)}
          </dl>
          <div className="flex flex-wrap items-center gap-1.5">
            <Button type="button" size="sm" className="coarse:min-h-[44px]" onClick={onOpen} title="Open (Enter)"><Maximize2 aria-hidden />Open</Button>
            <Button type="button" size="sm" variant="outline" className="coarse:min-h-[44px]" onClick={() => setSharing(true)}><Share2 aria-hidden />Share</Button>
            <Button type="button" size="sm" variant="ghost" aria-pressed={favorite} className="coarse:min-h-[44px]" onClick={onFavorite}>
              <Star aria-hidden className={cn(favorite && "fill-current")} />{favorite ? "Starred" : "Star"}
            </Button>
          </div>
        </div>
      </div>
    </QuietRow>
    {sharing && <LaterShareDialog waiting={opening} onFailed={() => { setSharing(false); notOpened("Share") }} workspaceId={workspaceId} item={item} open onOpenChange={next => { if (!next) setSharing(false) }} />}
  </div>
}

function LibraryTable({ items, onOpen }: { items: LibraryItem[]; onOpen: (slug: string) => void }) {
  return <div className="overflow-x-auto rounded-card border bg-card">
    <table className="w-full text-sm">
      <thead className="bg-muted/50 text-left text-xs text-muted-foreground">
        <tr><th className="px-3 py-2 font-medium">Name</th><th className="px-3 py-2 font-medium">Kind</th><th className="px-3 py-2 font-medium">Shared</th><th className="px-3 py-2 font-medium">Folder</th><th className="px-3 py-2 font-medium">Updated</th></tr>
      </thead>
      <tbody>
        {items.map(item => <tr key={item.slug} className="border-t">
          <td className="max-w-[320px] px-3 py-2">
            <button type="button" data-library-item={item.slug}
              className="flex min-w-0 items-center gap-2 font-medium hover:underline" onClick={() => onOpen(item.slug)}>
              <KindTile kind={kindOf(item).kind} size="sm" neutral /><span className="truncate">{item.name}</span><AgentMark item={item} />
            </button>
          </td>
          <td className="px-3 py-2"><KindBadge resolved={kindOf(item)} neutral /></td>
          <td className="px-3 py-2 text-xs">{versioned(item) ? sharedNow(item) ? <span className="font-mono">v{item.sharedVersion}</span> : <span className="text-muted-foreground">{sharedText(item) ?? "—"}</span> : "—"}</td>
          <td className="max-w-[180px] truncate px-3 py-2 text-xs text-muted-foreground">{item.folder?.name ?? "—"}</td>
          <td className="whitespace-nowrap px-3 py-2 text-xs text-muted-foreground">{item.updatedAt ? formatRelativeShort(item.updatedAt.toISOString()) : "—"}</td>
        </tr>)}
      </tbody>
    </table>
  </div>
}

type Layout = "list" | "gallery" | "table"

interface RowState {
  workspaceId: string
  openId: string | null
  onToggle: (slug: string) => void
  favorites?: ReadonlySet<string>
  onFavorite: (slug: string) => void
  drafts?: ReadonlySet<string>
  context?: RowContext
}

/** List: quiet rows with the detail under the row. Gallery and Table open an artifact at once. */
function ItemsView({ items, layout, onOpen, selection, rows }: {
  items: LibraryItem[]; layout: Layout; onOpen: (slug: string) => void; selection?: Selection; rows: RowState
}) {
  if (layout === "table") return <LibraryTable items={items} onOpen={onOpen} />
  if (layout === "gallery") return <ul aria-label="Artifacts" className="grid grid-cols-[repeat(auto-fill,minmax(min(100%,230px),1fr))] gap-4">
    {items.map(entry => <GalleryCard key={entry.slug} workspaceId={rows.workspaceId} item={entry} drafts={rows.drafts} onOpen={() => onOpen(entry.slug)} />)}
  </ul>
  return <QuietList label="Artifacts">
    {items.map(entry => <ArtifactRow key={entry.slug} workspaceId={rows.workspaceId} item={entry} open={rows.openId === entry.slug} onToggle={() => rows.onToggle(entry.slug)}
      onOpen={() => onOpen(entry.slug)} selection={selection} favorite={rows.favorites?.has(entry.slug) ?? false} onFavorite={() => rows.onFavorite(entry.slug)} drafts={rows.drafts} context={rows.context} />)}
  </QuietList>
}

const SORTS: readonly [SortKey, string][] = [["updated", "Last edited"], ["name", "Name"], ["kind", "Kind"]]
const GROUPS: readonly [GroupKey, string][] = [["none", "None"], ["kind", "Kind"], ["folder", "Folder"]]

/** The layout over the list, and one menu with its order; never in the panel (Harbor 2 Display row). */
function DisplayRow({ count, sort, group, layout, onSort, onGroup, onLayout }: {
  count: number; sort: SortKey; group: GroupKey; layout: Layout
  onSort: (sort: SortKey) => void; onGroup: (group: GroupKey) => void; onLayout: (layout: Layout) => void
}) {
  return <div role="toolbar" aria-label="Display" className="flex min-w-0 items-center gap-2">
    <span className="mr-auto truncate text-xs tabular-nums text-muted-foreground">{count} {count === 1 ? "artifact" : "artifacts"}</span>
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button type="button" variant="ghost" size="icon-sm" aria-label="Sort and group" title="Sort and group" className="text-muted-foreground coarse:size-[44px]">
          <ArrowUpDown aria-hidden />
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end" className="min-w-44">
        <DropdownMenuLabel>Sort by</DropdownMenuLabel>
        <DropdownMenuRadioGroup aria-label="Sort by" value={sort} onValueChange={value => onSort(value as SortKey)}>
          {SORTS.map(([value, label]) => <DropdownMenuRadioItem key={value} value={value}>{label}</DropdownMenuRadioItem>)}
        </DropdownMenuRadioGroup>
        <DropdownMenuSeparator />
        <DropdownMenuLabel>Group by</DropdownMenuLabel>
        <DropdownMenuRadioGroup aria-label="Group by" value={group} onValueChange={value => onGroup(value as GroupKey)}>
          {GROUPS.map(([value, label]) => <DropdownMenuRadioItem key={value} value={value}>{label}</DropdownMenuRadioItem>)}
        </DropdownMenuRadioGroup>
      </DropdownMenuContent>
    </DropdownMenu>
    <Segmented<Layout> ariaLabel="View" value={layout} onChange={onLayout} options={[
      { value: "gallery", label: "", icon: LayoutGrid, ariaLabel: "Gallery" },
      { value: "list", label: "", icon: List, ariaLabel: "List" },
      { value: "table", label: "", icon: Table2, ariaLabel: "Table" },
    ]} />
  </div>
}

/** What a tidy-up view is, said where it is chosen; acting on it is a previewed bulk action. */
const VIEW_NOTE: Partial<Record<LibraryFilters["view"], string>> = {
  series: "Suggested clean-up: runs of the same thing with a number or date in the name. Select what you no longer need and archive it after a preview. Nothing is deleted.",
  test: "Made by tests and probes. Hidden from every other view; archive them after a preview. Nothing is deleted.",
  empty: "Nothing in these yet. Archive them after a preview; nothing is deleted.",
  archive: "Archived artifacts are hidden everywhere else. Select them to restore them, or to delete them permanently after a preview.",
}

interface LibraryKeys {
  detailOpen: boolean
  onBack: () => void
  /** The row whose detail is open; J and K move it, Enter on it opens the artifact, Escape closes it. */
  openRow: string | null
  onRow: (slug: string | null) => void
  onOpen: (slug: string) => void
}

/** The focusable control of an item: a quiet row's disclosure button, or the card or table button itself. */
const control = (node: HTMLElement | null | undefined) =>
  node?.matches("button") ? node : node?.querySelector<HTMLElement>("[data-slot=quiet-row] > button") ?? null

/**
 * J and K move between the items on screen and open each row's detail; Enter
 * on an open row opens the artifact; Escape closes the row, or leaves an
 * artifact. Keys meant for a field, a chord or an open dialog are left alone.
 */
function useLibraryKeys(root: React.RefObject<HTMLElement | null>, keys: LibraryKeys) {
  const latest = useRef(keys)
  useEffect(() => { latest.current = keys })
  useEffect(() => {
    const onKey = (event: KeyboardEvent) => {
      if (event.defaultPrevented || event.metaKey || event.ctrlKey || event.altKey) return
      const target = event.target as HTMLElement | null
      if (target?.closest?.("input, textarea, select, [contenteditable=''], [contenteditable=true], [role=dialog], [role=alertdialog]")) return
      if (document.querySelector("[role=dialog][data-state=open], [role=alertdialog][data-state=open], [role=menu][data-state=open]")) return
      const { detailOpen, onBack, openRow, onRow, onOpen } = latest.current
      if (event.key === "Escape" && detailOpen) { event.preventDefault(); onBack(); return }
      if (detailOpen) return
      const item = (slug: string) => root.current?.querySelector<HTMLElement>(`[data-library-item="${CSS.escape(slug)}"]`)
      if (event.key === "Escape" && openRow) {
        event.preventDefault()
        onRow(null)
        control(item(openRow))?.focus()
        return
      }
      if (event.key === "Enter" && openRow) {
        // On the open row's own button, Enter opens the artifact instead of closing the row.
        if (target !== control(item(openRow))) return
        event.preventDefault()
        onOpen(openRow)
        return
      }
      if (event.key !== "j" && event.key !== "k") return
      const items = [...(root.current?.querySelectorAll<HTMLElement>("[data-library-item]") ?? [])]
      if (!items.length) return
      event.preventDefault()
      let at = items.findIndex(entry => control(entry) === document.activeElement)
      if (at < 0 && openRow) at = items.findIndex(entry => entry.dataset.libraryItem === openRow)
      const next = at < 0 ? 0 : Math.min(items.length - 1, Math.max(0, at + (event.key === "j" ? 1 : -1)))
      control(items[next])?.focus()
      const slug = items[next].dataset.libraryItem
      // Only quiet rows have a detail; cards and table rows just take focus.
      if (slug && items[next].querySelector("[data-slot=quiet-row]")) onRow(slug)
    }
    window.addEventListener("keydown", onKey)
    return () => window.removeEventListener("keydown", onKey)
  }, [root])
}

interface ArtifactsLibraryProps {
  workspaceId: string
  /** The open artifact's immutable page ID, or null for the library. Kept in the URL by the route. */
  item: string | null
  /** A code version the address pins (`?version=N`, e.g. a shared-version link); the open project shows it instead of Latest. */
  version?: number
  /** `item` is a slug from a link made before IDs (or an item that has no ID). It never matches an ID. */
  bySlug?: boolean
  /** Opens an artifact by its ID; one without an ID opens by `slug`. Null returns to the list. */
  onSelect: (id: string | null, slug?: string) => void
  /** A slug link found its artifact: the route moves to the ID address. */
  onCanonical?: (id: string) => void
  /** Controlled filters, when the route keeps them in the URL; otherwise the library holds them. */
  filters?: LibraryFilters
  onFiltersChange?: (next: LibraryFilters) => void
  /** `?edit=1`: the open artifact shows its editor inside the frame. */
  edit?: boolean
  onEditChange?: (edit: boolean) => void
  /** `?clients=1`: the open App shows what clients sent. */
  clients?: boolean
  onClientsClose?: () => void
  /** Opens a list with these filters as a new entry (a crumb or ‹ from an open artifact); otherwise filters change in place. */
  onList?: (filters: LibraryFilters) => void
}

/**
 * The Artifacts library: one place for everything people and agents made —
 * projects, dashboards, panel Pages, Word, Sheet and Slides. The side panel
 * searches, filters and switches views; Home offers what can be made. Empty
 * items and repeated runs have their own views and are never deleted here.
 */
/** Generated page IDs: "c", a base36 time, then hex (internal/api/cuid.go). */
export function looksLikeArtifactId(address: string): boolean {
  return /^c[0-9a-z]{19,31}$/.test(address)
}

/** The filters without the search text, as one comparable value. */
const withoutSearch = (filters: LibraryFilters) => filtersToParams({ ...filters, q: "" }).toString()

export function ArtifactsLibrary({ workspaceId, item, version, bySlug, onSelect, onCanonical, filters: controlled, onFiltersChange, edit, onEditChange, clients, onClientsClose, onList }: ArtifactsLibraryProps) {
  const { pages, loading, error, refresh } = usePages(workspaceId, undefined, CATALOG)
  const tryAgain = useTryAgain(workspaceId, refresh)
  const { folders } = usePageFolders(workspaceId)
  const caps = useArtifactCapabilities(workspaceId)
  const canCreateDocs = creatableKinds(caps).some(kind => kind.key === "docs")
  const sharing = useSharingApi(workspaceId)
  // Archive, test origin and mock moves; re-read whenever a sharing write settles.
  const stateTick = useQuery({ queryKey: sharingKeys.state(workspaceId), queryFn: () => Date.now(), staleTime: Infinity }).data
  const items = useMemo(() => {
    const base = libraryItems(pages)
    return withLibraryState(base, sharing.libraryState(base))
  }, [pages, sharing, stateTick]) // eslint-disable-line react-hooks/exhaustive-deps -- stateTick is the re-read signal
  const [picked, setPicked] = useState<ReadonlySet<string>>(new Set())
  const [folderSettings, setFolderSettings] = useState<{ slug: string; name: string } | null>(null)
  const folderChoices = useMemo(() => folders.map(folder => ({ slug: folder.slug, name: folder.name })), [folders])
  const [own, setOwn] = useState<LibraryFilters>(EMPTY_FILTERS)
  const address = controlled ?? own
  const search = useTypedText<HTMLDivElement>(address.q, withoutSearch(address), () => controlled ? filtersFromParams(new URLSearchParams(window.location.search)).q : address.q)
  // The filters in force: the address with the text in the field, which may be ahead of it.
  const filters = useMemo(() => ({ ...address, q: search.text }), [address, search.text])
  const setFilters = (next: LibraryFilters) => { search.write(next.q, withoutSearch(next)); setOwn(next); onFiltersChange?.(next) }
  const [sort, setSort] = useState<SortKey>("updated")
  const [group, setGroup] = useState<GroupKey>("none")
  const [layout, setLayout] = useState<Layout>("gallery")
  const [newKind, setNewKind] = useState<LibraryCreationFlow | null | undefined>(undefined)
  const creatable = creatableKinds(caps).map(kind => kind.key)
  // The New artifact button: what this person can make, as UI kinds, and what they pinned and made last.
  const newEntries = creatableUiKinds(creatable, canCreateDocs)
  const newPrefs = useNewArtifactPrefs(workspaceId, newEntries.map(entry => entry.kind))
  const newReasons = newArtifactReasons(caps.craftModes ?? {}, {
    wordcraft: caps.words ?? caps.documents, gridcraft: caps.sheets,
    pdfcraft: caps.craftFiles?.pdfcraft === true, cadcraft: caps.craftFiles?.cadcraft === true, figcraft: caps.craftFiles?.figcraft === true, deckcraft: caps.craftFiles?.deckcraft === true,
  })
  const [newMenu, setNewMenu] = useState(false)
  // The main button opens the general dialog (Docs included) on the kind made last; the dialog can still switch kind.
  const [newDefault, setNewDefault] = useState<LibraryCreationFlow | undefined>(undefined)
  const startNew = (flow: LibraryCreationFlow, fromMain = false) => {
    if (fromMain) { setNewDefault(flow); setNewKind(null) } else setNewKind(flow)
  }
  // Per person, synced across devices: what they opened and what they starred. Never shared with others.
  const [recent, setRecent] = useUserPreference<{ slug: string; at: number }[]>(`artifacts.${workspaceId}.recentlyOpened`, [])
  const [favorites, setFavorites] = useUserPreference<string[]>(`artifacts.${workspaceId}.favorites`, [])
  // What this person made from New artifact: a blank Page they just created is still theirs to find.
  const [madeHere, setMadeHere] = useUserPreference<string[]>(`artifacts.${workspaceId}.created`, [])
  // A recovered Word draft lives only in this browser: read after mount, storage does not exist during prerender.
  const userId = useSessionSafe()?.data?.user?.id ?? ""
  const draftRefs = useMemo(() => items.filter(entry => entry.kind === "word" && entry.native && entry.pageId).map(entry => [entry.slug, "@" + entry.pageId] as const), [items])
  const [drafts, setDrafts] = useState<ReadonlySet<string>>(new Set())
  useEffect(() => {
    setDrafts(new Set(userId ? draftRefs.filter(([, ref]) => readLocalDraft(userId, workspaceId, ref)).map(([slug]) => slug) : []))
  }, [userId, workspaceId, draftRefs])
  const personal = useMemo<Personal>(() => ({
    drafts,
    opened: new Map(Array.isArray(recent) ? recent.filter(entry => typeof entry?.slug === "string" && Number.isFinite(entry?.at)).map(entry => [entry.slug, entry.at]) : []),
    favorites: new Set(Array.isArray(favorites) ? favorites.filter(slug => typeof slug === "string") : []),
    created: new Set(Array.isArray(madeHere) ? madeHere.filter(slug => typeof slug === "string") : []),
  }), [recent, favorites, madeHere, drafts])
  // Behind its own default-off flag, the All view is filtered, sorted and paged
  // by the server; the mock sharing store changes archive state the server cannot see.
  // A blank Page this person made here stays visible in All (hiddenAsEmpty);
  // the server's empty=exclude cannot see that list, so the browser keeps All
  // while such a Page exists rather than dropping it from the list and count.
  const keptBlank = items.some(entry => entry.empty && !hiddenAsEmpty(entry, personal))
  const serverParams = artifactsServerCatalog() && !artifactsSharingMock() && item === null && !keptBlank
    ? serverCatalogParams(filters, sort) : null
  const serverKey = serverParams?.toString() ?? null
  const [serverWindow, setServerWindow] = useState<{ key: string | null; page: number }>({ key: null, page: 0 })
  const serverPage = serverWindow.key === serverKey ? serverWindow.page : 0
  const catalogWindow = usePageCatalogWindow(workspaceId, serverParams, serverPage * SERVER_PAGE_SIZE, SERVER_PAGE_SIZE)
  const windowItems = useMemo(() => {
    const base = libraryItems(catalogWindow.pages, { keepOrder: true })
    return withLibraryState(base, sharing.libraryState(base))
  }, [catalogWindow.pages, sharing])
  // A write can shrink the total under the current offset (archive the only
  // item on the last page): move to the last page that still has rows.
  const lastServerPage = Math.max(0, Math.ceil(catalogWindow.total / SERVER_PAGE_SIZE) - 1)
  const pastEnd = serverParams !== null && !catalogWindow.loading && !catalogWindow.error && serverPage > lastServerPage
  useEffect(() => {
    if (pastEnd) setServerWindow({ key: serverKey, page: lastServerPage })
  }, [pastEnd, serverKey, lastServerPage])
  // An ID address matches the immutable ID first: an artifact that holds this ID always wins over
  // a slug. Only when no catalog artifact holds it is it read as an old slug address, /artifacts/<slug>
  // (G04), which then moves to that artifact's own ID address, so the address bar names what opened.
  // The catalog holds only what this person may open; anything else gets the same server answer below.
  // An address shaped like a generated ID never falls back to a slug: anyone may create a slug that
  // equals another artifact's ID, and a link to a deleted or unreachable artifact must not open theirs.
  const selected = item === null ? null : bySlug ? items.find(entry => entry.slug === item) ?? null
    : items.find(entry => entry.pageId === item) ?? (looksLikeArtifactId(item) ? null : items.find(entry => entry.slug === item) ?? null)
  // An open artifact has the line to itself; its own editor is all it needs.
  const editorCodeNow = useEditorCodeAhead(caps.editorCode, selected ? craftApplicationsOf([selected]) : item === null ? craftApplicationsOf(items) : null)
  const canonical = selected?.pageId && selected.pageId !== item ? selected.pageId : undefined
  useEffect(() => { if (canonical) onCanonical?.(canonical) }, [canonical]) // eslint-disable-line react-hooks/exhaustive-deps
  useFetchLater(!loading && item === null, item !== null)
  const dialogFailed = () => {
    setNewKind(undefined); setNewDefault(undefined)
    notOpened("New artifact")
  }
  const contentRef = useRef<HTMLDivElement>(null)
  const openedSlug = selected?.slug
  useEffect(() => {
    if (!openedSlug) return
    const rest = (Array.isArray(recent) ? recent : []).filter(entry => entry?.slug !== openedSlug)
    setRecent([{ slug: openedSlug, at: Date.now() }, ...rest].slice(0, 50))
  }, [openedSlug]) // eslint-disable-line react-hooks/exhaustive-deps -- one record per open, not per list change
  const toggleFavorite = (slug: string) => {
    const list = [...(personal.favorites ?? [])]
    setFavorites(list.includes(slug) ? list.filter(entry => entry !== slug) : [slug, ...list])
  }
  // A list row opens its detail under the row (Harbor 4, rule 4); Open there, Enter, a card or a table row opens the artifact.
  const rowOpen = useQuietOpen()
  const open = (slug: string) => {
    rowOpen.setOpenId(null)
    const opened = items.find(entry => entry.slug === slug), id = opened?.pageId
    for (const application of opened ? craftApplicationsOf([opened]) : []) editorCodeNow(application)
    if (id) onSelect(id); else onSelect(null, slug)
  }
  useLibraryKeys(contentRef, { detailOpen: item !== null, onBack: () => onSelect(null), openRow: rowOpen.openId, onRow: rowOpen.setOpenId, onOpen: open })
  // A selection and an open row belong to the list they were made in: a new view, folder, kind,
  // facet, search or server page is a new list.
  useEffect(() => { setPicked(new Set()); rowOpen.setOpenId(null) }, [filters.view, filters.folder, filters.kinds.join(","), filters.access.join(","), filters.version.join(","), filters.owners.join(","), filters.byAgent, filters.q, serverPage, item]) // eslint-disable-line react-hooks/exhaustive-deps
  // The path (Harbor 4, rule 2): Artifacts › view › folder › kind, every crumb a link to its level.
  const folderName = (slug: string) => folders.find(entry => entry.slug === slug)?.name
  const trail = libraryTrail(filters, folderName)
  const goList = (next: LibraryFilters) => {
    if (item === null) { setFilters(next); return }
    if (onList) onList(next)
    else { setFilters(next); onSelect(null) }
  }
  const crumbs = (steps: TrailStep[], here: boolean) => steps.map((step, index) => ({
    label: step.label,
    onClick: here && index === steps.length - 1 ? undefined : () => goList(step.filters),
  }))

  // The open artifact's frame owns the bar; the library's bar is only for lists.
  const subBar = item === null ? <SubBar icon={Library} title="Artifacts" ariaLabel="Artifacts" heading={false} path={crumbs(trail, true)}
    actions={<NewArtifactButton entries={newEntries} prefs={newPrefs} reasons={newReasons} onNew={startNew} open={newMenu} onOpenChange={setNewMenu} />} /> : null
  // Not in the catalog: ask the server why, so the frame can say signed out, no access or not there.
  const access = useArtifactAccess(workspaceId, item === null ? null : bySlug ? item : "@" + item, item !== null && !selected && !loading, Boolean(error))
  // Somebody taken out of the workspace is refused the catalog too: what the server says about the open
  // artifact comes before "could not be loaded", which would only offer to try again.
  const answered = item !== null && !selected && access !== "ok" && access !== "unknown"
  // The list the open artifact came from: its level in the panel and the crumbs before its name.
  const listItems = useMemo(() => {
    const filtered = applyFilters(items, filters, personal)
    return filters.view === "opened" && sort === "updated" ? filtered : sortItems(filtered, sort)
  }, [items, filters, personal, sort])
  const attention = useMemo(() => attentionItems(inView(items, "all", personal), { drafts }), [items, personal, drafts])

  const allArtifacts = <Button type="button" size="sm" variant="outline" className="coarse:min-h-[44px]" onClick={() => onSelect(null)}><ArrowLeft aria-hidden />All artifacts</Button>
  // The button that had the focus goes away; whatever comes in its place is inside this one.
  const focusContent = () => {
    const box = contentRef.current
    if (!box) return
    box.tabIndex = -1
    box.focus({ preventScroll: true })
    box.addEventListener("blur", () => box.removeAttribute("tabindex"), { once: true })
  }

  let content: React.ReactNode
  if (loading) content = <div aria-label="Loading artifacts"><PageLoading variant="cards" /></div>
  else if (error && !items.length && !answered) content = <PageError title="Artifacts could not be loaded" onRetry={tryAgain} retryLabel="Try again" />
  // /artifacts?item=<slug> moves to another page, /artifacts/<id>: an artifact drawn here would be
  // thrown away a moment later, with a click or a place in it.
  else if (bySlug && canonical && onCanonical) content = <div aria-label="Loading artifact"><PageLoading variant="cards" /></div>
  else if (item !== null) {
    content = selected ? <LaterArtifactDetail key={selected.slug} waiting={<div className="grid content-start"><div className="px-4 pt-4 md:px-6">{allArtifacts}</div><div aria-label="Loading artifact"><PageLoading variant="cards" /></div></div>}
      failed={retry => <PageError title="This artifact could not be opened" description="A part of the app did not load. Check the connection and try again." onRetry={() => { focusContent(); retry() }} retryLabel="Try again" actions={allArtifacts} />}
      workspaceId={workspaceId} item={selected} version={version} folders={folderChoices} onBack={() => onSelect(null)}
      trail={crumbs(trail, false).map(step => ({ label: step.label, onClick: step.onClick ?? (() => goList(filters)) }))}
      favorite={personal.favorites?.has(selected.slug) ?? false} onFavorite={() => toggleFavorite(selected.slug)} edit={edit} onEditChange={onEditChange} clients={clients} onClientsClose={onClientsClose} />
      : access === "loading" ? <div aria-label="Loading artifact"><PageLoading variant="cards" /></div>
        : access === "unknown" || access === "ok" || access === "chatfile" ? <div className="grid gap-2 p-4 text-sm md:p-6">
          <p>{access === "chatfile" ? "This file belongs to a chat. Open it from that chat." : "This artifact is not available."}</p>
          <div>{allArtifacts}</div>
        </div>
          : <ArtifactFrame name="" kind={{ kind: "app" }} caps={{ ...NO_FRAME_CAPABILITIES, access }} onHome={() => onSelect(null)}>{null}</ArtifactFrame>
  } else if (!inView(items, "all", personal).length && !VIEW_NOTE[filters.view]) {
    // Blank items are only hidden, never gone: say where they are.
    const blank = inView(items, "empty", personal).length
    const start = `Ask an agent in Chat to make an app or a document${newEntries.length ? ", or start a document here" : ""}.`
    content = <PageEmpty icon={Library} title="No artifacts yet"
      description={blank
        ? `${blank === 1 ? "1 blank item is" : `${blank} blank items are`} in Empty. ${start}`
        : start}
      primary={newEntries.length ? { label: "New artifact", icon: Plus, onClick: () => setNewKind(null) } : undefined}
      secondary={blank ? { label: `Show empty (${blank})`, onClick: () => setFilters({ ...EMPTY_FILTERS, view: "empty" }) } : undefined} />
  } else if (serverParams && catalogWindow.loading) {
    content = <div aria-label="Loading artifacts"><PageLoading variant="cards" /></div>
  } else if (serverParams && catalogWindow.error) {
    content = <PageError title="Artifacts could not be loaded" onRetry={tryAgain} retryLabel="Try again" />
  } else {
    const filtered = serverParams ? windowItems : applyFilters(items, filters, personal)
    // Recently opened keeps its own order until another sort is chosen; a server window keeps the server's.
    const shown = serverParams || filters.view === "opened" && sort === "updated" ? filtered : sortItems(filtered, sort)
    const total = serverParams ? catalogWindow.total : shown.length
    const first = serverPage * SERVER_PAGE_SIZE
    const chosen = shown.filter(entry => picked.has(entry.slug))
    const selection: Selection = {
      has: slug => picked.has(slug),
      any: picked.size > 0,
      toggle: slug => setPicked(prev => { const next = new Set(prev); if (next.has(slug)) next.delete(slug); else next.add(slug); return next }),
    }
    const rows: RowState = { workspaceId, openId: rowOpen.openId, onToggle: rowOpen.toggle, favorites: personal.favorites, onFavorite: toggleFavorite, drafts,
      context: { kind: filters.kinds.length === 1, folder: filters.folder !== null } }
    const note = VIEW_NOTE[filters.view]
    const kindCounts = uiKindCounts(applyFilters(items, { ...filters, kinds: [] }, personal))
    const groups = groupItems(shown, group)
    // The first-run guide to New artifact sits over All artifacts until dismissed (there is no Home).
    const guide = filters.view === "all" && filters.folder === null && !filters.kinds.length && !filters.q && newEntries.length > 0 && newPrefs.guide ? <NewArtifactGuide counts={kindCounts} available={newEntries.map(entry => entry.kind)}
      onPick={kind => setFilters({ ...filters, kinds: [kind] })} onDismiss={() => newPrefs.setGuide(false)} /> : null
    content = <div className="grid content-start gap-4">
      <h1 className="sr-only">{trail.map(step => step.label).join(" › ")}</h1>
      {guide}
      <DisplayRow count={total} sort={sort} group={group} layout={layout} onSort={setSort} onGroup={setGroup} onLayout={setLayout} />
      {(kindCounts.length > 1 || filters.kinds.length > 0) && <KindChips counts={kindCounts} kinds={filters.kinds} onKinds={kinds => setFilters({ ...filters, kinds })} />}
      {note && <div className="flex min-w-0 flex-wrap items-center gap-2 rounded-card border border-dashed p-3 text-sm text-muted-foreground">
        <span className="min-w-0 flex-[1_1_260px]">{note}</span>
        {shown.length > 0 && <Button type="button" size="sm" variant="outline" onClick={() => setPicked(new Set(shown.map(entry => entry.slug)))}>Select all {shown.length}</Button>}
      </div>}
      {/* Always mounted: the report of what failed must outlive the selection. What failed stays selected. */}
      <BulkBar workspaceId={workspaceId} selected={chosen} folders={folderChoices} archivedView={filters.view === "archive"}
        onClear={() => setPicked(new Set())} onDone={result => setPicked(new Set(result.items.filter(entry => !entry.ok).map(entry => entry.slug)))} />
      {shown.length === 0
        ? <PageNoResults onClear={() => setFilters({ ...EMPTY_FILTERS, view: filters.view })} />
        : groups.map(entry => <section key={entry.key} aria-label={entry.label || undefined} className="grid gap-2">
          {entry.label && <h2 className="text-sm font-semibold">{entry.label} <span className="ml-1 font-normal tabular-nums text-muted-foreground">{entry.items.length}</span></h2>}
          <ItemsView items={entry.items} layout={layout} onOpen={open} selection={layout === "list" ? selection : undefined} rows={rows} />
        </section>)}
      {serverParams && (total > SERVER_PAGE_SIZE || serverPage > 0) && <nav aria-label="Artifact pages" className="flex items-center justify-end gap-2 text-sm text-muted-foreground">
        <span className="tabular-nums">{shown.length ? `${first + 1}–${first + shown.length}` : "None"} of {total}</span>
        <Button type="button" size="sm" variant="outline" disabled={serverPage === 0} onClick={() => setServerWindow({ key: serverKey, page: serverPage - 1 })}>Previous</Button>
        <Button type="button" size="sm" variant="outline" disabled={first + SERVER_PAGE_SIZE >= total} onClick={() => setServerWindow({ key: serverKey, page: serverPage + 1 })}>Next</Button>
      </nav>}
    </div>
  }

  // An empty Sheet an import from chat left behind is labelled above the list (empty items are otherwise hidden).
  if (item === null && !loading && userId) content = <div className="grid content-start gap-3"><UnfinishedImportsNotice workspaceId={workspaceId} userId={userId} />{content}</div>
  return <div className="flex h-app-content min-h-0 flex-col bg-background">
    {subBar}
    <div className="@container relative flex min-h-0 flex-1 overflow-hidden">
      {!loading && !(error && !items.length) && <SecondaryPanel id="artifacts" label="Artifacts">
        {item !== null && selected
          ? <ArtifactLevelPanel item={selected} parent={trail[trail.length - 1].label} siblings={listItems} onBack={() => onSelect(null)} onOpen={open} />
          : <LibraryPanel items={items} folders={folders} filters={filters} searchField={search.field} personal={personal} attention={attention} onOpen={open}
            onFolderSettings={setFolderSettings}
            onFiltersChange={next => {
              setFilters(next)
              // The route drops ?item= with its own replace; a second navigation would race it.
              if (item !== null && !onFiltersChange) onSelect(null)
            }} />}
      </SecondaryPanel>}
      <div ref={contentRef} className={cn("min-w-0 flex-1", item !== null ? "flex min-h-0 flex-col overflow-hidden" : "overflow-y-auto")}>
        {item !== null
          ? <div className="flex min-h-0 flex-1 flex-col">{content}</div>
          : <div className="mx-auto flex w-full max-w-6xl flex-col p-4 md:p-6">{content}</div>}
      </div>
    </div>
    {folderSettings && <LaterFolderSettingsDialog waiting={opening} onFailed={() => { setFolderSettings(null); notOpened("Folder settings") }} workspaceId={workspaceId} folder={folderSettings} open onOpenChange={open => { if (!open) setFolderSettings(null) }} />}
    {/* A just-created artifact is not in the list yet. With its ID it opens at /artifacts/<id> at once: opening it by
        slug first mounted the editor (whose admission refreshes the session) right before the exported build reloaded
        the page as /artifacts/<id>, losing that refresh's cookies and signing the person out (#4902). */}
    {newKind === "docs" && <LaterNewDocumentDialog waiting={opening} onFailed={dialogFailed} workspaceId={workspaceId} docsOnly onClose={() => setNewKind(undefined)}
      onCreated={(slug, id) => {
        setNewKind(undefined)
        if (slug) setMadeHere([slug, ...(Array.isArray(madeHere) ? madeHere : []).filter(entry => entry !== slug)].slice(0, 50))
        refresh()
        if (id) onSelect(id)
        else if (slug) onSelect(null, slug)
      }} />}
    {newKind !== undefined && newKind !== "docs" && <LaterNewArtifactDialog waiting={opening} onFailed={dialogFailed} workspaceId={workspaceId} open onOpenChange={open => { if (!open) { setNewKind(undefined); setNewDefault(undefined) } }}
      defaultKind={newKind ?? newDefault} defaultFolderSlug={filters.folder || undefined}
      onCreated={(slug, id) => {
        setNewKind(undefined); setNewDefault(undefined)
        if (slug) setMadeHere([slug, ...(Array.isArray(madeHere) ? madeHere : []).filter(entry => entry !== slug)].slice(0, 50))
        refresh()
        if (id) onSelect(id)
        else if (slug) onSelect(null, slug)
      }} />}
  </div>
}
