"use client"

import { useCallback, useState, type ReactNode } from "react"
import type { ChatTurn } from "@/hooks/use-chat"
import type { WSReason } from "@/hooks/use-websocket"
import { getModelLabel } from "@/lib/cli-adapters"
import type { AgentStripAgent } from "../agent-strip"
import type { ChatKind } from "../chat-kind"
import { VirtualConversation } from "../virtual-conversation"
import { V5ChatSurface } from "./v5-chat-surface"
import type { V5RightPanelRenderer, V5RightPanelTab } from "./v5-slots"
import { V5Composer } from "./composer/v5-composer"
import { V5ConnectionLost } from "./states/v5-connection-lost"
import { V5EmptySession } from "./states/v5-empty-session"
import { V5ModelRetry, type ModelRetryInfo } from "./states/v5-run-states"
import { V5RunPreflight } from "./states/v5-run-preflight"
import { V5JumpToLatest, useNewSinceAway } from "./thread/v5-jump-to-latest"
import { V5RenameDialog } from "./thread/v5-rename-dialog"
import { V5RunAnnouncer } from "./thread/v5-run-announcer"
import { V5Thread, V5_COLUMN, needsPendingMark } from "./thread/v5-thread"
import { V5ThreadHeader } from "./thread/v5-thread-header"
import { V5Turn } from "./thread/v5-turn"
import { V5Working } from "./thread/v5-working"
import { isStoppedTurn } from "./thread/v5-turn-model"
import type { V5AgentCardAgent } from "./thread/v5-agent-card"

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
  onContinue?: () => void
  partialSaved: boolean
  onOpenAttachment?: (path: string) => void
  renderEntityCards: (turn: ChatTurn) => ReactNode
  resolveAuthorName: (userId: string) => string | null
  resolveAskProvenance?: (content: string) => string | null
  sendAgain?: { turnId: string; label?: string; run: () => void }
  suggestions: string[]
  onPickSuggestion: (prompt: string) => void
  suggestionsDisabled: boolean
  onNewConversation?: () => void
  onCommands: () => void
  onExport: () => void
  renderRightPanel?: V5RightPanelRenderer
  modelRetry?: ModelRetryInfo | null
  credentialWillAnswerAfter: boolean
  verifiedChatReadScope: boolean
  incompleteRecord: boolean
  historyLoadError?: ReactNode
  unavailable: ReactNode
  sharedRestrictedChat: boolean
  threadFooter: ReactNode
  aboveComposer: ReactNode
  composer: ReactNode
  viewer: ReactNode
  viewerOpen: boolean
  overlays: ReactNode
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
    isPrivate, executionProfile, turns, turnKeys, isStreaming, stopping, historyLoading, virtual, pinNonce, lastUserTurnId,
    connectionStatus, connectionReason, retryConnection, onCopy, onAnswerAgain, onContinue, partialSaved, onOpenAttachment,
    renderEntityCards, resolveAuthorName, resolveAskProvenance, sendAgain, suggestions, onPickSuggestion, suggestionsDisabled,
    onNewConversation, onCommands, onExport, renderRightPanel, modelRetry, credentialWillAnswerAfter, verifiedChatReadScope,
    incompleteRecord, historyLoadError, unavailable, sharedRestrictedChat, threadFooter, aboveComposer, composer, viewer, viewerOpen, overlays,
  } = props
  const [rightOpen, setRightOpen] = useState(false)
  const [rightTab, setRightTab] = useState<V5RightPanelTab | null>(null)
  const [openFile, setOpenFile] = useState<string | null>(null)
  const [renameOpen, setRenameOpen] = useState(false)
  const [localTitle, setLocalTitle] = useState<{ sid: string; title: string } | null>(null)

  const name = agentName ?? agentMeta?.name ?? "Agent"
  const panelAvailable = !!renderRightPanel && executionProfile === "trusted"
  const openAttachment = useCallback((path: string) => {
    if (onOpenAttachment) { onOpenAttachment(path); return }
    setOpenFile(path)
    setRightTab("files")
    setRightOpen(true)
  }, [onOpenAttachment])
  const attachmentHandler = executionProfile === "trusted" && (onOpenAttachment || panelAvailable) ? openAttachment : undefined

  const lastTurn = turns[turns.length - 1]
  const stopped = !!lastTurn && lastTurn.role === "assistant" && isStoppedTurn(lastTurn)
  const renderTurn = (turn: ChatTurn, idx: number) => (
    <V5Turn
      turn={turn}
      isLast={idx === turns.length - 1}
      agentId={agentId}
      agentName={name}
      chatId={sessionId}
      workspaceId={workspaceId}
      executionProfile={executionProfile}
      onCopy={onCopy}
      onAnswerAgain={turn.role === "assistant" && idx === turns.length - 1 ? onAnswerAgain : undefined}
      onContinue={onContinue}
      partialSaved={partialSaved}
      stopping={stopping}
      onOpenAttachment={attachmentHandler}
      resolveAuthorName={resolveAuthorName}
      resolveAskProvenance={resolveAskProvenance}
      sendAgain={sendAgain?.turnId === turn.id ? sendAgain : undefined}
      entityCards={renderEntityCards(turn)}
    />
  )

  const empty = agentMeta && canChat && sessionKind === "direct"
    ? <V5EmptySession agent={agentMeta as V5AgentCardAgent} suggestions={suggestions} disabled={suggestionsDisabled} onPick={onPickSuggestion} />
    : <p className="py-12 text-center text-body text-muted-foreground">{canChat ? "Nothing has been written here yet." : "Chat has not been shared with you."}</p>
  const header = <>
    {historyLoadError}
    {incompleteRecord && <p role="status" className="text-label text-muted-foreground">A run in this conversation has an incomplete record.</p>}
  </>

  const thread = virtual ? (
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
      onFileClick={() => {}}
      resolveAuthorName={resolveAuthorName}
      rowClassName={`${V5_COLUMN} pb-6`}
      renderTurn={renderTurn}
      renderJump={({ atBottom, jump }) => <VirtualJump atBottom={atBottom} jump={jump} count={turns.length} />}
      footer={<div className="flex flex-col gap-4 pb-4">{header}{needsPendingMark(turns, isStreaming) && <V5Working label="Working on it…" stopping={stopping} />}{threadFooter}</div>}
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
      header={header}
      footer={threadFooter}
      pinNonce={pinNonce}
      pinTurnId={lastUserTurnId}
      historyLoading={historyLoading}
    />
  )

  const modelLabel = agentMeta?.llm_model ? getModelLabel(agentMeta.llm_model) : null
  const title = localTitle?.sid === sessionId ? localTitle.title : sessionTitle

  return (
    <V5ChatSurface
      header={agentMeta ? (
        <V5ThreadHeader
          agent={agentMeta as V5AgentCardAgent}
          sessionTitle={title}
          isPrivate={isPrivate}
          onNewSession={canChat ? onNewConversation : undefined}
          onRename={canChat && sessionKind === "direct" && turns.length > 0 ? () => setRenameOpen(true) : undefined}
          onCommands={onCommands}
          onExport={turns.length > 0 ? onExport : undefined}
          rightPanelOpen={panelAvailable ? rightOpen : undefined}
          onToggleRightPanel={panelAvailable ? () => setRightOpen((v) => !v) : undefined}
          onOpenMemory={panelAvailable ? () => { setRightTab("memory"); setRightOpen(true) } : undefined}
        />
      ) : (
        <header className="flex min-h-[52px] shrink-0 items-center border-b px-4 text-body font-semibold">{name}</header>
      )}
      notice={sharedRestrictedChat ? <p className="border-b px-4 py-2 text-label text-muted-foreground" role="note">Shared conversation: messages are visible to the explicit participants. Changing participants starts a new context.</p> : null}
      thread={<>{thread}<V5RunAnnouncer streaming={isStreaming} stopped={stopped} agentName={name} /></>}
      composer={
        <V5Composer
          agentName={name}
          modelLabel={modelLabel}
          isStreaming={isStreaming}
          above={<>
            <V5ConnectionLost status={connectionStatus} reason={connectionReason ?? null} onRetry={retryConnection} />
            {modelRetry && <V5ModelRetry retry={modelRetry} />}
            {unavailable}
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
                willAnswerAfter={credentialWillAnswerAfter}
              />
            )}
            {aboveComposer}
          </>}
        >
          {composer}
        </V5Composer>
      }
      rightPanel={panelAvailable ? renderRightPanel({
        sessionId, agentId, executionProfile, open: rightOpen, onOpenChange: setRightOpen,
        activeTab: rightTab, onTabChange: setRightTab, openFile,
      }) : null}
      rightPanelOpen={rightOpen}
      viewer={viewer}
      viewerOpen={viewerOpen}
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
