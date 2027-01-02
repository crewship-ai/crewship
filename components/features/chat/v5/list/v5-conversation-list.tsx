"use client"

import { useEffect, useMemo, useState } from "react"
import { Bot, Hash, Lock, MailOpen, MessageSquare, Plus, Radio, Search, User } from "lucide-react"

import { AgentAvatar } from "@/components/ui/agent-avatar"
import { PanelLevelHeader, PanelShortList } from "@/components/layout/panel-level"
import { PanelSpaces } from "@/components/layout/panel-spaces"
import type { BreadcrumbItem } from "@/lib/store"
import {
  SidebarCollapseButton,
  SidebarFacet,
  SidebarFacetOption,
  SidebarFilterPopover,
  SidebarSearch,
  SidebarSection,
  SidebarToolbar,
  SIDEBAR_WIDTH_COLLAPSED,
} from "@/components/layout/sidebar-kit"
import { filterUnifiedConversationRows, useUnifiedConversations } from "@/components/features/conversations/unified-chat"
import { ConversationIcon, conversationTitle } from "@/components/features/conversations/conversation-identity"
import type { WorkspaceConversation } from "@/hooks/use-workspace-conversations"
import { CHAT_SCOPES, threadActivityAt } from "@/components/features/chat/chat-kind"
import { FavoriteButton, useChatFavorites } from "@/components/features/chat/chat-favorites"
import { ChatCrewPicker } from "@/components/features/chat/chat-crew-picker"
import { ChatSearchDialog, chatSearchKeyShortcuts, chatSearchShortcutLabel, useChatSearchHotkey } from "@/components/features/chat/search/chat-search-dialog"
import { useSidebarSessionSearch } from "@/components/features/chat/use-sidebar-session-search"
import { liveThreadIds, buildConversationRows, type Props as SidebarProps } from "@/components/features/chat/conversations-sidebar"
import type { ChatTreeAgent, ChatTreeThread } from "@/components/features/chat/chat-tree-data"
import { cn } from "@/lib/utils"

import { AGENT_STATUS_TEXT, agentStatus, liveSessions, serverThreadState, threadSubtitle, type V5AgentStatus, type V5ThreadState } from "./thread-status"
import { useRememberedSpace, type V5ListSpace } from "./use-remembered-space"
import { runHeldText } from "../composer/run-held"
import { useIsApple } from "../panel/shortcuts"

/** An agent as the v5 list shows it: the roster row plus the crew name when the page has it. */
export type V5ListAgent = ChatTreeAgent & { crew?: { name: string } | null }

export interface V5ConversationListProps extends Omit<SidebarProps, "agents" | "kindCounts" | "pickerSignal" | "onPickerHandled"> {
  agents: V5ListAgent[] | null
  /** Server-backed per-session states (asks, approval, interrupted). Without them a row shows its date. */
  threadStates?: Record<string, V5ThreadState | null>
  /**
   * The open chat's run, live: true shows "Working…" on its row, false takes
   * away a running the server reported earlier. Overrides `?states=1`.
   */
  sessionRunning?: Record<string, boolean>
  /** "New session" on the focused agent's card (N8). Defaults to `onStartConversation`. */
  onNewSession?: (agent: ChatTreeAgent) => void
  /** Desktop fold (L7). When true the list renders as a narrow rail with an expand button. */
  collapsed?: boolean
  /** Phone: the list is its own navigation step; rows are 44 px touch targets. */
  layout?: "desktop" | "phone"
  /**
   * Harbor 4 (rule 2): the path of the panel's level and the open chat
   * ("Agents › Scout › Collections plan"), every crumb a link to its level.
   * The page draws it in the top bar after the area.
   */
  onPathChange?: (path: BreadcrumbItem[]) => void
}

const PULSE = "agent-active-dot motion-reduce:[animation:none]"

function StatusDot({ status, className }: { status: V5AgentStatus; className?: string }) {
  if (status === "idle") return null
  return <span aria-hidden className={cn("absolute -bottom-0.5 -right-0.5 size-2.5 rounded-full ring-2 ring-sidebar", status === "running" ? cn("bg-primary", PULSE) : status === "error" || status === "held" ? "bg-destructive" : "bg-warn", className)} />
}

