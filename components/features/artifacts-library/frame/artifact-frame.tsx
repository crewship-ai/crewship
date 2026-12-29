"use client"

import * as React from "react"
import Link from "next/link"
import { ArrowLeft, ArrowUpRight, Bot, Check, ChevronRight, History, Info, Link2, MessageSquare, MoreHorizontal, Share2, X } from "lucide-react"
import { Button } from "@/components/ui/button"
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuShortcut, DropdownMenuSub, DropdownMenuSubContent, DropdownMenuSubTrigger, DropdownMenuTrigger } from "@/components/ui/dropdown-menu"
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover"
import { Segmented } from "@/components/ui/segmented"
import { StatusPill } from "@/components/ui/status-pill"
import { SubBar } from "@/components/layout/sub-bar"
import { useLayoutBreakpoint } from "@/hooks/use-layout-breakpoint"
import { cn } from "@/lib/utils"
import { KINDS, type ResolvedKind } from "../kinds"
import { KindTile } from "../kind-tile"
import { AccessGate } from "./access-gate"
import { AgentDrawer, agentModes } from "./agent-drawer"
import { CreateSurface, CreateSurfaceBody, CreateSurfaceFooter, CreateSurfaceHeader } from "@/components/layout/create-surface"
import { Input } from "@/components/ui/input"
import { copyToClipboard } from "@/lib/clipboard"
import { toast } from "@/lib/toast"
import { fullLink } from "@/lib/public-address"
import { FrameContext, type HeaderMenu, type HeaderRoom, type SectionMeta } from "./frame-context"
import { statusInfo, STATUS_INFO_ICON, type FrameStatus } from "./status"
import { COMMON_TABS, type FrameAction, type FrameCapabilities, type FrameLayout } from "./types"

/** One step of the path before the artifact's name (Harbor 4: every crumb a link to its level). */
export interface FrameCrumb { label: string; onClick: () => void }

/** The frame inside another page's panel (the chat): its header stays in the panel, and its layout follows the panel's width. */
export interface FramePanel {
  onClose: () => void
  /** It covers the page it was opened from, so closing is the way back. */
  covers?: boolean
  /** The artifact's own page in Artifacts. */
  openHref?: string
}

export interface ArtifactFrameProps {
  name: string
  kind: ResolvedKind
  /** The folder crumb; shown on desktop only. */
  folder?: string | null
  /** The path to the list it was opened from (view › folder › kind); replaces the folder crumb. */
  trail?: FrameCrumb[]
  caps: FrameCapabilities
  /** Back to the library (the Artifacts crumb, the gates). */
  onHome: () => void
  /** The stable address (/artifacts/<id>), for Copy link. */
  href?: string
  onShare?: () => void
  /** Real presence from the kind's backend; nothing when it has none. */
  presence?: React.ReactNode
  /** The Info tab: what the library knows about this item. */
  info?: React.ReactNode
  /** A line under the status popover (version, owner, lock rule). */
  statusFoot?: React.ReactNode
  /** Kind actions for the status popover (Review proposal, Retry…). */
  statusActions?: React.ReactNode
  signInHref?: string
  /** Opened on mount: e.g. "history" from a link. */
  defaultDrawer?: string | null
  /** Tests and stories pin the layout; the app follows the viewport. */
  layout?: FrameLayout
  /** Set by a host that shows the frame beside its own content. */
  panel?: FramePanel
  children: React.ReactNode
}

const COMMON_META: Record<(typeof COMMON_TABS)[number], { label: string; icon: typeof Bot }> = {
  agent: { label: "Agent", icon: Bot },
  comments: { label: "Comments", icon: MessageSquare },
  history: { label: "History", icon: History },
  info: { label: "Info", icon: Info },
}

/** A panel's layout by its own width: below 640 px the view and output controls no longer fit beside each other. */
export const panelLayout = (width: number): FrameLayout => width < 640 ? "phone" : width < 1024 ? "tablet" : "desktop"

function useFrameLayout(pinned: FrameLayout | undefined, panel: HTMLElement | null, inPanel: boolean): FrameLayout {
  const band = useLayoutBreakpoint()
  const [measured, setMeasured] = React.useState<FrameLayout>("phone")
  React.useLayoutEffect(() => {
    if (!panel) return
    const measure = () => { if (panel.clientWidth > 0) setMeasured(panelLayout(panel.clientWidth)) }
    measure()
    if (typeof ResizeObserver === "undefined") return
    const observer = new ResizeObserver(measure)
    observer.observe(panel)
    return () => observer.disconnect()
  }, [panel])
  if (pinned) return pinned
  if (inPanel) return measured
  return band === "phone" ? "phone" : band === "tablet" ? "tablet" : "desktop"
}

