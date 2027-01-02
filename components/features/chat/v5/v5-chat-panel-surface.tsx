"use client"

import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from "react"
import type { ChatAttachment } from "@/lib/crew-files/origins"
import type { ChatTurn } from "@/hooks/use-chat"
import type { WSReason } from "@/hooks/use-websocket"
import { getModelLabel } from "@/lib/cli-adapters"
import { AgentWithoutCrewContext, AttachmentAudienceContext } from "../composer/attachment-audience"
import type { AgentStripAgent } from "../agent-strip"
import type { ChatKind } from "../chat-kind"
import { VirtualConversation } from "../virtual-conversation"
import { V5ChatSurface } from "./v5-chat-surface"
import { PrivateChatNote } from "./private-chat-note"
import { useDrawerStore } from "@/stores/drawer-store"
import { V5Composer } from "./composer/v5-composer"
import { V5ConnectionLost } from "./states/v5-connection-lost"
import { V5EmptySession } from "./states/v5-empty-session"
import { V5HandedWork } from "./states/v5-handed-work"
import { V5InterruptedBlock, V5StoppedLabel, V5StopNotice } from "./states/v5-run-states"
import { V5ModelRetryLive } from "./states/v5-model-retry-live"
import type { ContextReport, ModelRetry } from "@/lib/chat-v5-api"
import { V5ContextMeter } from "./composer/v5-context-meter"
import { useAnswerVersions } from "./thread/use-answer-versions"
import { V5SummaryDivider, summaryDividerIndex } from "./thread/v5-summary-divider"
import type { RunStateView } from "@/hooks/use-run-state"
import { V5RunPreflight, v5RunBlock } from "./states/v5-run-preflight"
import { V5JumpToLatest, useNewSinceAway } from "./thread/v5-jump-to-latest"
import { V5RenameDialog } from "./thread/v5-rename-dialog"
import { V5RunAnnouncer } from "./thread/v5-run-announcer"
import { V5Thread, V5_COLUMN, V5_SCROLLER_FOCUS, needsPendingMark } from "./thread/v5-thread"
import { V5ThreadHeader } from "./thread/v5-thread-header"
import { V5Turn } from "./thread/v5-turn"
import { V5Working, useWorkingSince } from "./thread/v5-working"
import { isStoppedTurn } from "./thread/v5-turn-model"
import { V5RoutineOrigin } from "./thread/v5-routine-origin"
import { useChatRunPreflight } from "../run-preflight"
import { V5RunHeldContext, type V5RunHeld } from "./composer/run-held"
import type { V5AgentCardAgent } from "./thread/v5-agent-card"
import { V5TurnCards, type V5CardContext } from "./cards"
import { memoryReviewOf } from "@/lib/chat-v5-api"

