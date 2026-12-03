"use client"

import { useFoldWhile } from "@/hooks/use-fold-while"
import { useAttachmentScopePrefix } from "@/hooks/use-attachment-scope"
import { AttachmentLifecycle } from "@/components/features/chat/composer/attachment-lifecycle"
import { useCallback, useEffect, useMemo, useRef, useState } from "react"
import { useSearchParams } from "next/navigation"
import { Brain, LayoutGrid, ListTodo, Menu, MessageSquare } from "lucide-react"

import { UnifiedConversationPanel, UnifiedNewChatMenu, useUnifiedConversations } from "@/components/features/conversations/unified-chat"
import { SubBar } from "@/components/layout/sub-bar"
import { ChatPanel } from "@/components/features/chat/chat-panel"
import { ChatV5Layout } from "@/components/features/chat/v5/chat-v5-layout"
import { useChatV5 } from "@/components/features/chat/v5/use-chat-v5"
import { V5ConversationList } from "@/components/features/chat/v5/list/v5-conversation-list"
import type { V5ThreadState } from "@/components/features/chat/v5/list/thread-status"
import { V5NewChatHost, newChatHref, readNewChatRoute } from "@/components/features/chat/v5/v5-new-chat-host"
import { SESSION_APPROVAL, type SessionAttention } from "@/components/features/chat/v5/cards"
import {
  useChatCompactLayout,
  useChatTreeData,
  type ChatTreeAgent,
  type ChatTreeThread,
} from "@/components/features/chat/chat-tree-data"
import { ChatAgentProvider, type ChatAgent } from "@/components/features/chat/chat-agent-context"
import {
  applyReadOverrides,
  ConversationsSidebar,
} from "@/components/features/chat/conversations-sidebar"
import {
  classifyThread,
  scopeForKind,
  scopeKindParam,
  type ChatScope,
} from "@/components/features/chat/chat-kind"
import { SidebarCollapseButton, SIDEBAR_WIDTH_COLLAPSED } from "@/components/layout/sidebar-kit"
import { Skeleton } from "@/components/ui/skeleton"
import { Button } from "@/components/ui/button"
import { useIsMobile } from "@/hooks/use-mobile"
import { navigationAllowed } from "@/hooks/use-navigation-guard"
import { Segmented } from "@/components/ui/segmented"
import { deriveSessionTitle } from "@/lib/chat-title"
import { useComposerStore } from "@/stores/composer-store"
import { useArtifactStore } from "@/stores/artifact-store"
import { emitChatEvent } from "@/lib/telemetry"
import { useAppStore } from "@/lib/store"
import { chatBreadcrumbs, chatSubbarDescription } from "@/components/features/chat/chat-breadcrumbs"
import { cn } from "@/lib/utils"
import { useRealtimeEventSafe } from "@/hooks/use-realtime"
import { useWorkspace } from "@/hooks/use-workspace"
import { apiFetch } from "@/lib/api-fetch"
import { parseSessionTimestamp } from "@/components/features/chat/session-sort"
import { randomUUIDv4 } from "@/lib/random-id"
import { useMessageAnchor } from "@/hooks/use-message-anchor"
import { parseProposalRequest, type ProposalRequestTarget } from "@/lib/documents/proposal-request"

/**
 * The roster row this page needs, which is wider than the one the column does.
 *
 * `GET /agents` returns both of these columns already — the fan-out in
 * `useChatTreeData` does not ask for them, it just does not name them in its
 * base type. The surface this replaced declared the same widening for the same
 * reason, and dropping it was a silent regression: `ChatPanel` reads
 * `suggestedPrompts` to decide whether to show the agent's OWN chips or the
 * generic role pack, so an agent somebody had configured quietly went back to
 * stock suggestions. `askForms` is the three-state prop documented on
 * `ChatPanelProps` — omitting it does not mean "no forms", it means "ask the
 * server", which is a detail fetch per conversation for an answer we are
 * already holding.
 */
interface ChatClientAgent extends ChatTreeAgent {
  /** `agents.suggested_prompts`, one per line. */
  suggested_prompts?: string | null
  /** `agents.ask_forms`, a JSON array as TEXT. */
  ask_forms?: string | null
  /** The rest of the roster row the agent strip and the breadcrumb read. */
  llm_model?: string | null
  crew?: { name: string; slug: string; color?: string | null } | null
  _count?: { skills?: number; credentials?: number; chats?: number } | null
}

/**
 * The agent slug, read from the address bar rather than from `params`.
 *
 * `generateStaticParams` emits one placeholder and internal/api/static.go
 * rewrites every real slug onto that single file, so the route's own params
 * are always `"_"` on a served build. The pathname is the only place the real
 * slug exists on the client.
 *
 * Listens for `popstate` so Back between two conversations re-reads it — this
 * page writes the URL with `replaceState` on every selection, and a reader who
 * arrived from a notification and pressed Back expects to go somewhere.
 */
function useAgentSlugFromUrl(): string | null {
  const [slug, setSlug] = useState<string | null>(null)
  useEffect(() => {
    if (typeof window === "undefined") return
    const read = () => {
      const m = window.location.pathname.match(/^\/chat\/([^/]+)\/?$/)
      setSlug(m ? decodeURIComponent(m[1]) : null)
    }
    read()
    window.addEventListener("popstate", read)
    return () => window.removeEventListener("popstate", read)
  }, [])
  return slug
}

/** Which full-screen panel the phone is showing. ChatPanel has had these
 *  branches since it was written. */
type MobilePanel = "chat" | "artifacts" | "work" | "memory"

/** How often the list re-reads run states while a chat other than the open one is working. */
const V5_RUNNING_POLL_MS = 15_000

const MOBILE_PANELS: { value: MobilePanel; label: string; icon: typeof MessageSquare }[] = [
  { value: "chat", label: "Chat", icon: MessageSquare },
  { value: "artifacts", label: "Artifacts", icon: LayoutGrid },
  { value: "work", label: "Work", icon: ListTodo },
  { value: "memory", label: "Memory", icon: Brain },
]

/**
 * The chat surface.
 *
 * Reached two ways, both landing here:
 *
 *   /chat                         — pick up where you left off
 *   /chat/<agentSlug>?session=<id> — a deep link
 *
 * The second one is not optional and is why the `[agentSlug]` route still
 * exists after the surface was rewritten: `internal/chatnotify/notify.go`
 * emits that exact shape for "your agent replied" notifications, `crewship
 * open` builds it, and a dozen Links across crews/dashboard/routines point at
 * it. Deleting the route would have broken all of them silently.
 *
 * Selection past that point is query-state, never a deeper path segment. The
 * static export rewrites exactly one path level (internal/api/static.go), so
 * `/chat/<agent>/<session>` would 404 on a served build even though it works
 * under `next dev`.
 *
 * The page does not call the router for a selection either. Picking a thread
 * is `useState` plus `history.replaceState` — a route change tears down and
 * rebuilds the dashboard chrome to look at a different name, and the reader
 * feels every one of those.
 */
