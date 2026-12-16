"use client"
import { AlertCircle, Archive, Clock, Copy, FlaskConical, Folder, FolderOpen, Inbox, Library, Settings2, Star, User } from "lucide-react"
import { PanelSpaces } from "@/components/layout/panel-spaces"
import { PanelLevelHeader, PanelLevelHeaderWithToggle, PanelShortList } from "@/components/layout/panel-level"
import {
  SidebarActiveChip, SidebarActiveChips, SidebarFilterButton, SidebarRow, SidebarSearch, SidebarSection, SidebarToolbar,
} from "@/components/layout/sidebar-kit"
import { SidebarFacetBlock, SidebarInlineFacet, useSidebarFacets } from "@/components/layout/sidebar-facets"
import type { PageFolderView } from "@/hooks/use-page-folders"
import { formatRelativeShort } from "@/lib/time"
import type { AttentionEntry } from "./attention"
import type { LibraryItem } from "./library-items"
import { KINDS, kindOf, type ArtifactKind } from "./kinds"
import { KindTile } from "./kind-tile"
import {
  activeFacetCount, EMPTY_FILTERS, facetCounts, inView, OWNER_NONE,
  type Access, type LibraryFilters, type LibraryView, type Personal, type VersionState,
} from "./library-filter"

const ACCESS_LABEL: Record<Access, string> = { open: "Everyone with access", private: "Private" }
const VERSION_LABEL: Record<VersionState, string> = { shared: "Shared version", unshared: "Not shared yet", unversioned: "No versions" }
const ownerText = (owner: string) => (owner === OWNER_NONE ? "Someone else" : owner)

/**
 * The places, first in the panel and on keys 1–5. There is no Home (Harbor 4,
 * rule 7): the section opens on All artifacts.
 */
type Spaces = "all" | "attention" | "opened" | "mine" | "favorites"
const SPACES = [
  { key: "all", label: "All artifacts", icon: Library },
  { key: "attention", label: "Needs attention", icon: AlertCircle },
  { key: "opened", label: "Recently opened", icon: Clock },
  { key: "mine", label: "Mine", icon: User },
  { key: "favorites", label: "Favorites", icon: Star },
] as const
const isSpace = (view: LibraryView): view is Spaces => SPACES.some(space => space.key === view)

/** Tidy-up views show only while they hold something (or are chosen, so they can be left). */
const TIDY = [
  { key: "series", label: "Clean up", icon: Copy },
  { key: "test", label: "Test items", icon: FlaskConical },
  { key: "empty", label: "Empty", icon: Inbox },
  { key: "archive", label: "Archive", icon: Archive },
] as const

const meta = (n: number) => <span className="shrink-0 text-micro tabular-nums text-muted-foreground">{n}</span>

function toggle<T extends string>(list: T[], value: T): T[] {
  return list.includes(value) ? list.filter(entry => entry !== value) : [...list, value]
}

// "home" is an old word for All artifacts (there is no Home any more).
const HIDDEN_VIEWS = new Set<LibraryView>(["home", "series", "test", "empty", "archive"])

/**
 * The Artifacts side panel, root level (Harbor 4): the section's name, search
 * and Filter, the places, a short Needs attention list, then Kinds and
 * Folders. Kinds and folders filter the list on the right; the panel never
 * lists the artifacts themselves (rule 3). Icons are neutral (rule 5).
 */
