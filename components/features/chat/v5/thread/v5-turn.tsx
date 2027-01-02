"use client"

import { SavedBehindRun } from "@/components/features/chat/run-check"
import { V5_REMARK_PLUGINS } from "./v5-line-breaks"
import { withWorkspace } from "@/lib/admin-api"
import React, { memo, useEffect, useMemo, useState } from "react"
import { ErrorBoundary } from "react-error-boundary"
import { AlertCircle, Brain, ClipboardList, FileText, RefreshCw } from "lucide-react"
import { MessageResponse } from "@/components/ai-elements/message"
import { useSmoothText } from "@/hooks/use-smooth-text"
import type { ChatTurn, TurnPart } from "@/hooks/use-chat"
import { splitAttachmentBlock } from "@/lib/attachment-message"
import { MODEL_CREDENTIAL_MISSING, memoryReviewOf, parseMessageAttachments, type MessageAttachment } from "@/lib/chat-v5-api"
import { visibleAgentText } from "@/lib/chat-text"
import type { ChatAttachment } from "@/lib/crew-files/origins"
import { isEnvironmentMissing, notRunMessage, savedBehindRun, waitsForPlace } from "@/lib/chat-not-run"
import { cn } from "@/lib/utils"
import { CrewProvisioningCard } from "../../crew-provisioning-card"
import { groupTurnParts } from "../../turn-grouping"
import { ArtifactToolCard, liftArtifactToolNodes, sheetActivityOfTool, sheetRequestKey } from "../../artifact-context/projects/artifact-tool-card"
import { useArtifactToolCardsEnabled } from "../../artifact-context/projects/artifact-viewer-context"
import { useSheetCardsWorkspace } from "../../artifact-context/sheet/sheet-panel-context"
import { useSheetRunAudit } from "../../artifact-context/sheet/sheet-run-audit"
import { SheetChatCard } from "../../artifact-context/sheet/sheet-chat-card"
import { InlineRunImages } from "../../artifact/inline-run-images"
import { MessageSheets } from "../../messages/message-sheets"
import { UnconfirmedNote } from "../../unconfirmed-note"
import { askProvenanceForTurn } from "../../asks/ask-provenance"
import { turnContentKey } from "../../turn-renderer"
import { isNetworkContinuationTurn, NetworkContinuationNotice } from "../../network-continuation-notice"
import { AGENT_LINKS } from "../../links/agent-link"
import { V5Activity } from "./v5-activity"
import { V5Attachments, type V5Attachment } from "./v5-attachments"
import { V5RunFiles } from "./v5-run-files"
import { V5TurnActions } from "./v5-turn-actions"
import type { V5VersionSwitchProps } from "./v5-version-switch"
import { V5Working, type WorkingClock } from "./v5-working"
import { V5EditBox, V5EditButton } from "./v5-user-edit"
import { useRunningAppPublish } from "../../artifact-context/projects/app-activity"
import { useCraftAgentVersions, useOpenChangedDocument, useRunningCraftCall } from "../../artifact-context/craft/use-craft-agent-versions"
import { noteLiveRun } from "./live-runs"
import { ANSWER_READY_LABEL, activityRows, answerReady, createdFilePath, endOfTurnMeta, isInterruptedTurn, isStoppedTurn, liveStatusLabel, replyText, reportedTokens } from "./v5-turn-model"
import { V5StoppedLabel, V5InterruptedBlock } from "../states/v5-run-states"
import type { RunStateView } from "@/hooks/use-run-state"
import { latestPlanPartId, renderV5Card, V5TurnCards, type V5CardContext } from "../cards"
import { foldedProposalAttempts } from "../cards/proposal-model"
import { toolNameOf } from "../cards/tool-part"
import { isArtifactToolName } from "../../artifact-context/projects/tool-result"
import { isGridCraftWriteToolName, isRepairedSheetAttempt, isSheetApplyToolName } from "../../artifact-context/sheet/sheet-tool-result"

/** The thread's prose: 15 px Inter on ~21 px lines (predani.md), on the page ground. */
export const V5_PROSE = "text-[length:var(--thread-text)] leading-[var(--thread-leading)] text-foreground"