export interface V5ChatPanelSurfaceProps {
  agentId: string
  agentSlug: string
  agentName?: string
  agentMeta: AgentStripAgent | null
  sessionId: string
  sessionKind: ChatKind
  sessionTitle?: string | null
  onSessionRenamed?: (sessionId: string, title: string) => void
  workspaceId?: string
  currentUserId: string | null
  canChat: boolean
  isPrivate: boolean
  executionProfile: "trusted" | "restricted" | "pending"
  turns: ChatTurn[]
  turnKeys: string[]
  isStreaming: boolean
  stopping: boolean
  historyLoading: boolean
  historyDenied: boolean
  /** The opt-in react-virtuoso list (crewship.virtualChat). */
  virtual: boolean
  pinNonce: number
  lastUserTurnId: string | null
  connectionStatus: string
  connectionReason?: WSReason | null
  retryConnection?: () => void
  onCopy: (text: string) => Promise<boolean>
  onAnswerAgain?: () => void
  /** V9: edit the person's last message (ChatPanel's editAndResend over the edit-last route); absent, no message can be edited. */
  onEditLast?: (turnId: string, content: string) => void
  /** Moves a message that was not confirmed as sent back into the box. */
  onTakeBack?: (turnId: string) => void
  onContinue?: () => void
  /** useRunState over the server's run state (F0): Stopped, interrupted, Continue, "Everything above is saved." */
  runView: RunStateView
  /** A run has started and may still be going (hooks/use-run-state.ts runHasStarted): it can be stopped whatever holds the next one. */
  runStarted: boolean
  onOpenAttachment?: (path: string) => void
  /** ChatPanel's openFilePreview, for files the agent produced. */
  onFileClick: (path: string) => void
  /** Shows the chat's copy of a file the agent made in the right panel. */
  onOpenDocument?: (att: ChatAttachment) => void
  renderEntityCards: (turn: ChatTurn) => ReactNode
  /** The chat's v5 card context (v5/cards/README.md). */
  cards?: V5CardContext
  resolveAuthorName: (userId: string) => string | null
  resolveAskProvenance?: (content: string) => string | null
  sendAgain?: { turnId: string; label?: string; run: () => void }
  suggestions: string[]
  onPickSuggestion: (prompt: string) => void
  suggestionsDisabled: boolean
  onNewConversation?: () => void
  onCommands: () => void
  onExport: () => void
  /** PANEL's region (V5ChatPanelRegion): rail, panel and the hosted document. Its state lives in useDrawerStore. */
  rightPanel?: ReactNode
  /** The live model_retry of this run (B3). */
  modelRetry?: ModelRetry | null
  /** The newest context report (B5): the summary divider (V13) and the context meter (V14). */
  contextReport?: ContextReport | null
  /** Queued messages (B4), shown above the box. */
  queue?: ReactNode
  /** The run preflight says the agent cannot run here (or no longer), for the list row (owner, 3 Dec). */
  onRunHeld?: (sessionId: string, held: V5RunHeld) => void
  /** A send during a run is queued, not refused. */
  queueing?: boolean
  credentialWillAnswerAfter: boolean
  /** A message of this chat was kept, not run, for a missing model credential (B9). */
  credentialMessageKept?: boolean
  verifiedChatReadScope: boolean
  /** F0's recovery screen (history load error, conversation unavailable): replaces the empty session. */
  recovery?: ReactNode
  /** The conversation is not available: no composer, only the recovery notice. */
  hideComposer?: boolean
  unavailable: ReactNode
  sharedRestrictedChat: boolean
  runCheck?: ReactNode
  threadFooter: ReactNode
  aboveComposer: ReactNode
  composer: ReactNode
  overlays: ReactNode
}

/**
 * Whether this chat had history when it first loaded (V12). Decided once per
 * chat, after its own history read: the first render of a newly opened chat
 * can still carry the previous chat's state, so the choice waits for this
 * chat's read to start and finish. The list then does not switch when the
 * first turn appears or a reload clears the turns for a moment, so the
 * reader's scroll, focus and pin survive. Undecided means V5Thread.
 */
export function useStableListChoice(sessionId: string, historyLoading: boolean, turnCount: number): boolean {
  const [choice, setChoice] = useState<{ key: string; sawLoading: boolean; hadTurns: boolean | null }>({ key: sessionId, sawLoading: historyLoading, hadTurns: null })
  if (choice.key !== sessionId) {
    const next = { key: sessionId, sawLoading: historyLoading, hadTurns: null }
    setChoice(next)
    return false
  }
  if (choice.hadTurns === null) {
    if (historyLoading && !choice.sawLoading) setChoice({ ...choice, sawLoading: true })
    else if (!historyLoading && choice.sawLoading) {
      setChoice({ ...choice, hadTurns: turnCount > 0 })
      return turnCount > 0
    }
    return false
  }
  return choice.hadTurns
}

function VirtualJump({ atBottom, jump, count }: { atBottom: boolean; jump: () => void; count: number }) {
  const newCount = useNewSinceAway(atBottom, count)
  return atBottom ? null : <V5JumpToLatest newCount={newCount} onJump={jump} />
}