export function LibraryPanel({ items, folders, filters, personal, attention = [], onFiltersChange, onOpen, onFolderSettings }: {
  items: LibraryItem[]
  personal: Personal
  folders: PageFolderView[]
  filters: LibraryFilters
  /** What needs this person, for the short list (the same rule as the Needs attention view). */
  attention?: AttentionEntry[]
  onFiltersChange: (next: LibraryFilters) => void
  /** Opens one artifact (a row of the short list). */
  onOpen?: (slug: string) => void
  /** Folder settings for the folder in view. */
  onFolderSettings?: (folder: { slug: string; name: string }) => void
}) {
  const facets = useSidebarFacets()
  const set = (patch: Partial<LibraryFilters>) => onFiltersChange({ ...filters, ...patch })
  // A kind or folder counts what All artifacts holds; from a view of hidden items
  // (Clean up, Test items, Empty, Archive) it opens All artifacts with it.
  const narrow = (patch: Partial<LibraryFilters>) => set({ ...patch, ...(HIDDEN_VIEWS.has(filters.view) ? { view: "all" as const } : {}) })
  const counts = facetCounts(items, filters, personal)
  const viewCount = (view: LibraryView) => inView(items, view, personal).length
  const inAll = inView(items, "all", personal)
  const folderCount = (slug: string) => inAll.filter(item => (item.folder?.slug ?? "") === slug).length
  const kindCounts = (() => {
    const pool = filters.folder === null ? inAll : inAll.filter(item => (item.folder?.slug ?? "") === filters.folder)
    const map = new Map<ArtifactKind, number>()
    for (const item of pool) { const kind = kindOf(item).kind; map.set(kind, (map.get(kind) ?? 0) + 1) }
    return [...map.entries()]
  })()
  const unfiled = folderCount("")
  // The kinds have their own rows; the Filter count is what the block holds.
  const active = activeFacetCount(filters) - filters.kinds.length - (filters.folder !== null ? 1 : 0)

  const chips: { key: string; text: string; remove: () => void }[] = [
    ...filters.access.map(access => ({ key: `access:${access}`, text: `Who can open: ${ACCESS_LABEL[access]}`, remove: () => set({ access: toggle(filters.access, access) }) })),
    ...filters.version.map(version => ({ key: `version:${version}`, text: `Version: ${VERSION_LABEL[version]}`, remove: () => set({ version: toggle(filters.version, version) }) })),
    ...filters.owners.map(owner => ({ key: `owner:${owner}`, text: `Owner: ${ownerText(owner)}`, remove: () => set({ owners: toggle(filters.owners, owner) }) })),
  ]
  const folderInView = filters.folder ? folders.find(folder => folder.slug === filters.folder) : undefined

  return <div className="flex h-full min-h-0 flex-col">
    <PanelLevelHeader icon={Library} title="Artifacts" />
    <SidebarToolbar>
      <div className="min-w-0 flex-1">
        <SidebarSearch value={filters.q} onValueChange={q => narrow({ q })}
          placeholder="Search artifacts…" aria-label="Search artifacts" />
      </div>
      <SidebarFilterButton activeCount={active} {...facets.triggerProps}>Filter</SidebarFilterButton>
    </SidebarToolbar>

    <SidebarFacetBlock {...facets.blockProps} label="Filter artifacts" activeCount={active}
      onClear={() => onFiltersChange({ ...EMPTY_FILTERS, view: filters.view, q: filters.q, kinds: filters.kinds, folder: filters.folder })}>
      <SidebarInlineFacet label="Who can open" values={counts.access.map(([access, n]) => ({ value: access, label: ACCESS_LABEL[access], count: n }))}
        selected={filters.access} onToggle={access => narrow({ access: toggle(filters.access, access as Access) })} onClear={() => set({ access: [] })} />
      <SidebarInlineFacet label="Version" values={counts.version.map(([version, n]) => ({ value: version, label: VERSION_LABEL[version], count: n }))}
        selected={filters.version} onToggle={version => narrow({ version: toggle(filters.version, version as VersionState) })} onClear={() => set({ version: [] })} />
      {counts.owners.length > 0 && <SidebarInlineFacet label="Owner" values={counts.owners.map(([owner, n]) => ({ value: owner, label: ownerText(owner), count: n }))}
        selected={filters.owners} onToggle={owner => narrow({ owners: toggle(filters.owners, owner) })} onClear={() => set({ owners: [] })} />}
    </SidebarFacetBlock>

    <div className="min-h-0 flex-1 overflow-y-auto pb-2">
      <PanelSpaces<Spaces> label="Artifacts" value={isSpace(filters.view) ? filters.view : "all"}
        onChange={view => set({ view })}
        items={SPACES.map(space => ({ ...space, count: viewCount(space.key) }))} />

      {!facets.open && chips.length > 0 && <SidebarActiveChips className="pt-2">
        {chips.map(chip => <SidebarActiveChip key={chip.key} label={chip.text} onRemove={chip.remove}>{chip.text}</SidebarActiveChip>)}
      </SidebarActiveChips>}

      {/* Needs attention, as a short list: the list on the right does not repeat it. */}
      {attention.length > 0 && filters.view !== "attention" && <PanelShortList label="Needs attention" count={attention.length}
        onAll={() => set({ view: "attention" })}>
        {attention.slice(0, 3).map(entry => <SidebarRow key={entry.item.slug} onSelect={() => onOpen?.(entry.item.slug)} data-attention={entry.reason}>
          <span aria-hidden className="size-2 shrink-0 rounded-full bg-warn" />
          <span className="grid min-w-0 flex-1">
            <span className="truncate">{entry.title}</span>
            <small className="truncate text-micro text-muted-foreground">{entry.item.name}</small>
          </span>
        </SidebarRow>)}
      </PanelShortList>}

      {(kindCounts.length > 1 || filters.kinds.length > 0) && <SidebarSection label="Kinds" count={kindCounts.length}>
        {[...kindCounts].sort((a, b) => b[1] - a[1]).map(([kind, n]) => {
          const on = filters.kinds.length === 1 && filters.kinds[0] === kind
          return <SidebarRow key={kind} selected={on} aria-current={on ? "page" : undefined} data-kind={kind}
            onSelect={() => narrow({ kinds: on ? [] : [kind] })}>
            <KindTile kind={kind} size="sm" neutral className="size-3.5" />
            <span className="min-w-0 flex-1 truncate">{KINDS[kind].plural}</span>{meta(n)}
          </SidebarRow>
        })}
      </SidebarSection>}

      {(folders.length > 0 || unfiled > 0) && <SidebarSection label="Folders" count={folders.length || undefined}
        actions={folderInView && onFolderSettings ? <button type="button" aria-label="Folder settings" title={`${folderInView.name} settings`}
          onClick={() => onFolderSettings({ slug: folderInView.slug, name: folderInView.name })}
          className="kit-tap grid size-6 place-items-center rounded-md text-muted-foreground hover:bg-accent hover:text-foreground coarse:size-[44px]">
          <Settings2 aria-hidden className="size-3.5" />
        </button> : undefined}>
        {folders.map(folder => {
          const on = filters.folder === folder.slug
          const Icon = on ? FolderOpen : Folder
          return <SidebarRow key={folder.slug} selected={on} aria-current={on ? "page" : undefined}
            onSelect={() => narrow({ folder: on ? null : folder.slug })}>
            <Icon className="size-3.5 shrink-0 text-muted-foreground" aria-hidden />
            <span className="min-w-0 flex-1 truncate">{folder.name}</span>{meta(folderCount(folder.slug))}
          </SidebarRow>
        })}
        {folders.length > 0 && unfiled > 0 && <SidebarRow selected={filters.folder === ""} aria-current={filters.folder === "" ? "page" : undefined}
          onSelect={() => narrow({ folder: filters.folder === "" ? null : "" })}>
          <Folder className="size-3.5 shrink-0 text-muted-foreground-soft" aria-hidden />
          <span className="min-w-0 flex-1 truncate text-muted-foreground">Unfiled</span>{meta(unfiled)}
        </SidebarRow>}
      </SidebarSection>}

      {TIDY.some(entry => viewCount(entry.key) > 0 || filters.view === entry.key) && <SidebarSection label="Tidy up">
        {TIDY.filter(entry => viewCount(entry.key) > 0 || filters.view === entry.key).map(entry => {
          const on = filters.view === entry.key
          const Icon = entry.icon
          return <SidebarRow key={entry.key} selected={on} aria-current={on ? "page" : undefined} onSelect={() => set({ view: on ? "all" : entry.key })}>
            <Icon className="size-3.5 shrink-0 text-muted-foreground" aria-hidden />
            <span className="min-w-0 flex-1 truncate">{entry.label}</span>{meta(viewCount(entry.key))}
          </SidebarRow>
        })}
      </SidebarSection>}
    </div>
  </div>
}