/**
 * Tables (V16): a table keeps its own horizontal scroll inside the reading
 * column instead of squeezing its columns (it is as wide as its content, at
 * least the column), cells wrap only past 28 rem, and the table may grow to
 * 60 % of the screen before it scrolls down. Copy (Markdown, CSV, TSV),
 * download and full screen are Streamdown's table controls.
 */
export const V5_TABLES = "[&_[data-streamdown=table]]:w-max [&_[data-streamdown=table]]:min-w-full [&_[data-streamdown=table-cell]]:max-w-[28rem] [&_[data-streamdown=table-header-cell]]:whitespace-nowrap [&_[data-streamdown=table-cell]]:[overflow-wrap:normal]"
const V5_TABLE_MAX_HEIGHT = "min(60vh, 32rem)"

export function V5Prose({ content, streaming }: { content: string; streaming: boolean }) {
  const text = useSmoothText(content, streaming)
  return (
    <div className={cn(V5_PROSE, "min-w-0 break-words [&_table]:text-body [&_pre]:text-label", V5_TABLES)} data-testid="v5-prose">
      <MessageResponse components={AGENT_LINKS} tableMaxHeight={V5_TABLE_MAX_HEIGHT} remarkPlugins={V5_REMARK_PLUGINS}>{streaming ? text + " " : text}</MessageResponse>
    </div>
  )
}

export interface V5TurnProps {
  turn: ChatTurn
  /** This is the last turn of the thread (Answer again and the working mark live there). */
  isLast: boolean
  agentId: string
  agentName?: string
  chatId: string
  workspaceId?: string
  executionProfile: "trusted" | "restricted" | "pending"
  canRememberFeedback?: boolean
  onCopy: (text: string) => Promise<boolean>
  /** The one answer-again function (V7): ChatPanel's regenerate, later the server endpoint (B1). */
  onAnswerAgain?: () => void
  /** V11 Continue. */
  onContinue?: () => void
  /**
   * The chat's server-confirmed run state (useRunState, O5), given to the last
   * turn only: Stopped, the interrupted block, Continue and "Everything above
   * is saved." follow it.
   */
  runView?: RunStateView
  /** Stop was pressed and the server has not confirmed it yet. */
  stopping?: boolean
  connected?: boolean
  /** When the thread saw the current run start (the working line's clock). */
  workingSince?: WorkingClock
  onOpenAttachment?: (path: string) => void
  /** Opens a file the agent produced (ChatPanel's openFilePreview: Artifacts in the panel, or a note when restricted). */
  onFileClick?: (path: string) => void
  /** Shows the chat's copy of a file the agent made beside the conversation. */
  onOpenDocument?: (att: ChatAttachment) => void
  /** Files the browser still holds for a just-sent message, by attachment path. */
  attachmentDetails?: (path: string) => Pick<V5Attachment, "size" | "previewUrl"> | undefined
  /** Group-chat author, or null for the local person. */
  resolveAuthorName?: (userId: string) => string | null
  resolveAskProvenance?: (content: string) => string | null
  /** Cards ChatPanel anchors under a turn (issues, proposals, decisions). */
  entityCards?: React.ReactNode
  /** The not-run note's action ("Send again"), on that note's turn only. */
  sendAgain?: { label?: string; run: () => void }
  /** The chat's card context (v5/cards): plans, proposals, questions, approvals and saved documents. */
  cards?: V5CardContext
  /**
   * This assistant turn closes its exchange (the next turn is the person's,
   * or there is none): the exchange's questions, approvals and saved
   * documents (V5TurnCards) mount after it.
   */
  exchangeEnd?: boolean
  /** The persisted id of the person's message that started this exchange. */
  triggerMessageId?: string
  /**
   * On a person's message whose run produced no reply (`exchangeEnd` on a
   * user turn): the run the exchange's cards belong to, when known.
   */
  cardsRunId?: string
  /** V8: this answer has earlier versions; `turn` is the one on screen. */
  versions?: V5VersionSwitchProps
  /** V9: on the person's last message only: saves an edit of it (the whole message text, attachments kept). */
  onEditMessage?: (content: string) => void
  /** On a message that was not confirmed as sent: moves it back into the box. */
  onTakeBack?: (turnId: string) => void
  /** The working line's words for this run, in place of the live status (Remember from this chat). */
  workingLabel?: string
}