/** One wrapper above both layouts, so the lifecycle owner is the same instance
 *  across a breakpoint crossing and unmounts only when the person leaves /chat. */
export function ChatClient() {
  return (
    <>
      <AttachmentLifecycle />
      <ChatClientBody />
    </>
  )
}

function ChatClientBody() {
  const searchParams = useSearchParams()
  const unified = useUnifiedConversations()
  const humanConversationId = unified ? unified.selectedId : searchParams.get("conversation")
  const hasUnifiedChat = !!unified
  const clearRoom = unified?.clearRoom
  const [urlRevision, setUrlRevision] = useState(0)
  useEffect(() => {
    const read = () => setUrlRevision((value) => value + 1)
    window.addEventListener("popstate", read)
    return () => window.removeEventListener("popstate", read)
  }, [])
  const pathAgentSlug = useAgentSlugFromUrl()
  // `ensureSlug` is the slug from the PATH, not the selection. It is the agent
  // a deep link named, and it must survive `AGENT_FANOUT_CAP`: without it the
  // thirteenth agent's `/chat/<slug>` arrives with an empty thread list, which
  // this page cannot distinguish from "no history" — so it opens a new draft
  // on top of a real conversation. It is deliberately not `agentSlug`, which
  // changes on every pick and would re-run the fan-out for each one.
  /**
   * Which KIND of thing the column is listing, and why it lives here rather
   * than inside the column.
   *
   * It is a fetch parameter, not a filter. `GET /agents/{id}/chats` pages
   * with `LIMIT`, so a routine that mints one chat per step fills the page
   * before the client sees a row — narrowing afterwards narrows an already-
   * emptied list and tells the reader they have no conversations. The
   * narrowing has to happen in the query, which means the page that owns the
   * fetch has to own the scope.
   *
   * Always starts at `direct` on mount, and that is what keeps every deep
   * link safe: the auto-open effect below resolves `/chat/<slug>` against
   * whatever the fan-out returned, so a scope that hid an agent's real
   * threads would have it mint a draft on top of them. Arriving at this page
   * is arriving at your conversations.
   */
  const [scope, setScope] = useState<ChatScope>("direct")
  /**
   * True once the reader has picked a bucket themselves.
   *
   * The probe below exists for ARRIVING at a conversation the current bucket
   * cannot hold. Browsing produces the same shape — switch to Routines with a
   * direct conversation open and that conversation is, correctly, absent — and
   * without this the probe answered it the same way: it resolved the open
   * session, found `direct`, and set the bucket back. The strip bounced under
   * the cursor and Routines was unreachable while any conversation was open.
   *
   * A ref, not state: nothing renders from it, and making it state would
   * re-run the very effect it guards.
   */
  const scopeChosenRef = useRef(false)
  const chooseScope = useCallback((next: ChatScope) => {
    scopeChosenRef.current = true
    setScope(next)
  }, [])
  /**
   * Desktop fold, same shape /routines and /issues use — the collapsed rail
   * stays in flow at `w-9` so the expand button never moves. It is local
   * state, not a preference: this surface already falls back to a drawer
   * below CHAT_TREE_BREAKPOINT, so a remembered "collapsed" would be one more
   * way to arrive at a chat page with no visible way back to the list.
   */
  const [leftCollapsed, setLeftCollapsed] = useState(false)
  const artifactFocus = useArtifactStore((s) => s.open && s.focus)
  const [pickerSignal, setPickerSignal] = useState(0)
  // An artifact in focus or an expanded Sheet takes the surface: the list folds meanwhile and comes back as it was.
  const [sheetExpanded, setSheetExpanded] = useState(false)
  useFoldWhile(artifactFocus || sheetExpanded, leftCollapsed, setLeftCollapsed)
  const tree = useChatTreeData<ChatClientAgent>({
    ensureSlug: pathAgentSlug,
    kind: scopeKindParam(scope),
  })

  const { workspaceId } = useWorkspace()
  const compactRequested = useChatCompactLayout()
  const [isMobile, setCompactLayout] = useState(compactRequested)
  const latestCompactRequest = useRef(compactRequested)
  latestCompactRequest.current = compactRequested
  useEffect(() => {
    if (compactRequested === isMobile) return
    const apply = () => setCompactLayout(latestCompactRequest.current)
    if (navigationAllowed(apply)) apply()
  }, [compactRequested, isMobile])
  // The phone bar (below md) is where SubBar takes over the title and the
  // Crews path gives way; the compact chat layout starts wider, at 900 px.
  const isPhone = useIsMobile()
  const [mobilePanel, setMobilePanel] = useState<MobilePanel>("chat")
  useEffect(() => { setMobilePanel("chat") }, [humanConversationId])
  const [drawerOpen, setDrawerOpen] = useState(false)
  useEffect(() => { setDrawerOpen(false) }, [unified?.selectionVersion])
  const [agentSlug, setAgentSlug] = useState<string | null>(null)
  const [sessionId, setSessionId] = useState<string | null>(null)
  // Chat v5 (flag): the phone shows the list and the thread as two steps.
  const v5 = useChatV5()
  const [v5Step, setV5Step] = useState<"list" | "thread">("thread")
  useEffect(() => { if (sessionId || humanConversationId) setV5Step("thread") }, [sessionId, humanConversationId])
  // The New chat page (`?new=1`, `?new=1&agent=<slug>`): nothing is created until its Send.
  const [v5NewChat, setV5NewChat] = useState<{ agent: string | null } | null>(null)
  // Asks / approval of the open chat, live from its authorized decision
  // snapshot (v5/cards sessionAttention). The list's server states
  // (?states=1) win: a value observed here overrides them only until the next
  // server read of the list, which clears every observation older than it.
  const [v5ThreadStates, setV5ThreadStates] = useState<Record<string, V5ThreadState | null>>({})
  // Whether the open chat's run is working, for its row's "Working…"; the
  // same rule: the next server read of the list replaces it.
  const [v5Running, setV5Running] = useState<Record<string, boolean>>({})
  const v5RunningRef = useRef(v5Running)
  v5RunningRef.current = v5Running
  useEffect(() => { setV5ThreadStates({}); setV5Running({}) }, [workspaceId, tree.threadsByAgent])
  // null: the chat was left; its row follows the server again. A run the panel last saw working is
  // re-read at once, since it may have ended after the panel stopped watching.
  const retryThreads = tree.retryThreads
  const onSessionRunning = useCallback((id: string, running: boolean | null) => {
    if (running === null) {
      const wasRunning = v5RunningRef.current[id] === true
      setV5Running((states) => {
        if (!(id in states)) return states
        const next = { ...states }
        delete next[id]
        return next
      })
      if (wasRunning) retryThreads()
      return
    }
    setV5Running((states) => (states[id] === running ? states : { ...states, [id]: running }))
  }, [retryThreads])
  // While a chat other than the open one is working, re-read the list now and then, so its row
  // leaves "Working…" when the run ends (the open chat reports its own run live).
  const v5OthersRunning = v5 && Object.values(tree.threadsByAgent).some((threads) => threads.some((t) => t.running === true && t.id !== sessionId))
  useEffect(() => {
    if (!v5OthersRunning) return
    const timer = setInterval(() => { if (document.visibilityState !== "hidden") retryThreads() }, V5_RUNNING_POLL_MS)
    return () => clearInterval(timer)
  }, [v5OthersRunning, retryThreads])
  // A run the preflight holds (no model credential, spent budget): the row says so instead of Working….
  const onSessionHeld = useCallback((id: string, held: "missing_credential" | "budget_reached" | null) => {
    setV5ThreadStates((states) => {
      const cur = states[id]
      if (held) return cur?.kind === "held" && cur.reason === held ? states : { ...states, [id]: { kind: "held", reason: held } }
      if (cur?.kind !== "held") return states
      const next = { ...states }
      delete next[id]
      return next
    })
  }, [])
  const onSessionAttention = useCallback((id: string, attention: SessionAttention | null) => {
    setV5ThreadStates((states) => {
      const next: V5ThreadState | null = attention === null ? null : attention === SESSION_APPROVAL ? { kind: "approval" } : { kind: "asks" }
      if (id in states && states[id]?.kind === next?.kind) return states
      return { ...states, [id]: next }
    })
  }, [])
  useEffect(() => {
    if (!v5) return
    const route = readNewChatRoute(window.location.search, pathAgentSlug)
    setV5NewChat((open) => (route ? (open?.agent === route.agent ? open : route) : null))
  }, [v5, searchParams, urlRevision, pathAgentSlug])
  useMessageAnchor(sessionId)
  const [draftConversation, setDraftConversation] = useState<{ agent: ChatTreeAgent; id: string } | null>(null)

  /**
   * When this page last marked each thread read — epoch ms, not a boolean.
   *
   * `useChatTreeData` owns `threadsByAgent` and exposes no mutator. The page
   * this replaced got around that by claiming one agent's threads outright and
   * keeping its own copy, which a page showing every agent at once cannot do,
   * so this page overlays its own knowledge on the fetched lists instead.
   *
   * A TIMESTAMP rather than a Set, and that is the fix for the second round
   * of this bug. A Set said "this thread is read" forever: open thread A,
   * move to thread B, let the agent reply in A — A is genuinely unread again,
   * the server says so, and the override kept forcing it to zero. Switching
   * between agents therefore produced exactly the reported symptom, a column
   * that no longer remembered what was unread.
   *
   * Comparing against the thread's own last activity makes the override
   * self-expiring: it suppresses the count only while the thread has not
   * moved since we read it, and the moment it does the server's number is the
   * truth again. No cleanup, no staleness.
   */
  const [readAt, setReadAt] = useState<Record<string, number>>({})

  /**
   * Live agent status, straight off the workspace event stream.
   *
   * The roster is fetched once, on workspaceId change — `retryThreads` re-runs
   * the per-agent thread fan-out and does NOT re-read `/agents`. So
   * `agent.status` was frozen at whatever it was when the page mounted, which
   * is why the Live facet never changed: it is derived from that column.
   *
   * `agent.status` is broadcast on every run start and finish
   * (internal/api/internal_runs.go), so subscribing is both cheaper and more
   * accurate than polling — the facet flips at the same moment the run does.
   */
  const [statusOverrides, setStatusOverrides] = useState<Record<string, string>>({})

  useRealtimeEventSafe("agent.status", (event) => {
    const agentId = event.payload?.agent_id
    const status = event.payload?.status
    if (typeof agentId !== "string" || typeof status !== "string") return
    setStatusOverrides((prev) => (prev[agentId] === status ? prev : { ...prev, [agentId]: status }))
  })

  // Read the URL once per navigation. After that the page owns the selection:
  // picking a thread is a `useState` plus a `history.replaceState`, never a
  // router push, for the reason the classic page documents at length — a
  // route change tears down and rebuilds the dashboard chrome to look at a
  // different name, and the user feels every one of those.
  /**
   * The agent the URL last named, which is NOT the same as `agentSlug`.
   *
   * `agentSlug` also moves when the reader picks a row, so comparing against it
   * would read an in-page selection as a navigation and throw the selection
   * away. This only ever changes when the address bar does.
   */
  const urlAgentRef = useRef<string | null>(null)
  useEffect(() => {
    // The path segment is authoritative when there is one: `/chat/riley` is a
    // stronger statement about which agent you want than a leftover `?agent=`
    // in the same URL could be.
    if (humanConversationId) return
    const currentParams = hasUnifiedChat ? new URLSearchParams(window.location.search) : searchParams
    const actualSlug = hasUnifiedChat ? window.location.pathname.match(/^\/chat\/([^/]+)\/?$/)?.[1] : null
    const a = actualSlug ? decodeURIComponent(actualSlug) : pathAgentSlug ?? currentParams.get("agent")
    const newConversation = currentParams.get("new") === "1"
    const s = newConversation ? null : currentParams.get("session")
    // A URL that names a DIFFERENT agent and no session drops the old
    // selection. Without this the auto-open effect below sees a `sessionId`
    // that is still set, returns early, and the page renders the previous
    // agent's conversation under the new agent's name — reachable with the
    // Back button, which is exactly what the popstate listener exists to
    // support. Only on a change: clearing whenever the session is merely
    // absent would wipe the reader's own pick on any incidental re-render.
    const namedAnotherAgent = !!a && urlAgentRef.current !== null && a !== urlAgentRef.current
    if (a) {
      urlAgentRef.current = a
      setAgentSlug(a)
    }
    if (newConversation) setSessionId(null)
    else if (s) setSessionId(s)
    else if (namedAnotherAgent) setSessionId(null)
  }, [searchParams, pathAgentSlug, humanConversationId, urlRevision, hasUnifiedChat])

  /**
   * The one-shot `?prompt=` handoff. `?draft=1` makes it an unsent prefill.
   *
   * `routine-create-dialog` navigates to `/chat/<lead>?prompt=<goal>` and
   * expects the message to send itself — describe-first routine authoring is
   * built on it. Read ONCE into state rather than off `searchParams` every
   * render, because the panel auto-sends whatever it is handed and a value
   * that survives a re-render would send twice.
   */
  const [handoff, setHandoff] = useState<{ prompt: string; draft: boolean } | null>(null)
  const [pageHandoff, setPageHandoff] = useState<string | null>(null)
  // A Docs "Ask for a proposal" handoff: one schema-4 target, never with Page context.
  const [proposalHandoff, setProposalHandoff] = useState<ProposalRequestTarget | null>(null)
  const handoffConsumedRef = useRef(false)
  useEffect(() => {
    if (handoffConsumedRef.current) return
    const page = searchParams.get("page")
    const p = searchParams.get("prompt")
    const propose = parseProposalRequest(searchParams.get("propose"))
    if (!p && !page && !propose) return
    handoffConsumedRef.current = true
    if (propose) setProposalHandoff(propose)
    else if (page && page.length <= 128) setPageHandoff(page)
    if (p) setHandoff({ prompt: p, draft: searchParams.get("draft") === "1" })
  }, [searchParams])

  /**
   * The conversation the handoff belongs to.
   *
   * Reading the URL once is not enough on its own. `ChatPanel` is keyed on the
   * session, so picking another thread REMOUNTS it, and a mount is exactly what
   * `autoSendInitial` fires on — the routine-authoring prompt would be sent a
   * second time, into a conversation the reader chose for something else. That
   * is a message nobody typed.
   *
   * Pinned to the first session the prompt is rendered against, and assigned
   * during render rather than in an effect on purpose: `initialInput` and
   * `autoSendInitial` are read by the panel ON MOUNT, so a ref that settled one
   * render later would arrive after the only moment it is consulted. The write
   * is idempotent — same session, same value — so a double render is safe.
   */
  const handoffSessionRef = useRef<string | null>(null)
  const pageHandoffSessionRef = useRef<string | null>(null)
  if (handoff !== null && handoffSessionRef.current === null && sessionId) {
    handoffSessionRef.current = sessionId
  }
  const handoffForThisSession =
    handoff !== null && handoffSessionRef.current === sessionId
  if (pageHandoff !== null && pageHandoffSessionRef.current === null && sessionId) {
    pageHandoffSessionRef.current = sessionId
  }
  const pageHandoffForThisSession = pageHandoff !== null && pageHandoffSessionRef.current === sessionId
  const proposalHandoffSessionRef = useRef<string | null>(null)
  if (proposalHandoff !== null && proposalHandoffSessionRef.current === null && sessionId) {
    proposalHandoffSessionRef.current = sessionId
  }
  const proposalHandoffForThisSession = proposalHandoff !== null && proposalHandoffSessionRef.current === sessionId

  // The live `agent.status` overlay applies to the open agent too: the header
  // read the once-fetched roster row and said "Idle" through a whole run.
  const agent = useMemo(() => {
    const row = tree.roster?.find((a) => a.slug === agentSlug) ?? null
    const live = row ? statusOverrides[row.id] : undefined
    return row && live && live !== row.status ? { ...row, status: live } : row
  }, [tree.roster, agentSlug, statusOverrides])

  // The toolbar's path back out of the conversation, by NAME. The toolbar
  // only has the URL, and the URL carries the slug; this page has the roster.
  const setBreadcrumbs = useAppStore((s) => s.setBreadcrumbs)
  useEffect(() => {
    setBreadcrumbs(chatBreadcrumbs(!humanConversationId && agent ? { name: agent.name, slug: agent.slug, crew: agent.crew ?? null } : null))
    return () => setBreadcrumbs([])
  }, [agent, setBreadcrumbs, humanConversationId])

  /**
   * The fetched lists with this page's read overrides applied.
   *
   * Applied here rather than inside the sidebar so the column stays a pure
   * function of what it is given — it renders the counts it is handed and
   * owns no opinion about which of them are stale.
   */
  const threadsByAgent = useMemo(
    () => applyReadOverrides(tree.threadsByAgent, readAt, sessionId),
    [tree.threadsByAgent, readAt, sessionId],
  )

  // Read by autoTitleSession, which must not re-subscribe on every thread
  // fetch just to answer "does this one already have a name".
  const threadsRef = useRef(threadsByAgent)
  useEffect(() => {
    threadsRef.current = threadsByAgent
  }, [threadsByAgent])

  /** The roster with live status applied. Same overlay idea, other column. */
  const agents = useMemo(() => {
    if (!tree.agents) return tree.agents
    if (Object.keys(statusOverrides).length === 0) return tree.agents
    return tree.agents.map((a) =>
      statusOverrides[a.id] && statusOverrides[a.id] !== a.status
        ? { ...a, status: statusOverrides[a.id] }
        : a,
    )
  }, [tree.agents, statusOverrides])

  /**
   * Record the selection in the address bar without navigating.
   *
   * Writes the `/chat/<slug>?session=` shape — the one every deep link in the
   * product already uses — so a URL copied out of the bar is a URL that can be
   * pasted back in. Explicit choices in unified Chat add browser history;
   * automatic arrival replaces it so loading a page adds no extra Back step.
   */
  const writeUrl = useCallback((slug: string, session: string, push = true) => {
    clearRoom?.()
    const query = new URLSearchParams({ session })
    const workspaceParam = new URLSearchParams(window.location.search).get("workspace_id")
    if (workspaceParam) query.set("workspace_id", workspaceParam)
    const url = `/chat/${encodeURIComponent(slug)}?${query}`
    if (clearRoom && push && `${window.location.pathname}${window.location.search}` !== url) window.history.pushState(null, "", url)
    else window.history.replaceState(null, "", url)
  }, [clearRoom])

  /**
   * Advance the server-side read cursor (migration v130 — the unread badge's
   * source) and clear the paired inbox notification.
   *
   * Fire-and-forget: a failed PUT just leaves the badge until the next visit,
   * which is the same contract classic works under. The local override goes
   * in FIRST so the sidebar never lags behind the click.
   */
  const markThreadRead = useCallback(
    (agentId: string, threadId: string) => {
      if (!workspaceId || !threadId) return
      setReadAt((prev) => ({ ...prev, [threadId]: Date.now() }))
      apiFetch(
        `/api/v1/agents/${agentId}/chats/${encodeURIComponent(threadId)}/read?workspace_id=${workspaceId}`,
        { method: "PUT" },
      ).catch(() => {
        /* non-fatal: the cursor advances on the next successful visit */
      })
    },
    [workspaceId],
  )

  const [pickedThread, setPickedThread] = useState<{ workspaceId: string | null; agentId: string; thread: ChatTreeThread } | null>(null)
  const selectThread = useCallback(
    (a: ChatTreeAgent, t: ChatTreeThread, push = true) => {
      const select = () => {
        setMobilePanel("chat")
        setAgentSlug(a.slug)
        setSessionId(t.id)
        setPickedThread({ workspaceId, agentId: a.id, thread: t })
        writeUrl(a.slug, t.id, push)
        markThreadRead(a.id, t.id)
      }
      if (!push || t.id === sessionId || navigationAllowed(select)) select()
    },
    [writeUrl, markThreadRead, workspaceId, sessionId],
  )

  /**
   * Re-fire when a streamed reply settles.
   *
   * The server counts the just-persisted reply as unread against the cursor
   * we advanced at selection time, so without this the thread you are sitting
   * in grows a badge the moment you look away. Classic does the same thing
   * for the same reason.
   */
  const handleReplySettled = useCallback(
    (sid: string) => {
      if (agent) markThreadRead(agent.id, sid)
      // And refresh the fan-out, so a reply that landed in ANOTHER thread —
      // or an agent whose status has gone back to idle — is reflected in the
      // column rather than sitting on numbers fetched when the page mounted.
      tree.retryThreads()
    },
    [agent, markThreadRead, tree],
  )

  /**
   * Name a session after its first message.
   *
   * Fired from `onSend`, which every path reaches only AFTER `ensureSession()`
   * has resolved — that POST is what creates the row for a draft, and a PATCH
   * that overtook it would 404 against a chat that does not exist yet.
   *
   * Three things it deliberately does not do: block the send (the message is
   * already gone by the time we are called), report failure (nobody needs a
   * toast because a name they did not ask for could not be written), or
   * overwrite a title that already exists — including one the user typed.
   *
   * The ref is not redundant with the "already has a title" check: the write
   * is asynchronous, so two quick sends would both read a null title and fire
   * two PATCHes. It makes "once" a property of the page rather than a race.
   */
  const autoTitledRef = useRef<Set<string>>(new Set())
  const attachmentPrefix = useAttachmentScopePrefix()
  const autoTitleSession = useCallback(
    (sid: string, text: string, names?: string[]) => {
      if (!agent || !workspaceId || !sid) return
      if (autoTitledRef.current.has(sid)) return
      const existing = (threadsRef.current[agent.id] ?? []).find((t) => t.id === sid)
      if (existing?.title) return
      // Read (do not subscribe to) the composer's attachments: they are still
      // in the store at onSend time — the composer clears them one step later,
      // on onSent. Only consulted when the text says nothing usable, which is
      // the "here, look at this" message whose whole content is a file name.
      const attachmentNames = names ?? (useComposerStore.getState().attachments[attachmentPrefix + sid] ?? []).map((a) => a.name)
      const title = deriveSessionTitle({ text, attachmentNames })
      // An untitled session reads worse than a good name and better than "…".
      if (!title) return
      autoTitledRef.current.add(sid)
      void (async () => {
        try {
          const res = await apiFetch(
            `/api/v1/agents/${agent.id}/chats/${encodeURIComponent(sid)}?workspace_id=${encodeURIComponent(workspaceId)}`,
            {
              method: "PATCH",
              headers: { "Content-Type": "application/json" },
              body: JSON.stringify({ title }),
            },
          )
          if (!res.ok) return
          const row: { title?: string | null } = await res.json()
          if (typeof row?.title !== "string" || !row.title) return
          // Emitted only once the server ACCEPTED the title: a metric that
          // disagrees with the sidebar the reader is looking at is worse than
          // no metric. The name is derived from the message, so it is content
          // and it does not travel — the event says `auto` and stops.
          emitChatEvent("chat_session_titled", { session_id: sid, source: "auto" })
          tree.retryThreads()
        } catch {
          /* the session stays untitled, which is where it already was */
        }
      })()
    },
    [agent, workspaceId, tree, attachmentPrefix],
  )

  // Drafts whose first send has gone out: their row exists from then on, even
  // before the fan-out lists it, so returning to one must load it like any chat.
  const sentDraftsRef = useRef<Set<string>>(new Set())

  // A workbook opened as a Sheet names an untitled chat: its attachment chip is gone by the first send.
  const handleSheetFromFile = useCallback((sid: string, fileName: string) => autoTitleSession(sid, "", [fileName]), [autoTitleSession])

  const handleSend = useCallback(
    (sid: string, text: string) => {
      sentDraftsRef.current.add(sid)
      autoTitleSession(sid, text)
      // A successful send consumes the URL handoff. Workspace switching
      // remounts ChatPanel, so leaving this value set could auto-send the
      // same prompt again into the copied session.
      if (handoffSessionRef.current === sid) setHandoff(null)
    },
    [autoTitleSession],
  )

  const startConversation = useCallback(
    (a: ChatTreeAgent, push = true) => {
      const start = () => {
      // A locally minted id, not a POST. The server accepts a client-supplied
      // session_id and inserts OR IGNOREs on it, so the row appears when the
      // first message is sent — opening a conversation you never write in
      // must not leave one behind. Same contract chat-page-client relies on.
        const draft = randomUUIDv4()
        scopeChosenRef.current = true
        setScope("direct")
        setMobilePanel("chat")
        setDraftConversation({ agent: a, id: draft })
        setAgentSlug(a.slug)
        setSessionId(draft)
        writeUrl(a.slug, draft, push)
      }
      if (!push || navigationAllowed(start)) start()
    },
    [writeUrl],
  )

  /**
   * Decide what to open when the URL did not say.
   *
   * Two arrivals, two answers, and neither of them creates a row merely
   * because somebody opened a link:
   *
   *  · `/chat` — the freshest conversation anywhere. The reader wants to pick
   *    up where they left off, and the newest thread is where that was.
   *    Except Chat v5 on a phone, where `/chat` is the list step.
   *  · `/chat/<slug>` with no `?session=` — that agent's freshest, and a
   *    DRAFT when they have none. This is the shape `crewship open <agent>`
   *    and every crews/dashboard link produce, and landing them on "pick a
   *    conversation" when they named the agent is answering a question they
   *    already answered.
   *
   * A draft id is minted locally rather than POSTed; the row appears when the
   * first message is sent.
   */
  useEffect(() => {
    if (humanConversationId || sessionId || !tree.threadsLoaded || !agents) return
    if (v5 && new URLSearchParams(window.location.search).get("new") === "1") return

    const freshestOf = (list: ChatTreeThread[]) =>
      list.reduce<ChatTreeThread | null>((best, t) => {
        if (!best) return t
        const a = parseSessionTimestamp(t.last_activity_at ?? t.started_at)
        const b = parseSessionTimestamp(best.last_activity_at ?? best.started_at)
        return a > b ? t : best
      }, null)

    if (agentSlug) {
      const named = agents.find((a) => a.slug === agentSlug)
      if (!named) return
      // This explicit request does not depend on loading old history. A
      // failed history fetch must not turn `new=1` into a silent no-op.
      if (new URLSearchParams(window.location.search).get("new") === "1") {
        startConversation(named, false)
        return
      }
      // The `ensureSlug` bug's twin, and it survives the cap fix: when THIS
      // agent's thread request failed, its list is absent for a reason that
      // has nothing to do with it being empty. Minting a draft here writes a
      // second conversation on top of a history the page could not read —
      // the same wrong write, reached through a 500 instead of through the
      // fan-out cap. The sidebar names the failure and offers the retry.
      if (tree.threadErrors[named.id]) return
      const thread = freshestOf(threadsByAgent[named.id] ?? [])
      if (thread) selectThread(named, thread, false)
      // The same wrong write once more, reached through the SCOPE this time.
      // Under Routines the fan-out asked for routine chats, so an agent with
      // a dozen conversations and no routine runs comes back with an empty
      // list — and "empty" here would mint a draft on top of every one of
      // them. An empty list only means "this agent has never been talked to"
      // while the question being asked is about talking.
      else if (scope === "direct" || scope === "all") startConversation(named, false)
      return
    }

    // Chat v5 in the compact (phone) layout: `/chat` is the list step (PRD L7,
    // Harbor 4 frame 09). The list and the thread are two steps there, and
    // opening the freshest thread would skip the list the person came for.
    if (v5 && isMobile) return

    let best: { agent: ChatTreeAgent; thread: ChatTreeThread; at: number } | null = null
    for (const a of agents) {
      for (const t of threadsByAgent[a.id] ?? []) {
        const at = parseSessionTimestamp(t.last_activity_at ?? t.started_at)
        if (!best || at > best.at) best = { agent: a, thread: t, at }
      }
    }
    if (best) selectThread(best.agent, best.thread, false)
  }, [
    humanConversationId,
    sessionId,
    agentSlug,
    tree.threadsLoaded,
    tree.threadErrors,
    agents,
    threadsByAgent,
    scope,
    selectThread,
    startConversation,
    v5,
    isMobile,
  ])

  /**
   * The row for the open conversation, when the fan-out has one.
   *
   * A freshly minted draft has no row yet — `startConversation` mints the id
   * locally and the server writes the row on first send — so this is null for
   * exactly as long as the conversation has no history, which is the same
   * window in which it has no origin to report either.
   */
  const activeThread = useMemo(
    () => (agent && sessionId ? threadsByAgent[agent.id]?.find((t) => t.id === sessionId) ?? (pickedThread?.workspaceId === workspaceId && pickedThread.agentId === agent.id && pickedThread.thread.id === sessionId ? pickedThread.thread : null) : null),
    [agent, sessionId, threadsByAgent, pickedThread, workspaceId],
  )

  /**
   * Bring the column to the conversation the URL named.
   *
   * The fan-out is scoped, and that is not negotiable: `?kind=` narrows inside
   * the query, before its LIMIT, which is the only place a routine minting one
   * chat per step can be stopped from evicting a person's conversations. The
   * scope starts at `direct` on every mount for the same reason — arriving
   * here is arriving at your conversations.
   *
   * But this page is also arrived at sideways. `/chat/<slug>?session=<id>` is
   * what internal/chatnotify puts in an inbox item, what `crewship open`
   * builds, and what every routines / crews / dashboard link points at. A
   * session of any other kind is then not in the fan-out at all — and the
   * surface had no way to say so. The transcript rendered, the column showed a
   * Direct list that did not contain it, nothing was selected, and the
   * connection bar lost its origin chip, because `activeThread` resolves out of
   * the same fan-out. Silently absent, exactly the failure `threadErrors`
   * exists to prevent one layer down.
   *
   * So: when the scoped fan-out settles WITHOUT the session the URL named, ask
   * once what kind it is and move the scope to match.
   *
   * Three guards, and each one is load-bearing:
   *
   *  · It runs only on a MISS. A direct arrival — the overwhelming majority —
   *    costs nothing, because a fix for the sideways path must not become a
   *    tax on the main one.
   *  · `probedSessions` makes it once per session id, ever. Without it the
   *    effect is a loop by construction: the probe changes the scope, the
   *    scope re-runs the fan-out, the fan-out settles, the session is still
   *    absent (a freshly minted draft has no row until the first send), and
   *    round it goes.
   *  · A failed or empty probe changes nothing. The column stays where the
   *    reader put it; guessing a bucket is worse than not moving.
   */
  const probedSessions = useRef<Set<string>>(new Set())
  useEffect(() => {
    if (!sessionId || !agent || !workspaceId || !tree.threadsLoaded) return
    // Once the reader has said where they want to be, they have answered the
    // question this effect exists to ask.
    if (scopeChosenRef.current) return
    if (threadsByAgent[agent.id]?.some((t) => t.id === sessionId)) return
    // An agent whose list FAILED has an unknown history, not a missing
    // session. Probing would be asking a second question about the first
    // one's error.
    if (tree.threadErrors[agent.id]) return
    if (probedSessions.current.has(sessionId)) return
    probedSessions.current.add(sessionId)

    let cancelled = false
    void (async () => {
      try {
        const res = await apiFetch(
          `/api/v1/agents/${encodeURIComponent(agent.id)}/chats` +
            `?workspace_id=${encodeURIComponent(workspaceId)}&kind=all&limit=100`,
        )
        if (!res.ok || cancelled) return
        const rows: unknown = await res.json()
        if (!Array.isArray(rows) || cancelled) return
        const found = (rows as ChatTreeThread[]).find((t) => t.id === sessionId)
        if (!found) return
        const next = scopeForKind(classifyThread(found))
        if (!next) return
        // The session IS of this scope, just older than the page the fan-out
        // asked for (ten per agent, now honoured by the server): bring the
        // agent's whole page so the column, the origin chip and the kind can
        // name it. A different scope moves the strip, which refetches.
        if (next === scope) void tree.loadAllFor(agent.id).catch(() => {})
        else setScope(next)
      } catch {
        /* the column stays where it is, which is the honest answer */
      }
    })()
    return () => {
      cancelled = true
    }
  }, [sessionId, agent, workspaceId, tree, scope, threadsByAgent])

  const chatAgent: ChatAgent | null = useMemo(
    () =>
      agent
        ? {
            id: agent.id,
            name: agent.name,
            slug: agent.slug,
            crewId: agent.crew_id ?? null,
            avatarSeed: agent.avatar_seed ?? agent.slug,
            avatarStyle: agent.avatar_style ?? null,
            avatarUrl: agent.avatar_url ?? null,
          }
        : null,
    [agent],
  )

  // Local drafts are not server history. Show the selected draft only in
  // Direct, and retire its placeholder as soon as the persisted row arrives.
  const activeDraft = (scope === "direct" || scope === "all") && draftConversation?.id === sessionId &&
    !threadsByAgent[draftConversation.agent.id]?.some((t) => t.id === sessionId)
    ? draftConversation
    : null

  const sidebar = (
    <ConversationsSidebar
      agents={agents}
      threadsByAgent={threadsByAgent}
      // `useChatTreeData` distinguishes "failed" from "empty" precisely so the
      // column does not have to guess; dropping these two values on the floor
      // put the guess back and made every failure look like an empty history.
      loadError={tree.error}
      threadErrors={tree.threadErrors}
      onRetryRoster={tree.retryRoster}
      onRetryThreads={tree.retryThreads}
      threadsLoaded={tree.threadsLoaded}
      scope={scope}
      onScopeChange={chooseScope}
      // The fold: how many more each agent has on the server than the page
      // holds, and the way to fetch them.
      totalsByAgent={tree.totalsByAgent}
      onShowAll={tree.loadAllFor}
      // Totals for the scopes this fetch is deliberately NOT returning, so
      // every bucket carries a count the way /routines' status buckets do.
      kindCounts={tree.kindCounts}
      activeThreadId={humanConversationId ? null : sessionId}
      onUnifiedSelect={() => { setDrawerOpen(false); setV5Step("thread") }}
      draftConversation={humanConversationId ? null : activeDraft}
      onSelectThread={(a, t) => {
        selectThread(a, t)
        setDrawerOpen(false)
        setV5Step("thread")
      }}
      onStartConversation={(a) => {
        startConversation(a)
        setDrawerOpen(false)
        setV5Step("thread")
      }}
      // Same control, same corner, both sizes — it just puts the column away
      // in whichever way the column exists here: folded to a rail on desktop,
      // dismissed on a phone, where the column IS the drawer.
      onToggleCollapse={isMobile ? () => setDrawerOpen(false) : () => setLeftCollapsed(true)}
      collapseLabel={isMobile ? "Close conversations" : undefined}
      pickerSignal={pickerSignal}
      onPickerHandled={() => setPickerSignal(0)}
    />
  )

  const conversation =
    unified?.selectedId ? <UnifiedConversationPanel onBack={() => (v5 ? setV5Step("list") : setDrawerOpen(true))} /> : agent && sessionId ? (
      <ChatAgentProvider agent={chatAgent}>
        <ChatPanel
          key={`${workspaceId}:${agent.id}:${sessionId}`}
          agentId={agent.id}
          agentName={agent.name}
          agentSlug={agent.slug}
          agentRole={agent.role_title ?? null}
          // The agent's own chips, from the roster row we already hold. Without
          // it every configured agent falls back to the generic role pack.
          suggestedPrompts={agent.suggested_prompts ?? null}
          // Same record, same trip. `null` says "this agent has no forms",
          // which is an answer — leaving the prop off says "I don't know", and
          // the panel goes and asks the server once per conversation.
          askForms={agent.ask_forms ?? null}
          // Where this conversation came from (UI · CLI · WEBHOOK · CRON ·
          // AGENT). It is the connection bar's origin chip, and it is the only
          // place the surface says that a thread was opened by a cron routine
          // rather than by a person.
          sessionOrigin={activeThread?.origin ?? null}
          // Who you are talking to (the agent strip) and what kind of
          // conversation this is (a routine step is a transcript, not
          // something to "start").
          agentMeta={agent}
          sessionKind={activeThread ? classifyThread(activeThread) : "direct"}
          sessionId={sessionId}
          // Minted here and not sent yet: the server has no row to read, so the
          // panel waits for its first send instead of probing the id (#4369).
          draft={draftConversation?.id === sessionId && !sentDraftsRef.current.has(sessionId) && !threadsByAgent[agent.id]?.some((t) => t.id === sessionId)}
          initialInput={handoffForThisSession ? handoff?.prompt : undefined}
          autoSendInitial={handoffForThisSession && !handoff?.draft}
          pageContextSlug={pageHandoffForThisSession ? pageHandoff : undefined}
          proposalRequest={proposalHandoffForThisSession ? proposalHandoff : undefined}
          mobilePanel={isMobile && !v5 ? mobilePanel : undefined}
          onMobilePanelChange={setMobilePanel}
          design={v5 ? "v5" : undefined}
          onSessionAttention={v5 ? onSessionAttention : undefined}
          onSessionRunning={v5 ? onSessionRunning : undefined}
          onSessionHeld={v5 ? onSessionHeld : undefined}
          // F0 recovery screens under v5: "Couldn't load this conversation" / "This conversation isn't available".
          recoveryStates={v5}
          onBackToChats={v5 ? () => {
            clearRoom?.()
            setSessionId(null)
            setAgentSlug(null)
            setV5Step("list")
            const workspaceParam = new URLSearchParams(window.location.search).get("workspace_id")
            window.history.pushState(null, "", workspaceParam ? `/chat?${new URLSearchParams({ workspace_id: workspaceParam })}` : "/chat")
          } : undefined}
          sessionTitle={activeThread?.title ?? null}
          onSessionRenamed={() => tree.retryThreads()}
          onNewConversation={() => startConversation(agent)}
          onSend={handleSend}
          onSheetFromFile={handleSheetFromFile}
          onSheetExpandedChange={setSheetExpanded}
          onReplySettled={handleReplySettled}
        />
      </ChatAgentProvider>
    ) : tree.agents === null ? (
      <div className="h-full p-6">
        <Skeleton className="h-full w-full rounded-xl" />
      </div>
    ) : (
      <div className="grid h-full place-items-center px-6 text-center">
        <div className="max-w-sm">
          <p className="text-body text-foreground">Pick a conversation</p>
          {/* The list is a closed drawer on a phone and a folded column on
              a desktop: point at it only while it is on screen, and open it
              otherwise (#3869). */}
          <p className="mt-1 text-label text-muted-foreground">
            {isMobile || leftCollapsed
              ? "Or start one with an agent."
              : "Or start one with an agent from the list on the left."}
          </p>
          {(isMobile || leftCollapsed) && (
            <Button
              type="button"
              size="sm"
              variant="outline"
              className="mt-3"
              data-testid="chat-empty-show-list"
              onClick={() => (isMobile ? setDrawerOpen(true) : setLeftCollapsed(false))}
            >
              Open conversation list
            </Button>
          )}

        </div>
      </div>
    )

  const allSessions = tree.kindCounts
    ? Object.values(tree.kindCounts).reduce((sum, count) => sum + count, 0)
    : Object.values(threadsByAgent).reduce((sum, threads) => sum + threads.length, 0)
  const subbar = <SubBar
    icon={MessageSquare}
    // On a phone the Crews path gives way to this title, so it names who
    // you are talking to (#3871); the desktop keeps the path above it.
    title={isPhone && agent ? agent.name : "Chat"}
    description={chatSubbarDescription(agents?.length ?? 0, allSessions)}
    ariaLabel="Chat"
    leading={isMobile ? <button type="button" onClick={() => setDrawerOpen(true)} aria-label="Show conversations" className="rounded p-1.5 text-muted-foreground hover:text-foreground"><Menu className="size-4" /></button> : undefined}
    actions={<>
      <UnifiedNewChatMenu subbar onAgent={() => { setPickerSignal((value) => value + 1); setLeftCollapsed(false); if (isMobile) setDrawerOpen(true) }} />
    </>}
  />

  /**
   * Below 900px a left column is not a column.
   *
   * The threshold is the surface's own (`CHAT_TREE_BREAKPOINT`), not the app's
   * phone breakpoint: 280px of conversations beside a transcript survives an
   * 800px window and does not survive a 390px one. The column becomes an
   * overlay drawer reached from a header button, and ChatPanel is handed the
   * `mobilePanel` prop for chat/artifacts/work/memory — on
   * desktop those panels live side by side in the panel's own right rail, so
   * the strip would be a duplicate there.
   */
  if (v5) {
    const openNewChat = (agentRef?: string | null) => {
      const open = () => {
        clearRoom?.()
        setV5NewChat({ agent: agentRef ?? null })
        setV5Step("thread")
        window.history.pushState(null, "", newChatHref(agentRef, window.location.search))
      }
      if (navigationAllowed(open)) open()
    }
    const roster = agents ?? []
    const list = (
      <V5ConversationList
        agents={agents}
        threadsByAgent={threadsByAgent}
        loadError={tree.error}
        threadErrors={tree.threadErrors}
        onRetryRoster={tree.retryRoster}
        onRetryThreads={tree.retryThreads}
        threadsLoaded={tree.threadsLoaded}
        scope={scope}
        onScopeChange={chooseScope}
        totalsByAgent={tree.totalsByAgent}
        onShowAll={tree.loadAllFor}
        activeThreadId={humanConversationId || v5NewChat ? null : sessionId}
        draftConversation={humanConversationId || v5NewChat ? null : activeDraft}
        onUnifiedSelect={() => { setV5NewChat(null); setV5Step("thread") }}
        onSelectThread={(a, t) => { setV5NewChat(null); selectThread(a, t); setV5Step("thread") }}
        onStartConversation={(a) => { setV5NewChat(null); startConversation(a); setV5Step("thread") }}
        // N8: the focused agent's "New session" opens New chat with that agent chosen.
        onNewSession={(a) => openNewChat(a.slug)}
        // Asks / approval come from each opened chat's decisions; interrupted has no server source yet.
        threadStates={v5ThreadStates}
        sessionRunning={v5Running}
        // Desktop: the SecondaryPanel around the list folds it and draws the collapse control.
        collapsed={false}
        onToggleCollapse={isMobile ? () => setLeftCollapsed((c) => !c) : undefined}
        layout={isPhone ? "phone" : "desktop"}
      />
    )
    // Wait for the roster: the page preselects the agent the URL names from it.
    const newChatPage = v5NewChat && workspaceId && agents ? (
      <V5NewChatHost
        key={v5NewChat.agent ?? ""}
        workspaceId={workspaceId}
        agents={roster}
        initialAgentId={v5NewChat.agent}
        onStarted={({ chatId, agentId }) => {
          const a = roster.find((r) => r.id === agentId)
          setV5NewChat(null)
          if (!a) return
          // The chat exists and its first message is saved: open it as any
          // other thread, so ChatPanel loads its history (no draft, no resend).
          setAgentSlug(a.slug)
          setSessionId(chatId)
          setV5Step("thread")
          writeUrl(a.slug, chatId, false)
          tree.retryThreads()
        }}
        onOpenRoom={(roomId) => { setV5NewChat(null); unified?.select(roomId); setV5Step("thread") }}
        onRestrictedMember={({ agentId, text, files }) => {
          // Restricted members cannot use the one-step start: today's path, a
          // draft session whose panel sends the message once it is connected.
          // With files picked the text stays unsent in that composer, next to
          // the files it uploads (N5a), and the person sends both.
          const a = roster.find((r) => r.id === agentId)
          if (!a) return
          setV5NewChat(null)
          handoffConsumedRef.current = true
          handoffSessionRef.current = null
          setHandoff({ prompt: text, draft: files.length > 0 })
          startConversation(a, false)
          setV5Step("thread")
        }}
      />
    ) : null
    return (
      <ChatV5Layout
        list={list}
        conversation={newChatPage ?? conversation}
        onNewChat={() => openNewChat(agent?.slug ?? null)}
        description={chatSubbarDescription(agents?.length ?? 0, allSessions)}
        compact={isMobile}
        step={!agent && !unified?.selectedId && !newChatPage ? "list" : v5Step}
        onStepChange={(step) => { setV5Step(step); if (step === "list") setV5NewChat(null) }}
        collapsed={leftCollapsed}
        onCollapsedChange={setLeftCollapsed}
        threadTitle={newChatPage ? "New chat" : agent?.name}
        phone={isPhone}
      />
    )
  }

  if (isMobile) {
    return (
      <div className="flex h-full min-h-0 flex-col overflow-hidden bg-card">
        {subbar}

        {!humanConversationId && <Segmented
          value={mobilePanel}
          onChange={setMobilePanel}
          options={MOBILE_PANELS}
          ariaLabel="Chat panel"
          size="xs"
          fill
          className="rounded-none border-x-0 border-t-0"
        />}

        <div className="surface-pane min-h-0 flex-1 overflow-hidden">{conversation}</div>

        {drawerOpen && (
          <>
            <button
              type="button"
              // Distinct from the toolbar's own "Close conversations", the
              // way routines-layout names its backdrop "Close routine list":
              // two controls that do the same thing may share a purpose, but
              // a reader tabbing through should not hear one name twice with
              // nothing to tell them apart.
              aria-label="Close conversation list"
              className="fixed inset-0 z-30 bg-black/50"
              onClick={() => setDrawerOpen(false)}
            />
            <div className="fixed inset-y-0 left-0 z-40 flex bg-card">
              {/* No floating close button. It used to sit `absolute right-2
                  top-3` over the column, which was survivable while the only
                  thing under it was a search field — and became a collision
                  the moment the toolbar gained Filter, because that button is
                  at exactly that corner. Two controls stacked on one tap
                  target on the surface where taps are least precise.

                  The drawer closes through the toolbar's own collapse button
                  instead (wired below to `setDrawerOpen`), which is the same
                  control in the same place as on desktop, plus the backdrop. */}
              <div className="w-[280px]">{sidebar}</div>
            </div>
          </>
        )}
      </div>
    )
  }

  return (
    /**
     * Chrome is one colour; the conversation is the other.
     *
     * `bg-card`, and specifically because that is what the rest of the app
     * chrome already is: measured in the browser, the app rail, the top bar
     * and this column all compute to the SAME value. A left column painted
     * `bg-background` is the one strip of near-black in a row of grey, and it
     * reads as a hole rather than as part of the frame.
     *
     * Which leaves the conversation needing to be the thing that is not
     * chrome, and it is: `.surface-pane` is lifted above `--card`, so the
     * centre is a raised reading surface inside a card-coloured frame.
     */
    <div className="flex h-full min-h-0 flex-col overflow-hidden bg-card">
      {subbar}
      <div className="flex min-h-0 flex-1 overflow-hidden">
      {/* The column's frame, matching /routines and /issues: the aside owns
          the width and the rule, the explorer inside owns the content. */}
      <aside
        className={cn(
          "shrink-0 overflow-hidden border-r border-foreground/[0.06] transition-all",
          leftCollapsed ? SIDEBAR_WIDTH_COLLAPSED : "w-[280px]",
        )}
      >
        {leftCollapsed ? (
          <div className="flex h-full flex-col items-center pt-1.5">
            <SidebarCollapseButton collapsed onToggle={() => setLeftCollapsed(false)} />
          </div>
        ) : (
          sidebar
        )}
      </aside>
      {/* The pane is on this element and this element does not scroll — the
          scroll containers are inside it. On a scroll container the gradient
          stretches to the full document height and the top highlight, which
          is the entire point of the treatment, leaves the screen. */}
      <div className="surface-pane min-h-0 min-w-0 flex-1 overflow-hidden">{conversation}</div>
      </div>
    </div>
  )
}