/**
 * The open artifact as one level of the panel (Harbor 4, the Issues pattern):
 * "‹ <the list it came from>" and its name in one header, then that list's
 * artifacts, the open one marked, so the next one is one click away. The
 * list's own crumbs stay in the top bar; the facts stay in the frame's Info.
 */
export function ArtifactLevelPanel({ item, parent, siblings, onBack, onOpen }: {
  item: LibraryItem
  /** The list the artifact was opened from ("All artifacts", "Demo Lab", "Dashboards"). */
  parent: string
  /** That list, in its order. */
  siblings: LibraryItem[]
  onBack: () => void
  onOpen: (slug: string) => void
}) {
  const at = siblings.findIndex(entry => entry.slug === item.slug)
  return <div className="flex h-full min-h-0 flex-col" data-slot="artifact-level">
    <PanelLevelHeaderWithToggle parent={parent} onBack={onBack} leading={<KindTile kind={kindOf(item).kind} size="sm" neutral />} title={item.name} />
    <div className="min-h-0 flex-1 overflow-y-auto pb-2">
      <PanelShortList label={parent} count={siblings.length}>
        <nav aria-label={parent}>
          {siblings.map(entry => {
            const on = entry.slug === item.slug
            return <SidebarRow key={entry.slug} selected={on} aria-current={on ? "page" : undefined} onSelect={() => { if (!on) onOpen(entry.slug) }}>
              <KindTile kind={kindOf(entry).kind} size="sm" neutral className="size-3.5" />
              <span className="min-w-0 flex-1 truncate">{entry.name}</span>
              {entry.updatedAt && <span className="shrink-0 text-micro tabular-nums text-muted-foreground-soft">{formatRelativeShort(entry.updatedAt.toISOString())}</span>}
            </SidebarRow>
          })}
        </nav>
      </PanelShortList>
      {at < 0 && <p className="px-3 pt-2 text-label text-muted-foreground">Not in this list any more.</p>}
    </div>
  </div>
}