/** Artifact and sheet tools keep today's cards (lifted by liftArtifactToolNodes), so the v5 card map leaves them alone. */
function isArtifactCardTool(part: TurnPart): boolean {
  const name = toolNameOf(part)
  return isSheetApplyToolName(name) || isGridCraftWriteToolName(name) || isArtifactToolName(name)
}

function UserTurn({ turn, chatId, workspaceId, executionProfile, onOpenAttachment, attachmentDetails, resolveAuthorName, resolveAskProvenance, onEditMessage, onTakeBack }: V5TurnProps) {
  const raw = turn.parts.find((p) => p.type === "text")?.content ?? ""
  const { text, files } = splitAttachmentBlock(raw)
  const shown = files.length ? text : raw
  const author = turn.authorUserId ? resolveAuthorName?.(turn.authorUserId) ?? null : null
  const [editing, setEditing] = useState(false)
  // "Remember from this chat" is a request, shown as a tag; it is not edited.
  const review = memoryReviewOf(turn.metadata)
  // Only the person's own last message (ChatPanel passes the handler to that one turn), never someone else's in a group.
  const canEdit = !!onEditMessage && !author && !review
  // The edit replaces the typed text; the attachment block (when there is one) stays as it was.
  const saveEdit = (next: string) => {
    setEditing(false)
    const block = files.length ? raw.slice(text.length).replace(/^\n+/, "") : ""
    onEditMessage?.(block ? `${next}\n\n${block}` : next)
  }
  const provenance = turn.authorUserId ? null : askProvenanceForTurn(chatId, turn) ?? resolveAskProvenance?.(raw) ?? null
  return (
    <div data-turn-id={turn.id} data-role="user" className="group/user flex flex-col items-end gap-1.5">
      {author && <span className="text-label text-muted-foreground">{author}</span>}
      {provenance && (
        <span data-testid="ask-provenance" className="inline-flex items-center gap-1 text-micro text-muted-foreground">
          <ClipboardList className="size-3" aria-hidden="true" />via {provenance}
        </span>
      )}
      <V5Attachments
        files={savedAttachments(files, parseMessageAttachments(turn.metadata), workspaceId).map((f) => ({ ...f, ...attachmentDetails?.(f.path) }))}
        executionProfile={executionProfile}
        onOpenAttachment={onOpenAttachment}
      />
      {review ? (
        <span data-testid="v5-remember-tag" className="inline-flex items-center gap-1.5 rounded-full bg-bubble-user px-3 py-1.5 text-label font-medium text-bubble-user-foreground">
          <Brain className="size-3.5" aria-hidden="true" />Remember from this chat{review.scope === "since" ? " · since last memory update" : ""}
        </span>
      ) : canEdit && editing ? (
        <V5EditBox initial={shown} onSave={saveEdit} onCancel={() => setEditing(false)} />
      ) : shown.trim() && (
        <div
          data-testid="v5-user-bubble"
          className={cn(V5_PROSE, "max-w-[85%] whitespace-pre-wrap break-words rounded-[var(--bubble-radius)] bg-bubble-user px-4 py-2.5 text-bubble-user-foreground [overflow-wrap:anywhere]")}
        >
          {shown}
        </div>
      )}
      {turn.unconfirmed && onTakeBack && <UnconfirmedNote onTakeBack={() => onTakeBack(turn.id)} />}
      {canEdit && !editing && <V5EditButton onClick={() => setEditing(true)} />}
      <MessageSheets workspaceId={workspaceId} chatId={chatId} messageId={turn.originalMessageId} sentRefs={turn.metadata?.artifact_refs} />
    </div>
  )
}

/**
 * The message's files (V15): those its attachment block names, with what the
 * saved message recorded about each (size, type, preview route), so a reload
 * shows the same tiles as the send did. A recorded file the block does not
 * name (the text was edited) still shows.
 */