/** Touch controls are 44 px wide, so a touch row runs out of room sooner. */
const HEADER_ROOM = { fine: { full: 720, short: 520 }, coarse: { full: 1024, short: 600 } } as const
export const headerRoomFor = (width: number, touch: boolean): HeaderRoom => {
  const edges = HEADER_ROOM[touch ? "coarse" : "fine"]
  return width >= edges.full ? "full" : width >= edges.short ? "short" : "least"
}

/** Measured from the frame's own width, which is the header's: a docked list or a chat takes from both. */
function useHeaderRoom(frame: HTMLElement | null): HeaderRoom {
  const [room, setRoom] = React.useState<HeaderRoom>("full")
  React.useLayoutEffect(() => {
    if (!frame) return
    const touch = typeof window.matchMedia === "function" ? window.matchMedia("(pointer: coarse)") : null
    const measure = () => { if (frame.clientWidth > 0) setRoom(headerRoomFor(frame.clientWidth, touch?.matches === true)) }
    measure()
    touch?.addEventListener?.("change", measure)
    const observer = typeof ResizeObserver === "undefined" ? null : new ResizeObserver(measure)
    observer?.observe(frame)
    return () => { observer?.disconnect(); touch?.removeEventListener?.("change", measure) }
  }, [frame])
  return room
}

/** The chip and its popover: the one place that says who can do what right now. */
export function StatusChip({ status, actions, foot, compact }: { status: FrameStatus; actions?: React.ReactNode; foot?: React.ReactNode; compact?: boolean }) {
  const info = statusInfo(status)
  const Glyph = typeof info.icon === "string" ? null : info.icon
  const lead = info.icon === "spin"
    ? <span aria-hidden className="size-2.5 animate-spin rounded-full border-[1.5px] border-current border-r-transparent" />
    : Glyph ? <Glyph aria-hidden className="size-3" /> : undefined
  const pill = <StatusPill tone={info.tone} live={info.icon === "dot"} icon={lead} label={compact ? <span className="sr-only">{info.label}</span> : info.label} />
  return <Popover>
    <PopoverTrigger asChild>
      <button type="button" data-status={info.key} aria-label={`Status: ${info.label}`} title={info.detail} className="ml-1 inline-flex shrink-0 rounded-full focus-visible:outline-2 focus-visible:outline-primary coarse:min-h-[44px] coarse:items-center">
        {pill}
      </button>
    </PopoverTrigger>
    <PopoverContent align="start" className="w-[300px] p-3" aria-label="Status">
      <StatusPill tone={info.tone} live={info.icon === "dot"} icon={lead} label={info.label} />
      <p className="mt-2 text-sm text-muted-foreground">{info.detail}</p>
      {actions && <div className="mt-2.5 flex flex-wrap gap-1.5">{actions}</div>}
      {foot && <div className="mt-2.5 flex gap-1.5 border-t pt-2 text-xs text-muted-foreground"><STATUS_INFO_ICON aria-hidden className="mt-px size-3 shrink-0" /><span>{foot}</span></div>}
    </PopoverContent>
  </Popover>
}

/** What is open: its kind and name. The menu is the header's one "…", so the name itself does nothing. */
function FrameTitle({ name, kind, restricted, fill }: { name: string; kind: ResolvedKind; restricted?: boolean; /** Take the room the header has, not a share of the window. */ fill?: boolean }) {
  const label = restricted ? "Restricted artifact" : name
  return <span data-slot="frame-title" title={`${KINDS[kind.kind].label} · ${label}`} className={cn("inline-flex min-w-0 items-center gap-1.5 text-sm font-semibold text-foreground", fill ? "max-w-full" : "max-w-[44vw] md:max-w-[36vw]")}>
    <KindTile kind={kind.kind} size="sm" neutral /><span className="truncate">{label}</span>
  </span>
}