/**
 * ChatPanel's v5 render (PRD V1–V16): the header, the reading column, the
 * composer and the right-panel slot, from the values ChatPanel already holds.
 * It owns only view state: the right panel's open/tab, the file it shows, and
 * the rename dialog.
 */
export function V5ChatPanelSurface(props: V5ChatPanelSurfaceProps) {
  const {
    agentId, agentSlug, agentName, agentMeta, sessionId, sessionKind, sessionTitle, onSessionRenamed, workspaceId, currentUserId, canChat,
    isPrivate, executionProfile, turns, turnKeys, isStreaming: runActive, stopping, historyLoading, virtual, pinNonce, lastUserTurnId,
    connectionStatus, connectionReason, retryConnection, onCopy, onAnswerAgain, onEditLast, onTakeBack, onContinue, runView, runStarted, onOpenAttachment, onFileClick, onOpenDocument,
    renderEntityCards, cards: chatCards, resolveAuthorName, resolveAskProvenance, sendAgain, suggestions, onPickSuggestion, suggestionsDisabled,
    onNewConversation, onCommands, onExport, rightPanel, modelRetry, contextReport, queue, onRunHeld, queueing = false, credentialWillAnswerAfter, credentialMessageKept = false, verifiedChatReadScope,
    recovery, hideComposer = false, unavailable, sharedRestrictedChat, runCheck, threadFooter, aboveComposer, composer, overlays,
  } = props
  // The header's red "Can't run" (reference 07) reads the same preflight the block above the composer reads (one request, shared cache).
  const readsPreflight = !!canChat && !!verifiedChatReadScope
  const preflight = useChatRunPreflight({ chatId: sessionId, workspaceId: workspaceId ?? "", userId: currentUserId ?? "", enabled: readsPreflight })
  const runBlock = v5RunBlock(preflight.data)
  // The block holds the next run. One that already started is going or stuck, and the person has to be able to stop it.
  const cannotRun = !runStarted && (runBlock === "missing_credential" || runBlock === "login_expired" || runBlock === "budget_reached")
  // One cause, one message (PRD ch. 7): a run held by a missing credential or
  // a spent budget is waiting, not working. The thread, header and announcer
  // say nothing about working; the block above the composer says why. The
  // composer keeps the server's run state (Stop, queueing).
  // A held run may be over: the thread says so (V5StopNotice) instead of "working".
  const isStreaming = runActive && !cannotRun && (runView.kind !== "held" || stopping)
  // An expired provider login leaves the agent without a usable model
  // credential: the queue and the cards say it as the missing credential.
  const held: V5RunHeld = cannotRun ? (runBlock === "login_expired" ? "missing_credential" : runBlock) : null
  useEffect(() => { if (sessionId && onRunHeld && preflight.data) onRunHeld(sessionId, held) }, [sessionId, onRunHeld, held, preflight.data])
  // Approvals wait for the run to be able to start (render.tsx).
  const cards = useMemo(() => chatCards ? { ...chatCards, runBlocked: held } : undefined, [chatCards, held])
  // A run that ends on a question (ask_person) or an approval leaves a decision
  // behind: read the chat's decisions again when the run ends, so its card shows
  // without waiting for a hint that may not reach this page.
  const reconcileDecisions = chatCards?.reconcileDecisions
  const runWasActive = useRef(runActive)
  useEffect(() => {
    const ended = runWasActive.current && !runActive
    runWasActive.current = runActive
    if (ended) reconcileDecisions?.()
  }, [runActive, reconcileDecisions])
  // One source of truth for the panel: the drawer store PANEL's region reads.
  const rightOpen = useDrawerStore((s) => s.open)
  const [renameOpen, setRenameOpen] = useState(false)
  const [localTitle, setLocalTitle] = useState<{ sid: string; title: string } | null>(null)
  // V8: earlier answers per live run, and the version picked per run (the newest unless chosen).
  const versionChains = useAnswerVersions({ sessionId, workspaceId, turns, isStreaming, enabled: canChat && !historyLoading })
  const [pickedVersion, setPickedVersion] = useState<{ sid: string; byRun: Record<string, number> }>({ sid: sessionId, byRun: {} })
  const picked = pickedVersion.sid === sessionId ? pickedVersion.byRun : {}
  const pickVersion = useCallback((runId: string, index: number) => {
    setPickedVersion((prev) => ({ sid: sessionId, byRun: { ...(prev.sid === sessionId ? prev.byRun : {}), [runId]: index } }))
  }, [sessionId])
  const dividerAt = summaryDividerIndex(turns, contextReport)

  const name = agentName ?? agentMeta?.name ?? "Agent"
  const panelAvailable = !!rightPanel && executionProfile === "trusted"
  const openAttachment = useCallback((path: string) => {
    if (onOpenAttachment) { onOpenAttachment(path); return }
    const drawer = useDrawerStore.getState()
    drawer.setActiveTab("files")
    drawer.setOpen(true)
  }, [onOpenAttachment])
  const attachmentHandler = executionProfile === "trusted" && (onOpenAttachment || panelAvailable) ? openAttachment : undefined

  const lastTurn = turns[turns.length - 1]
  // One clock per run for every working line (pending mark, then the reply's turn).
  const workingSince = useWorkingSince(sessionId, isStreaming || !!lastTurn?.isStreaming, lastTurn?.isStreaming ? lastTurn.runId : undefined, !historyLoading)
  // The working row before the reply has its own turn counts from the person's message.
  const pendingSince = turns.findLast((turn) => turn.role === "user")?.timestamp
  const stopped = !!lastTurn && lastTurn.role === "assistant" && (isStoppedTurn(lastTurn) || runView.kind === "stopped")
  // A run that ended before any reply: its state goes under the person's message.
  const orphanRunState = !!lastTurn && lastTurn.role === "user" && !isStreaming
    ? runView.kind === "stopped" ? <V5StoppedLabel />
      : runView.kind === "interrupted" ? <V5InterruptedBlock agentName={name} partialSaved={!!runView.savedNote} onContinue={runView.canContinue ? onContinue : undefined} cause={runView.cause} at={runView.at} />
      : null
    : null
  const stopNotice = !stopping && (runView.kind === "held" || (runView.kind === "stopped" && runView.stopState)) ? <V5StopNotice stopState={runView.stopState} survivedRestart={runView.kind === "held" ? runView.survivedRestart : undefined} actions={runCheck} /> : null
  // Stopping this agent leaves the agents it handed work to at work.
  const handedWork = runView.kind === "stopped" && !isStreaming && !stopping ? <V5HandedWork key={sessionId} chatId={sessionId} workspaceId={workspaceId} /> : null
  // The person's message that opened each exchange, for the cards anchored to it.
  const triggers: (string | undefined)[] = []
  let trigger: string | undefined
  for (const turn of turns) {
    if (turn.role === "user") trigger = turn.originalMessageId ?? turn.id
    triggers.push(trigger)
  }
  // Where each exchange's cards mount: after the assistant turn that ends it,
  // or, when its run produced no reply, under the person's message itself.
  const replied = new Set<number>()
  let currentUser = -1
  turns.forEach((turn, idx) => {
    if (turn.role === "user") currentUser = idx
    else if (turn.role === "assistant" && currentUser >= 0) replied.add(currentUser)
  })
  const endsExchange = (turn: ChatTurn, idx: number) => turn.role === "assistant"
    ? idx === turns.length - 1 || turns[idx + 1]?.role === "user"
    : turn.role === "user" && !replied.has(idx)
  const runOfTrigger = (id: string | undefined) => id ? cards?.decisions.find((ref) => ref.anchor.trigger_message_id === id)?.anchor.run_id : undefined
  const slots = turns.flatMap((turn, idx) => endsExchange(turn, idx)
    ? [{ runId: turn.role === "assistant" ? turn.runId : runOfTrigger(triggers[idx]), trigger: triggers[idx] }] : [])
  // Cards no turn anchors (their run and message are not in the loaded thread): after the last turn, never only in Work.
  const strayDecisions = cards ? cards.decisions.filter((ref) => !slots.some((slot) => (slot.runId && ref.anchor.run_id === slot.runId) || (slot.trigger && ref.anchor.trigger_message_id === slot.trigger))) : []
  const strayDocuments = cards?.documents?.filter((doc) => !slots.some((slot) => slot.runId === doc.run_id)) ?? []
  const strayRuns = [...new Set([...strayDecisions.map((ref) => ref.anchor.run_id), ...strayDocuments.map((doc) => doc.run_id)])]
  const strayCards = cards && strayRuns.length > 0 && !historyLoading
    ? <div className="flex flex-col" data-testid="v5-stray-cards">
        {strayRuns.map((runId) => <V5TurnCards key={runId} runId={runId} ctx={{ ...cards, decisions: strayDecisions, documents: strayDocuments }} />)}
      </div>
    : null
  const lastUserId = turns.findLast((t) => t.role === "user")?.id
  // "Remember from this chat": while the agent reads the chat, the working line says so.
  const rememberLabel = `${name} is reading this chat for things to remember…`
  const reviewRun: boolean[] = []
  let inReview = false
  for (const turn of turns) {
    if (turn.role === "user") inReview = !!memoryReviewOf(turn.metadata)
    reviewRun.push(inReview)
  }
  const lastIsReview = !!memoryReviewOf(turns.findLast((t) => t.role === "user")?.metadata)
  const remember = chatCards?.memoryReview?.request
  const onRemember = useMemo(() => remember ? () => { void remember() } : undefined, [remember])
  const renderTurn = (live: ChatTurn, idx: number) => {
    const earlier = live.role === "assistant" && live.runId && !live.isStreaming ? versionChains.get(live.runId) : undefined
    const count = earlier ? earlier.length + 1 : 1
    const index = earlier && live.runId ? Math.min(picked[live.runId] ?? count - 1, count - 1) : 0
    const turn = earlier && index < count - 1 ? earlier[index] : live
    const newest = turn === live
    return <>
    {dividerAt === idx && contextReport && <V5SummaryDivider target={{ agentId, chatId: sessionId, workspaceId }} report={contextReport} agentName={name} />}
    <V5Turn
      versions={earlier && live.runId ? { index, count, onSelect: (i) => pickVersion(live.runId as string, i) } : undefined}
      cards={cards}
      exchangeEnd={endsExchange(turn, idx)}
      triggerMessageId={triggers[idx]}
      workingLabel={reviewRun[idx] ? rememberLabel : undefined}
      cardsRunId={turn.role === "user" ? runOfTrigger(triggers[idx]) : undefined}
      turn={turn}
      isLast={idx === turns.length - 1}
      workingSince={workingSince}
      agentId={agentId}
      agentName={name}
      chatId={sessionId}
      workspaceId={workspaceId}
      executionProfile={executionProfile}
      canRememberFeedback={verifiedChatReadScope && isPrivate}
      onCopy={onCopy}
      onAnswerAgain={idx === turns.length - 1 && newest && (turn.role === "assistant" || (turn.role === "system" && turn.parts[0]?.type === "error")) ? onAnswerAgain : undefined}
      onEditMessage={onEditLast && live.role === "user" && live.id === lastUserId ? (content) => onEditLast(live.id, content) : undefined}
      onTakeBack={onTakeBack}
      onContinue={onContinue}
      runView={newest ? runView : undefined}
      stopping={stopping}
      connected={connectionStatus === "connected"}
      onOpenAttachment={attachmentHandler}
      onFileClick={onFileClick}
      onOpenDocument={onOpenDocument}
      resolveAuthorName={resolveAuthorName}
      resolveAskProvenance={resolveAskProvenance}
      sendAgain={sendAgain?.turnId === turn.id ? sendAgain : undefined}
      entityCards={renderEntityCards(live)}
    />
    </>
  }

  const empty = recovery ? recovery : agentMeta && canChat && sessionKind === "direct"
    ? <V5EmptySession agent={agentMeta as V5AgentCardAgent} suggestions={suggestions} disabled={suggestionsDisabled} onPick={onPickSuggestion} />
    : <p className="py-12 text-center text-body text-muted-foreground">{canChat ? "Nothing has been written here yet." : "Chat has not been shared with you."}</p>
  const routineOrigin = sessionKind === "direct" ? <V5RoutineOrigin workspaceId={workspaceId} agentId={agentId} sessionId={sessionId} /> : null
  // No "incomplete record" line here (PRD kap. 7): a run's own state (Stopped, interrupted, its error) is said on its
  // turn, once. The audit archive's completeness is the classic chat's notice, not a second sign of the same cause.

  const hadHistory = useStableListChoice(sessionId, historyLoading, turns.length)
  const useVirtualList = virtual && hadHistory

  const thread = useVirtualList ? (
    <VirtualConversation
      turns={turns}
      workspaceId={workspaceId}
      sessionId={sessionId}
      agentId={agentId}
      agentName={name}
      canChat={canChat}
      historyLoading={historyLoading}
      isStreaming={isStreaming}
      animateAfter={0}
      onCopy={onCopy}
      onFileClick={onFileClick}
      resolveAuthorName={resolveAuthorName}
      rowClassName={`${V5_COLUMN} pb-6 [@media(max-height:640px)]:pb-2 max-md:in-data-typing:pb-2`}
      testId="v5-thread"
      scrollerClassName={V5_SCROLLER_FOCUS}
      keepListWhenEmpty
      pinNonce={pinNonce}
      pinTurnId={lastUserTurnId}
      header={routineOrigin ? <div className={`${V5_COLUMN} pt-6`}>{routineOrigin}</div> : undefined}
      renderTurn={renderTurn}
      renderJump={({ atBottom, jump }) => <VirtualJump atBottom={atBottom} jump={jump} count={turns.length} />}
      footer={<div className="flex flex-col gap-4 pb-4 [@media(max-height:640px)]:pb-0 max-md:in-data-typing:pb-0">{needsPendingMark(turns, isStreaming) && <V5Working label={lastIsReview ? rememberLabel : "Working on it…"} startedAt={pendingSince} stopping={stopping} clock={workingSince} />}{orphanRunState}{stopNotice}{handedWork}{strayCards}{threadFooter}</div>}
    />
  ) : (
    <V5Thread
      sessionId={sessionId}
      turns={turns}
      turnKeys={turnKeys}
      renderTurn={renderTurn}
      isStreaming={isStreaming}
      stopping={stopping}
      empty={empty}
      header={routineOrigin}
      footer={<>{orphanRunState}{stopNotice}{handedWork}{strayCards}{threadFooter}</>}
      pinNonce={pinNonce}
      pinTurnId={lastUserTurnId}
      historyLoading={historyLoading}
      workingSince={workingSince}
      workingLabel={lastIsReview ? rememberLabel : undefined}
    />
  )

  const modelLabel = agentMeta?.llm_model ? getModelLabel(agentMeta.llm_model) : null
  const title = localTitle?.sid === sessionId ? localTitle.title : sessionTitle

  return (
    <V5ChatSurface
      chatKey={sessionId}
      loaded={!historyLoading && !!agentMeta && (!readsPreflight || preflight.isFetched)}
      header={agentMeta ? (
        <V5ThreadHeader
          agent={agentMeta as V5AgentCardAgent}
          sessionTitle={title}
          isPrivate={isPrivate}
          running={isStreaming}
          cannotRun={cannotRun}
          onNewSession={canChat ? onNewConversation : undefined}
          onRename={canChat && sessionKind === "direct" && turns.length > 0 ? () => setRenameOpen(true) : undefined}
          onCommands={onCommands}
          onExport={turns.length > 0 ? onExport : undefined}
          rightPanelOpen={panelAvailable ? rightOpen : undefined}
          onToggleRightPanel={panelAvailable ? () => useDrawerStore.getState().toggle() : undefined}
          onOpenMemory={panelAvailable ? () => { const drawer = useDrawerStore.getState(); drawer.setActiveTab("memory"); drawer.setOpen(true) } : undefined}
        />
      ) : (
        <header className="flex min-h-[52px] shrink-0 items-center border-b px-4 text-body font-semibold">{name}</header>
      )}
      notice={sharedRestrictedChat ? <p className="border-b px-4 py-2 text-label text-muted-foreground" role="note">Shared conversation: messages are visible to its participants and to workspace owners, admins and managers. Changing participants starts a new context.</p> : null}
      thread={<>{thread}<V5RunAnnouncer streaming={isStreaming} stopped={stopped} agentName={name} /></>}
      composer={hideComposer ? null : (
        <AttachmentAudienceContext.Provider value={agentMeta?.current_user_can_share_files && agentMeta.crew_id && agentMeta.crew?.name ? { crewId: agentMeta.crew_id, crewName: agentMeta.crew.name } : null}>
        <AgentWithoutCrewContext.Provider value={agentMeta?.crew_id === null}>
        {/* With little room it would push the newest reply out of view. The header's Private mark says the same meanwhile. */}
        {isPrivate && canChat && <div data-slot="private-chat-note-row" className={`${V5_COLUMN} pb-2 [@media(max-height:520px)]:hidden max-md:in-data-typing:hidden`}><PrivateChatNote userId={currentUserId} /></div>}
        <V5Composer
          agentName={name}
          modelLabel={modelLabel}
          isStreaming={runActive}
          queueing={queueing}
          held={cannotRun}
          heldMessageKept={cannotRun && runActive && credentialMessageKept}
          sessionId={sessionId}
          panelAvailable={panelAvailable}
          onOpenCommands={onCommands}
          onRemember={onRemember}
          contextMeter={<V5ContextMeter report={contextReport} />}
          above={<>
            <V5ConnectionLost status={connectionStatus} reason={connectionReason ?? null} onRetry={retryConnection} />
            {modelRetry && runActive && <V5ModelRetryLive retry={modelRetry} />}
            {unavailable}
            <V5RunHeldContext.Provider value={held}>{queue}</V5RunHeldContext.Provider>
            {canChat && verifiedChatReadScope && currentUserId && sessionId && workspaceId && (
              <V5RunPreflight
                key={`${workspaceId}:${sessionId}`}
                chatId={sessionId}
                workspaceId={workspaceId}
                userId={currentUserId}
                agentName={name}
                agentSlug={agentSlug}
                crewName={agentMeta?.crew?.name}
                crewSlug={agentMeta?.crew?.slug}
                messageKept={credentialMessageKept}
                willAnswerAfter={credentialWillAnswerAfter}
              />
            )}
            {aboveComposer}
          </>}
        >
          {composer}
        </V5Composer>
        </AgentWithoutCrewContext.Provider>
        </AttachmentAudienceContext.Provider>
      )}
      rightPanel={rightPanel}
      overlays={<>
        {overlays}
        {renameOpen && (
          <V5RenameDialog
            open={renameOpen}
            onOpenChange={setRenameOpen}
            agentId={agentId}
            sessionId={sessionId}
            workspaceId={workspaceId}
            currentTitle={title}
            onRenamed={(t) => { setLocalTitle({ sid: sessionId, title: t }); onSessionRenamed?.(sessionId, t) }}
          />
        )}
      </>}
    />
  )
}