function savedAttachments(files: { path: string; name: string }[], saved: MessageAttachment[], workspaceId?: string): V5Attachment[] {
  const byPath = new Map(saved.map((a) => [a.path, a]))
  const tile = (a: MessageAttachment): Partial<V5Attachment> => ({
    ...(a.size_bytes > 0 ? { size: a.size_bytes } : {}),
    ...(a.content_type ? { contentType: a.content_type } : {}),
    // The preview route reads the workspace from the query, like every chat route.
    previewSrc: workspaceId ? withWorkspace(a.preview_url, workspaceId) : a.preview_url,
  })
  const named = files.map((f) => {
    const a = byPath.get(f.path)
    return a ? { ...f, ...tile(a) } : f
  })
  const listed = new Set(files.map((f) => f.path))
  const extra = saved.filter((a) => a.path && !listed.has(a.path)).map((a) => ({ path: a.path, name: a.filename || a.path.split("/").at(-1) || "File", ...tile(a) }))
  return [...named, ...extra]
}

function ErrorLine({ part }: { part: TurnPart }) {
  return (
    <p className="flex items-start gap-2 text-body text-destructive">
      <AlertCircle className="mt-0.5 size-4 shrink-0" aria-hidden="true" />
      <span>{part.content}</span>
    </p>
  )
}

/** How long a finished answer may take to end normally before the line says what it waits for. */
const ANSWER_READY_AFTER_MS = 3000

/** Whether the answer has stood finished, and unchanged, for a moment while the run goes on. */
function useWaitsInBackground(ready: boolean, answer: string): boolean {
  const [shownFor, setShownFor] = useState<string | null>(null)
  useEffect(() => {
    if (!ready) { setShownFor(null); return }
    const timer = setTimeout(() => setShownFor(answer), ANSWER_READY_AFTER_MS)
    return () => clearTimeout(timer)
  }, [ready, answer])
  return ready && shownFor === answer
}