function MenuEntry({ action }: { action: FrameAction }) {
  const Icon = action.icon
  const body = <>
    {Icon ? <Icon aria-hidden className="mt-0.5" /> : <span className="w-4" />}
    <span className="grid min-w-0 flex-1">
      <span className="truncate">{action.label}</span>
      {(action.disabledReason ?? action.detail) && <small className="whitespace-normal text-xs text-muted-foreground">{action.disabledReason ?? action.detail}</small>}
    </span>
  </>
  return <>
    {action.separated && <DropdownMenuSeparator />}
    {action.items
      ? <DropdownMenuSub>
        <DropdownMenuSubTrigger data-action={action.id} className="gap-2 coarse:min-h-[44px]">{body}</DropdownMenuSubTrigger>
        <DropdownMenuSubContent className="max-h-80 w-56 overflow-y-auto">{action.items.map(item => <MenuEntry key={item.id} action={item} />)}</DropdownMenuSubContent>
      </DropdownMenuSub>
      : <DropdownMenuItem disabled={Boolean(action.disabledReason)} onSelect={action.onSelect} data-action={action.id}
        {...(action.checked === undefined ? {} : { role: "menuitemradio", "aria-checked": action.checked })}
        className={cn("items-start coarse:min-h-[44px] coarse:items-center", action.danger && !action.disabledReason && "text-destructive focus:text-destructive")}>
        {body}
        {action.checked && <Check aria-hidden className="mt-0.5" />}
        {action.shortcut && <DropdownMenuShortcut>{action.shortcut}</DropdownMenuShortcut>}
      </DropdownMenuItem>}
  </>
}

/** Every action that is not in the header row itself: one menu for every kind and every width. */
function FrameMenu({ name, actions }: { name: string; actions: FrameAction[] }) {
  if (!actions.length) return null
  return <DropdownMenu>
    <DropdownMenuTrigger asChild>
      <Button type="button" variant="ghost" size="icon-sm" aria-label={`${name}, artifact menu`} title="More" className="coarse:min-h-[44px] coarse:min-w-[44px]"><MoreHorizontal aria-hidden className="size-4" /></Button>
    </DropdownMenuTrigger>
    <DropdownMenuContent align="end" className="max-h-[70dvh] w-64 overflow-y-auto">{actions.map(action => <MenuEntry key={action.id} action={action} />)}</DropdownMenuContent>
  </DropdownMenu>
}

/**
 * The one frame every artifact kind opens in: one header row (Artifacts ›
 * folder › kind tile + name, then status, version, who is here, the kind's
 * tools, Comments, Agent, "…" and one Share), a stage that starts right
 * under it and runs edge to edge, and one right drawer. The name keeps its
 * room: a row too narrow for all of it moves the rest into "…" and a phone
 * keeps the name, "…" and Share. Slots float only for a kind's own editing tools. What shows
 * comes from `caps` and from the drawer sections the body mounts. See FRAME.md.
 */