function Avatar({ agent, size, status }: { agent: ChatTreeAgent; size: "sm" | "lg"; status: V5AgentStatus }) {
  return <span className="relative shrink-0">
    <AgentAvatar seed={agent.avatar_seed || agent.slug || agent.id} style={agent.avatar_style} avatarUrl={agent.avatar_url} className={size === "lg" ? "size-9" : "size-6"} />
    <StatusDot status={status} />
  </span>
}

/**
 * The v5 conversation list (PRD 6.1, L1–L7): Channels · People · Agents, the
 * same space switch Inbox uses; Agents narrows to one focused agent and its
 * sessions. Channels and People list today's rooms and direct messages and
 * open them in today's room thread (R15).
 *
 * Data is exactly what `ConversationsSidebar` receives on the chat page, so
 * the page can swap one for the other. See README.md.
 */
export function V5ConversationList(props: V5ConversationListProps) {
  const chat = useUnifiedConversations()
  const stateKey = JSON.stringify(["chat-v5-list", chat?.workspaceId ?? "", chat?.userId ?? ""])
  return <ScopedList key={stateKey} {...props} stateKey={stateKey} />
}

function ScopedList({ stateKey, ...props }: V5ConversationListProps & { stateKey: string }) {
  const { agents, threadsByAgent, activeThreadId, draftConversation, onSelectThread, onStartConversation, onNewSession, scope, onScopeChange, collapsed, layout = "desktop" } = props
  const phone = layout === "phone"
  const chat = useUnifiedConversations()
  const [space, setSpace] = useRememberedSpace(chat?.workspaceId, chat?.userId)
  const [query, setQuery] = useState("")
  const [searchOpen, setSearchOpen] = useState(false)
  const [crewFilter, setCrewFilter] = useState<string | null>(null)
  const [unreadOnly, setUnreadOnly] = useState(false)
  const [liveOnly, setLiveOnly] = useState(false)
  // The root's Needs you list shows five; "All ›" shows the rest in place (there is no
  // Needs-you list level to open), so nothing waiting is hidden.
  const [needsAll, setNeedsAll] = useState(false)
  // Harbor 4: the panel is a stack. The sidebar opens the remembered place's
  // list (rule 7); "‹ Chat" goes up to the root with the places, what is
  // working now and what needs you.
  const [atRoot, setAtRoot] = useState(false)
  const previousScope = chat?.workspaceId && chat.userId
    ? JSON.stringify(["chat-sidebar", chat.workspaceId, chat.userId])
    : undefined
  const { favorites, toggle: toggleFavorite } = useChatFavorites(stateKey, previousScope)
  useChatSearchHotkey(() => setSearchOpen(true))
  const apple = useIsApple()
  const now = props.now ?? Date.now()

  const roster = useMemo(() => (agents ?? []).filter((a) => !a.expired_at), [agents])
  const rows = useMemo(() => buildConversationRows(roster, threadsByAgent), [roster, threadsByAgent])
  const live = useMemo(() => {
    const out = liveSessions(rows.map((r) => r.thread), liveThreadIds(rows))
    const override = props.sessionRunning
    if (!override || Object.keys(override).length === 0) return out
    const next = new Set(out)
    for (const [id, running] of Object.entries(override)) {
      if (running) next.add(id)
      else next.delete(id)
    }
    return next
  }, [rows, props.sessionRunning])
  // What the server reported per session, overridden by anything the page passes.
  const threadStates = useMemo(() => {
    const out: Record<string, V5ThreadState> = {}
    for (const r of rows) {
      const state = serverThreadState(r.thread)
      if (state) out[r.thread.id] = state
    }
    // A page value overrides the server's; null says "nothing waits on the
    // viewer any more" and clears an ask or approval (never an interruption).
    for (const [id, state] of Object.entries(props.threadStates ?? {})) {
      if (state) out[id] = state
      else if (out[id] && out[id].kind !== "interrupted" && out[id].kind !== "held") delete out[id]
    }
    return out
  }, [rows, props.threadStates])

  // The agent the open session belongs to is the focused one, unless the person chose otherwise.
  const activeAgentId = useMemo(() => {
    if (draftConversation) return draftConversation.agent.id
    if (!activeThreadId) return null
    return rows.find((r) => r.thread.id === activeThreadId)?.agent.id ?? null
  }, [rows, activeThreadId, draftConversation])
  const [focusedId, setFocusedId] = useState<string | null>(activeAgentId)
  useEffect(() => { if (activeAgentId) setFocusedId(activeAgentId) }, [activeAgentId])
  const focused = roster.find((a) => a.id === focusedId && (!crewFilter || a.crew_id === crewFilter)) ?? null

  const rooms: WorkspaceConversation[] = chat?.list.data?.pages.flatMap((page) => page.conversations) ?? []
  const people = filterUnifiedConversationRows(rooms, query, "people")
  const channels = filterUnifiedConversationRows(rooms, query, "rooms")
  const unreadOf = (list: WorkspaceConversation[]) => list.reduce((sum, r) => sum + (r.unread_count ?? 0), 0)
  const allPeople = filterUnifiedConversationRows(rooms, "", "people")
  const allChannels = filterUnifiedConversationRows(rooms, "", "rooms")
  // "N working" counts agents that are really working: a run held for a credential or budget is not.
  const running = roster.filter((a) => agentStatus(a.status, threadsByAgent[a.id] ?? [], threadStates) === "running").length
  const agentUnread = rows.reduce((sum, r) => sum + (r.thread.unread_count ?? 0), 0)

  const sessionSearch = useSidebarSessionSearch(chat?.workspaceId, focused ? [focused] : [], focused ? query : "", scope, { titlesOnly: true })
  const q = query.trim().toLowerCase()

  // The path for the top bar: what is open on the right, else the panel's level.
  const openRow = activeThreadId ? rows.find((r) => r.thread.id === activeThreadId) ?? null : null
  const openAgent = openRow?.agent ?? (draftConversation ? draftConversation.agent : null)
  const openRoom = chat?.selectedId ? rooms.find((r) => r.id === chat.selectedId) ?? null : null
  const onPathChange = props.onPathChange
  const pathKey = JSON.stringify([atRoot, space, focused?.id ?? null, focused?.name ?? null, openAgent?.id ?? null, openAgent?.name ?? null, openRow?.thread.title ?? null, Boolean(draftConversation), openRoom?.id ?? null, openRoom ? conversationTitle(openRoom) : null, openRoom?.is_direct ?? null])
  useEffect(() => {
    if (!onPathChange) return
    const toAgents = () => { setAtRoot(false); setSpace("agents"); setFocusedId(null); setQuery("") }
    const toAgent = (id: string) => () => { setAtRoot(false); setSpace("agents"); setFocusedId(id); setQuery("") }
    const toPlace = (place: V5ListSpace) => () => { setAtRoot(false); setSpace(place); setQuery("") }
    const PLACE: Record<V5ListSpace, string> = { channels: "Channels", people: "People", agents: "Agents" }
    let path: BreadcrumbItem[]
    if (openRoom) {
      const place: V5ListSpace = openRoom.is_direct ? "people" : "channels"
      path = [{ label: PLACE[place], onClick: toPlace(place) }]
    } else if (openAgent) {
      // The thread's own header names the session (with its privacy and
      // link), so the path stops at the agent (rule 1: each fact once).
      path = [{ label: "Agents", onClick: toAgents }, { label: openAgent.name, onClick: toAgent(openAgent.id) }]
    } else if (atRoot) {
      path = []
    } else if (space === "agents" && focused) {
      path = [{ label: "Agents", onClick: toAgents }, { label: focused.name, onClick: toAgent(focused.id) }]
    } else {
      path = [{ label: PLACE[space], onClick: toPlace(space) }]
    }
    onPathChange(path)
    // pathKey carries every value the path reads.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [pathKey, onPathChange])

  if (collapsed && !phone) {
    return <div className={cn("flex h-full flex-col items-center gap-1 py-2", SIDEBAR_WIDTH_COLLAPSED, props.className)}>
      {props.onToggleCollapse && <SidebarCollapseButton collapsed onToggle={props.onToggleCollapse} aria-label="Show conversations" title="Show conversations" />}
    </div>
  }

  // A space's unread count, read out as "n unread"; none at zero.
  const unread = (n: number) => (n ? <>{n}<span className="sr-only"> unread</span></> : undefined)
  const spaces = [
    { key: "channels" as const, label: "Channels", icon: Hash, count: unread(unreadOf(allChannels)) },
    { key: "people" as const, label: "People", icon: User, count: unread(unreadOf(allPeople)) },
    { key: "agents" as const, label: "Agents", icon: Bot, count: running ? `${running} working` : unread(agentUnread) },
  ]

  const rowTap = phone ? "min-h-9 coarse:min-h-[44px]" : "min-h-9"
  const selectSpace = (next: V5ListSpace) => { setSpace(next); setQuery(""); setAtRoot(false); if (next === "agents") setFocusedId(null) }

  function agentRow(agent: V5ListAgent) {
    const threads = threadsByAgent[agent.id] ?? []
    const status = agentStatus(agent.status, threads, threadStates)
    const unread = threads.reduce((sum, t) => sum + (t.unread_count ?? 0), 0)
    const sub = AGENT_STATUS_TEXT[status] || agent.crew?.name || agent.role_title || ""
    return <div key={agent.id} className="flex min-w-0 items-center px-1">
      <button type="button" data-agent-row={agent.id} onClick={() => { setFocusedId(agent.id); setQuery("") }} aria-label={`${agent.name}${sub ? `, ${sub}` : ""}${unread ? `, ${unread} unread` : ""}`}
        className={cn("kit-tap relative flex min-w-0 flex-1 items-center gap-2 rounded-md px-2 py-1 text-left hover:bg-foreground/[0.04]", rowTap, activeAgentId === agent.id && "bg-primary/10")}>
        <Avatar agent={agent} size="sm" status={status} />
        <span className="flex min-w-0 flex-1 flex-col">
          <span className="truncate type-nav text-foreground">{agent.name}</span>
          {sub && <span className={cn("truncate text-micro", status === "error" || status === "waiting" ? "text-chip-warn-fg" : "text-muted-foreground")}>{sub}</span>}
        </span>
        {status === "running" ? <span aria-hidden className={cn("size-2 rounded-full bg-primary", PULSE)} /> : unread > 0 ? <span aria-hidden className="size-2 rounded-full bg-primary" /> : null}
      </button>
      {!phone && <FavoriteButton name={agent.name} active={favorites.includes(`agent:${agent.id}`)} onClick={() => toggleFavorite(`agent:${agent.id}`)} />}
    </div>
  }

  function sessionRow(agent: ChatTreeAgent, thread: ChatTreeThread) {
    const sub = threadSubtitle(thread, { live: live.has(thread.id), state: threadStates?.[thread.id], now })
    const current = thread.id === activeThreadId
    return <button key={thread.id} type="button" aria-current={current ? "page" : undefined} onClick={() => onSelectThread(agent, thread)}
      className={cn("kit-tap relative mx-1 flex w-[calc(100%-0.5rem)] min-w-0 items-center gap-2 rounded-md px-2 py-1.5 text-left hover:bg-foreground/[0.04]", rowTap, current && "bg-primary/10 before:absolute before:inset-y-1 before:left-0 before:w-0.5 before:rounded-full before:bg-primary")}>
      <span className="flex min-w-0 flex-1 flex-col">
        <span className={cn("truncate type-nav", sub.unread ? "font-semibold text-foreground" : "text-foreground")}>{thread.title || "Untitled session"}</span>
        {sub.text && <span data-testid="session-subtitle" className={cn("truncate text-micro", sub.tone === "attention" ? "text-chip-warn-fg" : "text-muted-foreground")}>{sub.text}</span>}
      </span>
      {sub.pulse ? <span role="img" aria-label="Working" className={cn("size-2 shrink-0 rounded-full bg-primary", PULSE)} />
        : sub.unread ? <span role="img" aria-label="New reply" className="size-2 shrink-0 rounded-full bg-primary" /> : null}
    </button>
  }

  function roomRow(room: WorkspaceConversation) {
    const current = chat?.selectedId === room.id
    const isPrivateChannel = room.kind === "channel" && room.visibility === "private"
    const subtitle = room.is_direct ? "Direct message" : isPrivateChannel ? "Private channel" : room.kind === "channel" ? "Workspace channel" : "Group"
    return <div key={room.id} className="flex min-w-0 items-center px-1">
      <button type="button" aria-current={current ? "page" : undefined} onClick={() => { chat?.select(room.id); props.onUnifiedSelect?.() }}
        className={cn("kit-tap relative flex min-w-0 flex-1 items-center gap-2 rounded-md px-2 py-1 text-left hover:bg-foreground/[0.04]", rowTap, current && "bg-primary/10 before:absolute before:inset-y-1 before:left-0 before:w-0.5 before:rounded-full before:bg-primary")}>
        <ConversationIcon conversation={room} className="size-6 rounded-md" />
        <span className="flex min-w-0 flex-1 flex-col">
          <span className="flex min-w-0 items-center gap-1">
            <span className={cn("truncate type-nav", room.unread_count > 0 ? "font-semibold text-foreground" : "text-foreground")}>{conversationTitle(room)}</span>
            {isPrivateChannel && <Lock data-testid="private-channel-lock" aria-hidden className="size-3 shrink-0 text-muted-foreground" />}
          </span>
          <span className="truncate text-micro text-muted-foreground">{subtitle}</span>
        </span>
        {room.unread_count > 0 && <span className="text-micro tabular-nums text-primary-hover">{room.unread_count}<span className="sr-only"> unread</span></span>}
      </button>
      {!phone && <FavoriteButton name={conversationTitle(room)} active={favorites.includes(`room:${room.id}`)} onClick={() => toggleFavorite(`room:${room.id}`)} />}
    </div>
  }

  const roomList = (list: WorkspaceConversation[], empty: string) => {
    const pinned = list.filter((r) => favorites.includes(`room:${r.id}`))
    const rest = list.filter((r) => !favorites.includes(`room:${r.id}`))
    return <>
      {chat?.list.isPending && <p role="status" className="px-3 py-2 text-xs text-muted-foreground">Loading conversations…</p>}
      {chat?.list.error && <p role="alert" className="px-3 py-2 text-xs">Conversations could not be loaded. <button type="button" className="underline" onClick={() => { void chat.list.refetch() }}>Retry</button></p>}
      {pinned.length > 0 && <SidebarSection label="Favorites" count={pinned.length}>{pinned.map(roomRow)}</SidebarSection>}
      {rest.map(roomRow)}
      {!chat?.list.isPending && !chat?.list.error && list.length === 0 && <p className="px-3 py-2 text-xs text-muted-foreground">{query ? "No matching conversations." : empty}</p>}
      {chat?.list.hasNextPage && <button type="button" className="kit-tap px-3 py-1 text-label text-muted-foreground hover:text-foreground" disabled={chat.list.isFetchingNextPage} onClick={() => { void chat.list.fetchNextPage() }}>Load more conversations</button>}
    </>
  }

  let body: React.ReactNode
  if (space === "channels") body = roomList(channels, "No team spaces yet.")
  else if (space === "people") body = roomList(people, "No direct messages yet.")
  else if (focused) {
    const threads = threadsByAgent[focused.id] ?? []
    const base = q ? (sessionSearch.rows.length ? sessionSearch.rows.map((r) => r.thread) : threads.filter((t) => (t.title || "").toLowerCase().includes(q))) : threads
    const shown = base
      .filter((t) => !unreadOnly || (t.unread_count ?? 0) > 0 || t.id === activeThreadId)
      .filter((t) => !liveOnly || live.has(t.id) || t.id === activeThreadId)
      .slice().sort((a, b) => threadActivityAt(b) - threadActivityAt(a))
    const status = agentStatus(focused.status, threads, threadStates)
    const known = Object.hasOwn(threadsByAgent, focused.id)
    const total = props.totalsByAgent?.[focused.id] ?? threads.length
    const canChat = focused.current_user_can_chat !== false
    // 01: a working agent names the session it works on; otherwise its status, or its crew.
    const workingOn = status === "running" ? threads.find((t) => live.has(t.id) && t.title?.trim()) : undefined
    const heldState = status === "held" ? threads.map((t) => threadStates[t.id]).find((s) => s?.kind === "held") : undefined
    const focusedStatusText = heldState?.kind === "held" ? runHeldText(heldState.reason)
      : workingOn ? `Working on “${workingOn.title!.trim()}”` : AGENT_STATUS_TEXT[status] || focused.crew?.name || focused.role_title || "Agent"
    body = <>
      {/* The level header names the agent ("‹ Scout"); this line says what it does now. */}
      <p data-testid="focused-agent" className="flex min-w-0 items-center gap-1.5 px-3 pb-1 pt-2 text-label">
        <span data-testid="focused-agent-status" className={cn("flex min-w-0 items-center gap-1.5", status === "error" || status === "waiting" ? "text-chip-warn-fg" : "text-muted-foreground")}>
          {status === "running" && <span aria-hidden className={cn("size-1.5 shrink-0 rounded-full bg-primary", PULSE)} />}
          <span className="truncate">{focusedStatusText}</span>
        </span>
      </p>
      {canChat && <button type="button" onClick={() => (onNewSession ?? onStartConversation)(focused)} aria-label={`New session with ${focused.name}`}
        className={cn("kit-tap mx-3 mb-1 flex w-[calc(100%-1.5rem)] items-center justify-center gap-1.5 rounded-md border border-border text-label text-foreground hover:bg-accent", phone ? "min-h-8 coarse:min-h-[44px]" : "min-h-8")}>
        <Plus aria-hidden className="size-3.5" />New session
      </button>}
      {/* Searching or filtering shows how many of the agent's sessions match: "2 of 8". */}
      <SidebarSection label="Sessions" count={known ? (q || unreadOnly || liveOnly ? <span data-testid="sessions-count">{shown.length} of {Math.max(total, shown.length)}</span> : total) : undefined}>
        {draftConversation?.agent.id === focused.id && <div role="status" aria-current="page" className="mx-1 rounded-md bg-primary/10 px-2 py-1.5 type-nav">New session<span className="block text-micro text-muted-foreground">Starts when you send</span></div>}
        {props.threadErrors?.[focused.id] && <p role="alert" className="px-3 py-2 text-xs">Sessions unavailable. <button type="button" className="underline" onClick={props.onRetryThreads}>Retry</button></p>}
        {!props.threadsLoaded && <p role="status" className="px-3 py-2 text-xs text-muted-foreground">Loading sessions…</p>}
        {shown.map((t) => sessionRow(focused, t))}
        {q && sessionSearch.loading && <p role="status" className="px-3 py-1 text-label text-muted-foreground">Searching session titles…</p>}
        {props.threadsLoaded && known && !props.threadErrors?.[focused.id] && !shown.length && !(q && sessionSearch.loading) && !(draftConversation?.agent.id === focused.id && !q && !unreadOnly && !liveOnly) && <p className="px-3 py-2 text-xs text-muted-foreground">{q || unreadOnly || liveOnly ? "No matching sessions." : canChat ? "No sessions yet. Start one above." : "Ask your administrator for chat access."}</p>}
        {props.onShowAll && !q && (!known || total > threads.length) && <button type="button" className="kit-tap px-3 py-1 text-label text-muted-foreground hover:text-foreground" onClick={() => { void props.onShowAll?.(focused.id) }}>Load older sessions</button>}
      </SidebarSection>
    </>
  } else {
    const matching = roster
      .filter((a) => !crewFilter || a.crew_id === crewFilter)
      .filter((a) => !q || a.name.toLowerCase().includes(q))
      .filter((a) => !liveOnly || (a.status ?? "").toUpperCase() === "RUNNING")
      .filter((a) => !unreadOnly || (threadsByAgent[a.id] ?? []).some((t) => (t.unread_count ?? 0) > 0))
    const pinned = matching.filter((a) => favorites.includes(`agent:${a.id}`))
    const rest = matching.filter((a) => !favorites.includes(`agent:${a.id}`))
    body = <>
      {props.loadError && <p role="alert" className="px-3 py-2 text-xs">Agents could not be loaded. <button type="button" className="underline" onClick={props.onRetryRoster}>Retry</button></p>}
      {pinned.length > 0 && <SidebarSection label="Favorites" count={pinned.length}>{pinned.map(agentRow)}</SidebarSection>}
      {/* The level header already says "Agents 9" (rule 1): the list needs a
          heading only to set itself apart from Favorites. */}
      <SidebarSection label={pinned.length > 0 ? "All agents" : ""} count={pinned.length > 0 ? rest.length : undefined} headerClassName={pinned.length > 0 ? undefined : "hidden"}>
        {rest.map(agentRow)}
        {!!agents && !props.loadError && matching.length === 0 && <p className="px-3 py-2 text-xs text-muted-foreground">No matching agents.</p>}
      </SidebarSection>
    </>
  }

  function backToAgents() {
    const from = focused?.id
    setFocusedId(null)
    setQuery("")
    // Keyboard: land on the agent the person came from.
    if (from && typeof window !== "undefined") requestAnimationFrame(() => document.querySelector<HTMLElement>(`[data-agent-row="${CSS.escape(from)}"]`)?.focus())
  }
  const onListKeyDown = (e: React.KeyboardEvent) => {
    if (atRoot || e.defaultPrevented) return
    const back = (e.key === "Escape" && !query && !e.altKey && !e.metaKey && !e.ctrlKey) || (e.key === "ArrowLeft" && e.altKey && !e.metaKey && !e.ctrlKey)
    if (!back) return
    const target = e.target as HTMLElement
    // Esc inside an open menu, popover or the Filter panel is theirs.
    // (Its open trigger too: Esc there closes the panel, it does not leave the level.)
    if (target.closest("[role=menu],[role=dialog],[role=listbox],[data-slot=filter-panel],[data-radix-popper-content-wrapper],[aria-haspopup][aria-expanded=true]")) return
    // Alt+← in a text field moves by word; it is not a way back.
    if (e.key === "ArrowLeft" && (target.closest("input,textarea,select") || target.isContentEditable)) return
    e.preventDefault()
    if (space === "agents" && focused) backToAgents()
    else { setAtRoot(true); setQuery("") }
  }

  // Harbor 4 root level: the places, what is working now and what needs you.
  function rootRow(agent: V5ListAgent, thread: ChatTreeThread) {
    const sub = threadSubtitle(thread, { live: live.has(thread.id), state: threadStates?.[thread.id], now })
    const current = thread.id === activeThreadId
    return <button key={thread.id} type="button" aria-current={current ? "page" : undefined} onClick={() => onSelectThread(agent, thread)}
      className={cn("kit-tap relative mx-1 flex w-[calc(100%-0.5rem)] min-w-0 items-center gap-2 rounded-md px-2 py-1.5 text-left hover:bg-foreground/[0.04]", rowTap, current && "bg-primary/10")}>
      <Avatar agent={agent} size="sm" status="idle" />
      <span className="flex min-w-0 flex-1 flex-col">
        <span className={cn("truncate type-nav text-foreground", sub.unread && "font-semibold")}>{thread.title || "Untitled session"}</span>
        <span className={cn("truncate text-micro", sub.tone === "attention" ? "text-chip-warn-fg" : "text-muted-foreground")}>{agent.name}{sub.text ? ` · ${sub.text}` : ""}</span>
      </span>
      {sub.pulse && <span role="img" aria-label="Working" className={cn("size-2 shrink-0 rounded-full bg-primary", PULSE)} />}
    </button>
  }
  const workingRows = rows.filter((r) => live.has(r.thread.id))
  const needsRows = rows.filter((r) => { const k = threadStates[r.thread.id]?.kind; return k === "asks" || k === "approval" || k === "held" })
  const rootBody = <>
    {/* Plain digits stay with an open document (Sheet cells); the card binds none. */}
    <PanelSpaces<V5ListSpace> label="Chat spaces" keys="none" items={spaces} value={null} onChange={selectSpace} />
    {workingRows.length > 0 && <PanelShortList label="Working now" count={workingRows.length} onAll={workingRows.length > 4 ? () => { setLiveOnly(true); selectSpace("agents") } : undefined} className="pt-3">
      {workingRows.slice(0, 4).map((r) => rootRow(r.agent as V5ListAgent, r.thread))}
    </PanelShortList>}
    {needsRows.length > 0 && <PanelShortList label="Needs you" count={needsRows.length} onAll={needsRows.length > 5 && !needsAll ? () => setNeedsAll(true) : undefined} className="pt-3">
      {(needsAll ? needsRows : needsRows.slice(0, 5)).map((r) => rootRow(r.agent as V5ListAgent, r.thread))}
    </PanelShortList>}
    {workingRows.length === 0 && needsRows.length === 0 && props.threadsLoaded && <p data-testid="chat-root-quiet" className="px-3 py-3 text-label text-muted-foreground">Nothing is running and nothing waits for you.</p>}
  </>
  const PLACE_ICON = { channels: Hash, people: User, agents: Bot } as const
  const PLACE_LABEL = { channels: "Channels", people: "People", agents: "Agents" } as const
  const placeCount = space === "channels" ? allChannels.length : space === "people" ? allPeople.length : roster.length
  const focusedThreads = focused ? threadsByAgent[focused.id] ?? [] : []
  const levelHeader = atRoot
    ? <PanelLevelHeader icon={MessageSquare} title="Chat" />
    : space === "agents" && focused
      ? <PanelLevelHeader parent="Agents" onBack={backToAgents} leading={<Avatar agent={focused} size="sm" status={agentStatus(focused.status, focusedThreads, threadStates)} />} title={focused.name} />
      : <PanelLevelHeader parent="Chat" onBack={() => { setAtRoot(true); setQuery("") }} icon={PLACE_ICON[space]} title={PLACE_LABEL[space]} count={placeCount || undefined} />

  const filterCount = Number(crewFilter !== null) + Number(unreadOnly) + Number(liveOnly) + Number(scope !== "direct")
  const searchLabel = atRoot ? "Search chat titles…" : space === "agents" && focused ? `Search ${focused.name}’s sessions…` : space === "agents" ? "Search agents…" : "Search chats…"
  return <nav aria-label="Conversations" onKeyDown={onListKeyDown} className={cn("flex h-full min-h-0 flex-col", props.className)}>
    {levelHeader}
    {searchOpen && <ChatSearchDialog open={searchOpen} onOpenChange={setSearchOpen} workspaceId={chat?.workspaceId} roster={roster} current={focused && activeThreadId ? { agentId: focused.id, sessionId: activeThreadId } : null} />}
    <SidebarToolbar>
      <div className="min-w-0 flex-1"><SidebarSearch value={query} onValueChange={(next) => { setQuery(next); if (next.trim()) setAtRoot(false) }} aria-label={searchLabel.replace("…", "")} placeholder={searchLabel} onKeyDown={(e) => { if (e.key === "Escape") setQuery("") }} /></div>
      <button type="button" aria-label="Search all chats" aria-keyshortcuts={chatSearchKeyShortcuts(apple)} title={`Search all chats (${chatSearchShortcutLabel(apple)})`} onClick={() => setSearchOpen(true)} className="kit-tap flex size-8 coarse:size-[44px] shrink-0 items-center justify-center rounded-md text-muted-foreground hover:bg-accent"><Search aria-hidden className="size-3.5" /></button>
      {space === "agents" && !atRoot && <SidebarFilterPopover label="Filter chats" activeCount={filterCount} onClear={() => { setCrewFilter(null); setUnreadOnly(false); setLiveOnly(false); onScopeChange("direct") }}>
        <SidebarFacet label="Session type" resetLabel="Direct conversations" resetActive={scope === "direct"} onReset={() => onScopeChange("direct")} first>
          {CHAT_SCOPES.filter((item) => item.id !== "direct").map((item) => <SidebarFacetOption key={item.id} active={scope === item.id} onToggle={() => onScopeChange(scope === item.id ? "direct" : item.id)}><item.icon className="size-3.5" />{item.id === "all" ? "All sessions" : item.label}</SidebarFacetOption>)}
        </SidebarFacet>
        <SidebarFacet label="Crew · agents only" resetLabel="All crews" resetActive={!crewFilter} onReset={() => setCrewFilter(null)}>
          <ChatCrewPicker workspaceId={chat?.workspaceId ?? null} agents={roster} value={crewFilter} onChange={setCrewFilter} />
        </SidebarFacet>
        <SidebarFacet label="Status" resetLabel="Any status" resetActive={!unreadOnly && !liveOnly} onReset={() => { setUnreadOnly(false); setLiveOnly(false) }}>
          <SidebarFacetOption active={unreadOnly} onToggle={() => setUnreadOnly(!unreadOnly)}><MailOpen className="size-3.5" />Unread</SidebarFacetOption>
          <SidebarFacetOption active={liveOnly} onToggle={() => setLiveOnly(!liveOnly)}><Radio className="size-3.5" />Working now</SidebarFacetOption>
        </SidebarFacet>
      </SidebarFilterPopover>}
      {props.onToggleCollapse && <SidebarCollapseButton collapsed={false} onToggle={props.onToggleCollapse} {...(props.collapseLabel ? { "aria-label": props.collapseLabel, title: props.collapseLabel } : {})} />}
    </SidebarToolbar>
    <div className="min-h-0 flex-1 overflow-y-auto pb-3 pt-1" data-chat-level={atRoot ? "root" : space === "agents" && focused ? "agent" : space}>{atRoot ? rootBody : body}</div>
  </nav>
}