function AssistantTurn(props: V5TurnProps) {
  const { turn, isLast, agentId, agentName, chatId, workspaceId, onCopy, onAnswerAgain, stopping = false } = props
  const runView = isLast ? props.runView : undefined
  const partialSaved = runView?.kind === "interrupted" && !!runView.savedNote
  const onContinue = runView?.kind === "interrupted" && !runView.canContinue ? undefined : props.onContinue
  const streaming = !!turn.isStreaming
  const activityLive = props.connected !== false && streaming && !stopping && runView?.kind !== "interrupted" && runView?.kind !== "stopped"
    && turn.turnState !== "interrupted" && turn.turnState !== "cancelled" && !turn.metadata?.interrupted
  const artifactCards = useArtifactToolCardsEnabled()
  const sheetCards = useSheetCardsWorkspace() !== null
  const audit = useSheetRunAudit(sheetCards && !streaming ? workspaceId : undefined, chatId, turn.runId)
  const auditByRequest = new Map(audit.map((item) => [item.requestKey, item]))
  const shownAudits = new Set<string>()

  const parts = turn.parts
    .map((part) => (part.type === "text" ? { ...part, content: visibleAgentText(part.content) } : part))
    .filter((part) => part.type !== "text" || part.content !== "")
  const grouped = liftArtifactToolNodes(groupTurnParts(parts), { projects: artifactCards, sheets: sheetCards || artifactCards })

  // A change the agent saved reaches the open editor, and opens the document when none is open.
  const craftTools = grouped.flatMap(node => node.kind === "activity" ? node.tools : node.kind === "part" ? [{ call: node.part }] : [])
  useRunningAppPublish(grouped.flatMap(node => node.kind === "artifact" ? [node.tool] : node.kind === "activity" ? node.tools : []), workspaceId, activityLive)
  useCraftAgentVersions(craftTools)
  useOpenChangedDocument(craftTools, streaming)
  useRunningCraftCall(craftTools, activityLive, agentName, workspaceId)
  const { runId } = turn
  useEffect(() => { if (streaming && runId) noteLiveRun(runId) }, [streaming, runId])

  // v5 cards (K1, K4–K6): a part a card takes over leaves the activity row; an
  // activity group renders its cards in its place.
  const cardCtx = useMemo(() => (props.cards ? { ...props.cards, turnStreaming: streaming } : undefined), [props.cards, streaming])
  const latestPlanId = cardCtx ? latestPlanPartId(parts) : undefined
  const taken = new Set<TurnPart>()
  const folded = cardCtx ? foldedProposalAttempts(grouped.flatMap(node =>
    node.kind === "part" ? [{ call: node.part }] : node.kind === "activity" ? node.tools : []), streaming) : undefined
  const cardFor = (part: TurnPart, result?: TurnPart) => {
    if (!cardCtx || isArtifactCardTool(part)) return undefined
    const card = renderV5Card(part, cardCtx, { result, latestPlanId, runId: turn.runId, folded, turnParts: parts })
    if (card !== undefined) { taken.add(part); if (result) taken.add(result) }
    return card
  }
  const nodes = grouped.map((node) => {
    if (node.kind === "part") {
      const card = cardFor(node.part)
      return card === undefined ? node : { kind: "card" as const, key: node.part.id, cards: card === null ? [] : [card] }
    }
    if (node.kind !== "activity") return node
    const cards = node.tools.map((tool) => cardFor(tool.call, tool.result)).filter((card): card is NonNullable<typeof card> => card != null)
    return cards.length ? { kind: "card" as const, key: node.tools[0]?.call.id ?? "cards", cards } : node
  })
  const rows = activityRows({ parts: taken.size ? parts.filter((part) => !taken.has(part)) : parts, isStreaming: streaming }).filter((row) => !(streaming && row.state === "running"))

  const sheetSteps = nodes.map((node) => node.kind === "artifact" ? sheetActivityOfTool(node.tool) : null)
  const body = nodes.map((node, index) => {
    if (node.kind === "artifact") {
      const shown = sheetSteps[index]
      if (isRepairedSheetAttempt(sheetSteps, index)) return null
      const key = audit.length > 0 ? sheetRequestKey(node.tool.call) : undefined
      const durable = key ? auditByRequest.get(key) : undefined
      if (durable && (shown?.state === "running" || shown?.reason === "engine_failed")) {
        shownAudits.add(durable.auditId)
        return <SheetChatCard key={`audit-${durable.auditId}`} activity={durable} turnStreaming={false} />
      }
      if (shown?.auditId) shownAudits.add(shown.auditId)
      return <ArtifactToolCard key={`art-${node.tool.call.id}`} call={node.tool.call} result={node.tool.result} turnStreaming={streaming} />
    }
    if (node.kind === "activity") return null
    if (node.kind === "card") return node.cards.length ? <React.Fragment key={`cards-${node.key}`}>{node.cards}</React.Fragment> : null
    const part = node.part
    switch (part.type) {
      case "text":
        return <V5Prose key={part.id} content={part.content} streaming={!!part.isStreaming} />
      case "error":
        return <ErrorLine key={part.id} part={part} />
      case "output":
        return <p key={part.id} role="status" className="text-label text-muted-foreground">{part.output?.label ?? `Output ${part.output?.state ?? "unavailable"}`}</p>
      case "image": {
        const allowed = new Set(["image/png", "image/jpeg", "image/webp", "image/gif"])
        const media = typeof part.metadata?.media_type === "string" && allowed.has(part.metadata.media_type) ? part.metadata.media_type : "image/png"
        return (
          <div key={part.id} className="max-w-md overflow-hidden rounded-lg border">
            <img src={`data:${media};base64,${part.content}`} alt="Agent screenshot" className="h-auto w-full" loading="lazy" decoding="async" />
          </div>
        )
      }
      default:
        // thinking and tools live in the activity row; status is the working
        // line; the run result is the end-of-turn line.
        return null
    }
  })

  const interrupted = isInterruptedTurn(turn) || runView?.kind === "interrupted"
  const stopped = !interrupted && (isStoppedTurn(turn) || runView?.kind === "stopped")
  const text = replyText({ parts })
  const finished = !streaming && (text.length > 0 || stopped || interrupted || parts.some((p) => p.type === "result"))
  // A run that failed before any answer (a live error, V7): Answer again is the way on.
  const failedOnly = !streaming && !finished && parts.some((p) => p.type === "error")
  const working = streaming && isLast
  const waitsInBackground = useWaitsInBackground(working && answerReady({ parts, isStreaming: streaming }), text)
  const createdFile = !streaming && props.onFileClick ? createdFilePath({ parts }) : null
  const createdFileButton = createdFile && (
    <button type="button" onClick={() => props.onFileClick?.(createdFile)}
      className="inline-flex max-w-md items-center gap-2 self-start rounded-lg border px-3 py-2 text-label text-foreground transition-colors hover:bg-accent coarse:min-h-[44px]">
      <FileText className="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
      <span className="min-w-0 truncate">File created: <span className="font-mono">{createdFile}</span></span>
      <span className="ml-auto shrink-0 text-muted-foreground">Preview</span>
    </button>
  )

  return (
    <div data-turn-id={turn.id} data-role="assistant" className="flex min-w-0 flex-col gap-2">
      <V5Activity rows={rows} />
      {body}
      {audit.filter((item) => !shownAudits.has(item.auditId)).map((item) => <SheetChatCard key={`audit-${item.auditId}`} activity={item} turnStreaming={false} />)}
      {agentId && workspaceId && turn.runId && !streaming && <InlineRunImages agentId={agentId} workspaceId={workspaceId} chatId={chatId} runId={turn.runId} quiet />}
      {agentId && workspaceId && turn.runId && !streaming && props.executionProfile === "trusted"
        ? <V5RunFiles agentId={agentId} workspaceId={workspaceId} chatId={chatId} runId={turn.runId} onOpenDocument={props.onOpenDocument} onPreview={props.onFileClick} fallback={createdFileButton} />
        : createdFileButton}
      {cardCtx && props.exchangeEnd && <V5TurnCards runId={turn.runId} triggerMessageId={props.triggerMessageId} ctx={cardCtx} />}
      {working && <V5Working label={props.workingLabel ?? (waitsInBackground ? ANSWER_READY_LABEL : liveStatusLabel({ parts, isStreaming: true }))} startedAt={turn.timestamp} tokens={reportedTokens({ parts, metadata: turn.metadata })} stopping={stopping || !!turn.cancelRequested} clock={props.workingSince} />}
      {stopped && <V5StoppedLabel />}
      {interrupted && <V5InterruptedBlock agentName={agentName} partialSaved={partialSaved} onContinue={onContinue} cause={runView?.kind === "interrupted" ? runView.cause : undefined} at={runView?.kind === "interrupted" ? runView.at : undefined} />}
      {failedOnly && isLast && onAnswerAgain && (
        <V5TurnActions turn={turn} text="" onCopy={onCopy} onAnswerAgain={onAnswerAgain} chatId={chatId} workspaceId={workspaceId} failed />
      )}
      {finished && !interrupted && (
        <V5TurnActions
          turn={turn}
          text={text}
          onCopy={onCopy}
          onAnswerAgain={isLast ? onAnswerAgain : undefined}
          meta={endOfTurnMeta({ parts })}
          chatId={chatId}
          workspaceId={workspaceId}
          preferenceAgentId={props.canRememberFeedback ? agentId : undefined}
          versions={props.versions}
        />
      )}
    </div>
  )
}