export function ArtifactFrame({ name, kind, folder, trail, caps, onHome, href, onShare, presence, info, statusFoot, statusActions, signInHref, defaultDrawer = null, layout: pinned, panel, children }: ArtifactFrameProps) {
  const [panelNode, setPanelNode] = React.useState<HTMLElement | null>(null)
  const layout = useFrameLayout(pinned, panelNode, Boolean(panel))
  const phone = layout === "phone"
  const [frameNode, setFrameNode] = React.useState<HTMLElement | null>(null)
  const measuredRoom = useHeaderRoom(frameNode)
  const headerRoom: HeaderRoom = phone ? "least" : measuredRoom
  const short = headerRoom !== "full"
  const least = headerRoom === "least"
  const [sections, setSections] = React.useState<ReadonlyMap<string, SectionMeta>>(new Map())
  const [targets, setTargets] = React.useState<ReadonlyMap<string, HTMLElement>>(new Map())
  const [slotLayer, setSlotLayer] = React.useState<HTMLElement | null>(null)
  const [viewDock, setViewDock] = React.useState<HTMLElement | null>(null)
  const [outputDock, setOutputDock] = React.useState<HTMLElement | null>(null)
  const [versionDock, setVersionDock] = React.useState<HTMLElement | null>(null)
  const [toolsDock, setToolsDock] = React.useState<HTMLElement | null>(null)
  const [menus, setMenus] = React.useState<ReadonlyMap<string, HeaderMenu>>(new Map())
  const [drawer, setDrawer] = React.useState<string | null>(defaultDrawer)

  const registerMenu = React.useCallback((id: string, menu: HeaderMenu | null) => setMenus(prev => {
    const next = new Map(prev)
    if (menu) next.set(id, menu); else next.delete(id)
    return next
  }), [])

  const register = React.useCallback((meta: SectionMeta) => {
    setSections(prev => new Map(prev).set(meta.id, meta))
    return () => setSections(prev => { const next = new Map(prev); next.delete(meta.id); return next })
  }, [])
  // One stable ref callback per pane id, so a re-render never re-registers a target.
  const refs = React.useRef(new Map<string, (node: HTMLDivElement | null) => void>())
  const paneRef = React.useCallback((id: string) => {
    let ref = refs.current.get(id)
    if (!ref) {
      ref = (node: HTMLDivElement | null) => setTargets(prev => {
        if ((prev.get(id) ?? null) === node) return prev
        const next = new Map(prev)
        if (node) next.set(id, node); else next.delete(id)
        return next
      })
      refs.current.set(id, ref)
    }
    return ref
  }, [])

  const ok = caps.access === "ok"
  const registered = { propose: sections.has("agent:propose"), edit: sections.has("agent:edit") }
  const hasAgent = ok && agentModes(caps.agent ?? {}, registered).length > 0
  const kindTabs = [...sections.values()].filter(meta => !meta.hidden && !(COMMON_TABS as readonly string[]).includes(meta.id)).sort((a, b) => (a.order ?? 0) - (b.order ?? 0))
  const tabs: { id: string; label: string; icon?: typeof Bot }[] = ok ? [
    ...kindTabs,
    ...(hasAgent ? [{ id: "agent", ...COMMON_META.agent }] : []),
    ...(sections.has("comments") ? [{ id: "comments", ...COMMON_META.comments }] : []),
    ...(sections.has("history") ? [{ id: "history", ...COMMON_META.history }] : []),
    ...(info || sections.has("info") ? [{ id: "info", ...COMMON_META.info }] : []),
  ] : []
  const open = drawer && tabs.some(tab => tab.id === drawer) ? drawer : null
  const [infoSeen, setInfoSeen] = React.useState(false)
  React.useEffect(() => { if (open === "info") setInfoSeen(true) }, [open])
  const toggle = (tab: string) => setDrawer(current => (current === tab ? null : tab))

  const context = React.useMemo(() => ({
    layout, headerRoom, slotLayer, topDock: { view: viewDock, output: outputDock }, headerDock: { version: versionDock, tools: toolsDock }, registerMenu, sections, register, target: (id: string) => targets.get(id) ?? null, openDrawer: setDrawer, drawerTab: open, share: onShare,
  }), [layout, headerRoom, slotLayer, viewDock, outputDock, versionDock, toolsDock, registerMenu, sections, register, targets, open, onShare])

  const own = [...menus.values()].flatMap(menu => menu.actions)
  const ownComments = [...menus.values()].some(menu => menu.comments)
  const versionOpensHistory = [...menus.values()].some(menu => menu.history)
  // Over plain HTTP, or with the clipboard refused, the link is shown to copy by hand.
  const [linkToCopy, setLinkToCopy] = React.useState<string | null>(null)
  const copyLink = async (link: string) => {
    if (await copyToClipboard(link)) toast.success("Link copied")
    else setLinkToCopy(link)
  }
  // Everything the header row does not show. A short row leaves the drawer's tabs to the menu, so the name keeps its room.
  const actions: FrameAction[] = ok ? [
    ...(short || ownComments ? tabs.filter(tab => short ? tab.id !== "history" && tab.id !== "info" : tab.id === "comments").map(tab => ({ id: `tab-${tab.id}`, label: tab.id === "agent" ? "Ask an agent" : tab.label, icon: tab.icon, onSelect: () => setDrawer(tab.id) })) : []),
    ...own.map((action, index) => index === 0 && (short || ownComments) ? { ...action, separated: true } : action),
    ...(href ? [{ id: "copy-link", label: "Copy link", icon: Link2, separated: own.length > 0 || short || ownComments, onSelect: () => { void copyLink(fullLink(href)) } }] : []),
    ...(caps.actions ?? []).map((action, index) => index === 0 ? { ...action, separated: true } : action),
    ...(sections.has("history") ? [{ id: "history", label: "Version history", icon: History, onSelect: () => setDrawer("history"), separated: !(caps.actions?.length) }] : []),
    ...(tabs.some(tab => tab.id === "info") ? [{ id: "info", label: "Info", icon: Info, onSelect: () => setDrawer("info") }] : []),
  ] : []

  const chip = ok && caps.status ? <StatusChip status={caps.status} compact={short} actions={statusActions} foot={statusFoot} /> : null
  const title = <FrameTitle name={name} kind={kind} restricted={caps.access === "denied"} fill={Boolean(panel)} />
  const known = caps.access === "ok" || caps.access === "denied"
  const path: FrameCrumb[] = trail?.length && ok ? (layout === "desktop" ? trail : trail.slice(-1)) : [{ label: ok && folder && layout === "desktop" ? folder : "All artifacts", onClick: onHome }]
  const crumbs = <span className="flex min-w-0 items-center gap-1.5">
    {/* The way back on desktop and tablet: the path the artifact was opened from, or All artifacts. It gives way first, and a narrow bar leaves the room to the name: the Artifacts link in the top bar leads back there. A phone has its back button. */}
    {!phone && path.map((crumb, index) => <span key={`${crumb.label}-${index}`} className="hidden min-w-0 shrink-[9] items-center gap-1.5 @lg/bar:flex">
      <button type="button" onClick={crumb.onClick} data-slot="frame-crumb"
        className="max-w-[16rem] truncate rounded-sm font-normal text-muted-foreground hover:text-foreground hover:underline focus-visible:outline-2 focus-visible:outline-primary">
        {crumb.label}
      </button><ChevronRight aria-hidden className="size-3.5 shrink-0 text-muted-foreground-soft" />
    </span>)}
    {known ? title : <span className="font-semibold">Artifact</span>}
    {least && chip}
  </span>
  const headerButton = (id: string, label: string, Icon: typeof Bot) =>
    <Button key={id} type="button" variant="ghost" size="icon-sm" aria-label={label} title={label} aria-pressed={open === id} onClick={() => toggle(id)}
      className={cn("coarse:min-h-[44px] coarse:min-w-[44px]", open === id && "bg-primary/12 text-primary-hover")}>
      <Icon aria-hidden className="size-4" />
    </Button>
  const share = onShare && <Button type="button" size={short ? "icon-sm" : "sm"} aria-label="Share" title="Share" className="coarse:min-h-[44px] coarse:min-w-[44px]" onClick={onShare}>
    <Share2 aria-hidden />{!short && "Share"}
  </Button>
  const headerActions = !ok ? undefined : least ? <><FrameMenu name={name} actions={actions} />{share}</> : <>
    {chip}
    <div ref={setVersionDock} data-header-dock="version" className="flex shrink-0 items-center empty:hidden" />
    {!short && presence}
    <div ref={setToolsDock} data-header-dock="tools" className="flex shrink-0 items-center gap-0.5 empty:hidden" />
    {!short && kindTabs.map(tab => headerButton(tab.id, tab.label, tab.icon ?? Info))}
    {!short && sections.has("comments") && !ownComments && headerButton("comments", "Comments", MessageSquare)}
    {!short && hasAgent && headerButton("agent", "Agent", Bot)}
    {!short && sections.has("history") && !versionOpensHistory && headerButton("history", "History", History)}
    <FrameMenu name={name} actions={actions} />
    {share}
  </>

  const drawerClass = layout === "desktop" ? "w-[320px] shrink-0 border-l"
    : layout === "tablet" ? "absolute inset-y-0 right-0 z-30 w-[min(360px,100%)] border-l shadow-lg" : "absolute inset-0 z-30 w-full"

  const header = panel ? <header data-slot="frame-panel-header" className="@container/bar flex shrink-0 items-center gap-1 border-b px-2 py-1.5 coarse:min-h-[44px]">
    {panel.covers && <Button type="button" variant="ghost" size="icon-sm" aria-label="Back to chat" title="Back to chat" onClick={panel.onClose} className="coarse:min-h-[44px] coarse:min-w-[44px]"><ArrowLeft aria-hidden className="size-4" /></Button>}
    <div className="flex min-w-0 flex-1 items-center pl-1">{known ? title : <span className="font-semibold">Artifact</span>}{least && chip}</div>
    <div className="flex shrink-0 items-center gap-1">
      {headerActions}
      {panel.openHref && <Button asChild variant="ghost" size="icon-sm" className="coarse:min-h-[44px] coarse:min-w-[44px]">
        <Link href={panel.openHref} aria-label="Open in Artifacts" title="Open in Artifacts"><ArrowUpRight aria-hidden className="size-4" /></Link>
      </Button>}
      {!panel.covers && <Button type="button" variant="ghost" size="icon-sm" aria-label="Close viewer" title="Close viewer" onClick={panel.onClose} className="coarse:min-h-[44px] coarse:min-w-[44px]"><X aria-hidden className="size-4" /></Button>}
    </div>
  </header> : null

  const frame = <>
    {header ?? <SubBar title="Artifacts" ariaLabel="Artifact" section={crumbs} sectionText={caps.access === "denied" ? "Restricted artifact" : known ? name : "Artifact"} actions={headerActions}
      leading={phone ? <Button data-phone-item type="button" variant="ghost" size="icon-sm" aria-label="All artifacts" onClick={onHome} className="coarse:min-h-[44px] coarse:min-w-[44px]"><ArrowLeft aria-hidden className="size-4" /></Button> : undefined} />}
    <div ref={setFrameNode} data-artifact-frame={kind.kind} data-kind-mode={kind.mode} data-layout={layout} data-header-room={headerRoom} className="relative flex min-h-0 flex-1 overflow-hidden">
      <div data-artifact-stage className="relative flex min-h-0 min-w-0 flex-1 flex-col">
        <div className="flex min-h-0 flex-1 flex-col overflow-auto">
          {ok ? children : <AccessGate access={caps.access as Exclude<typeof caps.access, "ok">} onHome={onHome} signInHref={signInHref} />}
        </div>
        <div ref={setSlotLayer} data-slot-layer className="pointer-events-none absolute inset-0 z-10">
          {/* A phone's top row: view fills it and scrolls, output keeps the right end, off the content. */}
          {phone && <div data-slot-dock="top" className="absolute inset-x-2 top-2 z-10 flex items-start gap-1.5">
            <div ref={setViewDock} className="flex min-w-0 flex-1" />
            <div ref={setOutputDock} className="flex shrink-0 empty:hidden" />
          </div>}
        </div>
      </div>
      {ok && <aside aria-label={tabs.find(tab => tab.id === open)?.label ?? "Panel"} hidden={!open} data-drawer={open ?? ""}
        className={cn("flex min-h-0 flex-col bg-background", drawerClass, !open && "hidden")}>
        <div className="flex shrink-0 items-center gap-1.5 border-b py-2 pl-2.5 pr-2">
          <div className="min-w-0 flex-1 overflow-x-auto [scrollbar-width:none]">
            {open && <Segmented<string> ariaLabel="Panel" size="xs" value={open} onChange={setDrawer} options={tabs.map(tab => ({ value: tab.id, label: tab.label }))} />}
          </div>
          <Button type="button" variant="ghost" size="icon-sm" aria-label="Close panel" onClick={() => setDrawer(null)} className="coarse:min-h-[44px] coarse:min-w-[44px]"><X aria-hidden className="size-4" /></Button>
        </div>
        <div className="min-h-0 flex-1 overflow-y-auto">
          {hasAgent && <div hidden={open !== "agent"} data-pane="agent">
            <AgentDrawer open={open === "agent"} support={caps.agent ?? {}} canEdit={caps.canEdit} kindNoun={KINDS[kind.kind].noun} registered={registered}
              modeTarget={mode => paneRef(`agent:${mode}`)} />
          </div>}
          {[...sections.values()].filter(meta => !meta.hidden).map(meta => <div key={meta.id} ref={paneRef(meta.id)} hidden={open !== meta.id} data-pane={meta.id} />)}
          {/* Info mounts the first time it opens: its access list reads the server, which an open artifact must not do unasked. */}
          {info && infoSeen && !sections.has("info") && <div hidden={open !== "info"} data-pane="info">{info}</div>}
        </div>
      </aside>}
    </div>
  </>
  return <FrameContext.Provider value={context}>
    {panel ? <section ref={setPanelNode} aria-label="Artifact viewer" className="flex h-full w-full min-w-0 flex-col overflow-hidden bg-background">{frame}</section> : frame}
    <CreateSurface open={linkToCopy !== null} onOpenChange={next => { if (!next) setLinkToCopy(null) }} size="sm">
      <CreateSurfaceHeader icon={Link2} title="Copy link" description="This browser did not let the page copy it. Select the link and copy it." onClose={() => setLinkToCopy(null)} />
      <CreateSurfaceBody>
        <Input aria-label="Link to this artifact" readOnly value={linkToCopy ?? ""} onFocus={event => event.currentTarget.select()} />
      </CreateSurfaceBody>
      <CreateSurfaceFooter hint={null} onCancel={() => setLinkToCopy(null)} cancelLabel="Done" />
    </CreateSurface>
  </FrameContext.Provider>
}