/**
 * A system note about a run the server holds: the agent has no model
 * credential, or the budget is reached. The message is kept, so the v5 thread
 * shows no error and offers no Send again for it.
 */
export function isHeldRunNote(metadata: Record<string, unknown> | undefined): boolean {
  if (!metadata) return false
  // A wait that ran out is the one note the thread keeps: the message will not be answered.
  if (metadata.credential_wait_expired === true) return false
  if (metadata.waiting_for_credential === true) return true
  return [metadata.reason, metadata.code, metadata.not_run_reason].some(
    value => typeof value === "string" && (value === MODEL_CREDENTIAL_MISSING || value.includes("budget")),
  )
}

const textOf = (value: unknown) => (typeof value === "string" && value ? value : undefined)

function SystemTurn({ turn, sendAgain, onAnswerAgain, onCopy, chatId, workspaceId }: { turn: ChatTurn; sendAgain?: V5TurnProps["sendAgain"]; onAnswerAgain?: () => void; onCopy: V5TurnProps["onCopy"]; chatId: string; workspaceId?: string }) {
  const part = turn.parts[0]
  if (!part || part.type === "system_init" || !part.content) return null
  // The block above the composer is the one place a held run is explained.
  if (savedBehindRun(turn.id, turn.metadata, part?.content ?? "")) {
    return <div data-turn-id={turn.id} data-role="system"><SavedBehindRun onSendAgain={sendAgain?.run} /></div>
  }
  if (isHeldRunNote(turn.metadata)) return null
  // A missing environment has one card. A saved message shows it on its note, live and after a reload, while
  // Send again can still run it; an older note stays a sentence. Only an unsaved message shows it on the event.
  const isEvent = part.type === "crew_provisioning"
  if (isEvent && isEnvironmentMissing(part.metadata) && notRunMessage(part.metadata)) return null
  const facts = isEvent ? part.metadata : sendAgain && turn.metadata
  const missing = facts && isEnvironmentMissing(facts) ? facts : undefined
  // A message that waits for a free place has not failed: it runs on its own.
  const failed = part.type === "error" && !waitsForPlace(turn.metadata)
  return (
    <div data-turn-id={turn.id} data-role="system" className="flex flex-col items-start gap-1">
      {missing ? <div className="w-full">
        <CrewProvisioningCard crewId={textOf(missing.crew_id)} crewSlug={textOf(missing.crew_slug)} message={part.content}
          enqueueStatus="failed" enqueueReason="environment_missing" refusedAt={part.timestamp?.getTime()} missingImage={textOf(missing.missing_image)} />
      </div> : <p role={failed ? "alert" : undefined}
        className={cn("flex items-start gap-2 text-body", failed ? "text-destructive" : "text-muted-foreground")}>
        <AlertCircle className="mt-0.5 size-4 shrink-0" aria-hidden="true" />
        <span>{part.content}</span>
      </p>}
      {sendAgain && (
        <button type="button" onClick={sendAgain.run} className="inline-flex items-center gap-1 rounded-md text-label text-muted-foreground hover:text-foreground coarse:min-h-[44px]">
          <RefreshCw className="size-3" aria-hidden="true" />{sendAgain.label ?? "Send again"}
        </button>
      )}
      {/* The saved error of a failed run, last in the thread (V7): Answer again runs the question again. */}
      {!sendAgain && !missing && failed && onAnswerAgain && (
        <V5TurnActions turn={turn} text="" onCopy={onCopy} onAnswerAgain={onAnswerAgain} chatId={chatId} workspaceId={workspaceId} failed />
      )}
    </div>
  )
}

function TurnBody(props: V5TurnProps) {
  if (isNetworkContinuationTurn(props.turn)) return <NetworkContinuationNotice turnId={props.turn.id} agentName={props.agentName} />
  if (props.turn.role === "user") return <UserTurn {...props} />
  if (props.turn.role === "system") return <SystemTurn turn={props.turn} sendAgain={props.sendAgain} onAnswerAgain={props.isLast ? props.onAnswerAgain : undefined} onCopy={props.onCopy} chatId={props.chatId} workspaceId={props.workspaceId} />
  return <AssistantTurn {...props} />
}

/**
 * One turn of the v5 thread (PRD V1): the person's message right-aligned in a
 * bubble, the agent's reply flowing on the page ground with its activity row,
 * working mark, end-of-turn line and actions. Each turn sits in its own error
 * boundary, as TurnRenderer does: one unreadable payload costs one message.
 */
export const V5Turn = memo(function V5Turn(props: V5TurnProps) {
  return (
    <ErrorBoundary
      resetKeys={[props.turn.id, turnContentKey(props.turn)]}
      fallbackRender={() => <p role="alert" data-turn-id={props.turn.id} className="text-body text-destructive">This message could not be shown. The rest of the conversation is unaffected.</p>}
    >
      <TurnBody {...props} />
      {props.cards && props.exchangeEnd && props.turn.role === "user" && (
        // No reply came for this message (yet): its question, approval or
        // saved document still belongs here, under the message that started it.
        <div className="mt-2 min-w-0" data-testid="v5-unanswered-cards">
          <V5TurnCards runId={props.cardsRunId} triggerMessageId={props.triggerMessageId} ctx={props.cards} />
        </div>
      )}
      {props.entityCards && <div data-entity-card-anchor={props.turn.originalMessageId ?? props.turn.id} className="min-w-0">{props.entityCards}</div>}
    </ErrorBoundary>
  )
})
