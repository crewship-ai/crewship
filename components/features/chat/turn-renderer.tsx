"use client"

import { splitAttachmentBlock } from "@/lib/attachment-message"
import { MessageFiles } from "./messages/message-files"
import { MessageSheets } from "./messages/message-sheets"
import React from "react"
import { motion } from "motion/react"
import { ErrorBoundary } from "react-error-boundary"
import * as Sentry from "@sentry/nextjs"
import {
  AlertCircle,
  AlertTriangle,
  ClipboardList,
  Globe,
  RefreshCw,
} from "lucide-react"
import {
  Message,
  MessageContent,
} from "@/components/ai-elements/message"
import {
  HoverCard,
  HoverCardContent,
  HoverCardTrigger,
} from "@/components/ui/hover-card"
import { arrival } from "@/lib/motion"
import { fieldText } from "@/lib/adapter-field"
import { visibleAgentText } from "@/lib/chat-text"
import { chatTurnStatusNote } from "@/lib/chat-turn-status"
import type { ChatTurn } from "@/hooks/use-chat"
import { askProvenanceForTurn } from "./asks/ask-provenance"
import { pageProvenanceForTurn } from "./page-provenance"
import { AssistantTurn } from "./assistant-turn"
import { EditableUserMessage } from "./messages/editable-user-message"
import { isNativeCraftInstruction } from "@/lib/native-craft-instruction"
import { isNetworkContinuation } from "@/lib/network-continuation"
import { RunInDocument } from "./run-in-document"
import { CrewProvisioningCard } from "./crew-provisioning-card"
import { useChatAgent } from "./chat-agent-context"
import { ThinkingAvatar } from "./messages/thinking-avatar"
import { ChatTurnUserAvatar } from "./messages/turn-user-avatar"
import { chatItemHref } from "./artifact-context/artifacts-href"

function formatTimestamp(date: Date): string {
  return date.toLocaleTimeString("en-GB", { hour: "2-digit", minute: "2-digit" })
}

/** One entry of the init event's `mcp_servers` / `mcp_server_errors` report,
 *  after normalisation. Every field is optional: the shape is whatever the CLI
 *  that answered chose to emit, and other adapters emit `subtype: "init"` with
 *  different keys. Values only ever reach this struct through `fieldText`, so
 *  a field here is a string or it is absent — never the raw JSON. */
interface McpServerInfo {
  name?: string
  status?: string
  type?: string
  message?: string
}

/** The category the producer stores when the CLI reported something in a shape
 *  it could not read (orchestrator's `unrecognisedShape`). Mirrored here so the
 *  card names the failure the same way `crewship run get` does. */
const unrecognizedShape = "unrecognized_shape"

/** Init metadata is adapter-defined and passed through verbatim — `skills` in
 *  particular arrives as raw JSON. Render whatever is legible as one line and
 *  drop empties, so an unexpected shape costs a row instead of the pill. */
function describeMetaValue(value: unknown): string | undefined {
  if (typeof value === "string") return value || undefined
  if (Array.isArray(value)) {
    const items = value.map((v) => (typeof v === "string" ? v : JSON.stringify(v)))
    return items.length > 0 ? items.join(", ") : undefined
  }
  if (value == null) return undefined
  return JSON.stringify(value)
}

function mcpFields(value: unknown): McpServerInfo {
  if (value == null || typeof value !== "object" || Array.isArray(value)) return {}
  const o = value as Record<string, unknown>
  return {
    name: fieldText(o.name),
    status: fieldText(o.status),
    type: fieldText(o.type),
    message: fieldText(o.message),
  }
}

/** Normalise an MCP report into entries. Which shape arrives is the CLI's
 *  choice, not ours — the adapter forwards this value verbatim — so read the
 *  array of objects it emits today, an object keyed by server name, and bare
 *  name strings, and give anything else the unreadable category rather than
 *  dropping it. Dropping is the one outcome that must not happen for
 *  `mcp_server_errors`: an unread report would render as a healthy session,
 *  which is exactly what a shape change must not be able to cause.
 *
 *  An empty array, an empty object and an absent key all yield no entries —
 *  they mean nothing was skipped, and a gate keys off that. */
function mcpEntries(report: unknown): McpServerInfo[] {
  if (report == null) return []
  if (Array.isArray(report)) {
    return report.map((element) => {
      const fields = typeof element === "string" ? { name: fieldText(element) } : mcpFields(element)
      // An entry nothing identifies is still an entry: the count is the alarm.
      return fields.name || fields.type ? fields : { ...fields, type: unrecognizedShape }
    })
  }
  if (typeof report === "object") {
    return Object.entries(report as Record<string, unknown>).map(([key, value]) => ({
      // Keyed by name, so the value carries only the reason — a bare string
      // there is that reason, not another name.
      ...(typeof value === "string" ? { message: fieldText(value) } : mcpFields(value)),
      name: fieldText(key) ?? unrecognizedShape,
    }))
  }
  return fieldText(report) ? [{ type: unrecognizedShape }] : []
}

/** Label one MCP server entry the way `crewship run get` does: name (type) →
 *  name → type → unnamed. The backend stores a category-only sentinel when the
 *  CLI reports skips in a shape it cannot read, so keying on name alone renders
 *  an alarm with nothing to act on. */
function mcpEntryLabel(e: McpServerInfo | undefined, withType = true): string {
  // Through fieldText even though the entries arrive normalised: this label is
  // the one place a raw CLI value ever reached a string method, and a caller
  // that skips the normaliser should cost a vague label, not the page.
  const name = fieldText(e?.name)
  const type = fieldText(e?.type)
  if (name && type && withType) return `${name} (${type})`
  if (name) return name
  if (type) return type
  return "unnamed"
}

interface TurnRendererProps {
  entityCards?: React.ReactNode
  turn: ChatTurn
  onCopy: (s: string) => Promise<boolean>
  onFileClick: (s: string) => void
  isLastAssistant?: boolean
  onRegenerate?: () => void
  /** Under a not-run note: runs the saved message the busy agent did not run, once more. */
  onSendAgain?: () => void
  sendAgainLabel?: string
  onEditUserMessage?: (turnId: string, newContent: string) => void
  /** Epoch ms cutoff. Turns whose timestamp is BEFORE this skip the
   *  arrival animation — they're either loaded from history or already
   *  rendered before the user switched session. */
  animateAfter?: number
  /** Active agent — forwarded to AssistantTurn so artifact tabs are
   *  scoped to the agent that produced the turn. Optional; tests and
   *  legacy callers can omit it (the artifact affordance hides itself). */
  agentId?: string
  /** Active chat id — forwarded to AssistantTurn so feedback rows
   *  land in the right workspace via the chats.workspace_id derivation
   *  on the server. Without this, the API falls back to the user's
   *  primary workspace, which on a multi-workspace user attaches the
   *  row to the wrong tenant. */
  chatId?: string
  /** Workspace owning this rendered chat, forwarded to feedback actions. */
  workspaceId?: string
  /** Resolves a user id to a display name for group-chat author attribution.
   *  Returns null for the local user (no label) or when no participant info is
   *  available. Optional — callers without group context omit it. */
  resolveAuthorName?: (userId: string) => string | null
  /** Resolves a user turn's content to the ask form it was submitted from, or
   *  null for anything typed. Submitting a form sends an ORDINARY message —
   *  there is nothing on the wire that marks it — so without this line the
   *  transcript shows text the user never typed as if they had. Optional; a
   *  caller that has no ask forms omits it and nothing renders. */
  resolveAskProvenance?: (content: string) => string | null
}

/** Render a single turn (user, assistant, or system). Not exported, and not
 *  memoised here: everything goes through `TurnRenderer` below — this component
 *  inside its own error boundary — and the memo sits on that, so the render is
 *  cut at exactly the same point it was before the boundary existed. */
/**
 * The transcript's three tracks: agent gutter, message column, person
 * gutter. Both gutters exist on every turn even when only one carries a
 * face — that is what keeps every bubble on the same two text edges, which
 * is the whole reason to spend 88px of width on this.
 */
const TURN_GUTTER_GRID =
  "group grid grid-cols-[32px_minmax(0,1fr)_32px] items-start gap-3"

function TurnBody({ turn, onCopy, onFileClick, isLastAssistant, onRegenerate, onSendAgain, sendAgainLabel = "Send again", onEditUserMessage, animateAfter, agentId, chatId, workspaceId, resolveAuthorName, resolveAskProvenance }: TurnRendererProps) {
  const shouldAnimate = animateAfter == null || turn.timestamp.getTime() >= animateAfter
  const initialAnim = shouldAnimate ? arrival.initial : false
  const transition = shouldAnimate ? arrival.transition : { duration: 0 }
  const chatAgent = useChatAgent()
  if (turn.role === "user") {
    const textContent = turn.parts.find((p) => p.type === "text")?.content ?? ""
    if (isNetworkContinuation(textContent, [turn.id, turn.originalMessageId])) {
      return (
        <motion.div
          initial={initialAnim}
          animate={arrival.animate}
          transition={transition}
          data-turn-id={turn.id}
          data-testid="network-continuation"
          className="flex items-center justify-center gap-1.5 px-4 py-2 text-label text-muted-foreground"
        >
          <Globe className="size-3.5 shrink-0" aria-hidden />
          <span>The approved site is available. {chatAgent?.name ?? "The agent"} continues the work that waited for it.</span>
        </motion.div>
      )
    }
    const shownUserText = splitAttachmentBlock(textContent)
    // Group-chat attribution: a teammate's message shows their name; the local
    // user's own turns (resolver returns null) render as today.
    const authorName = turn.authorUserId ? resolveAuthorName?.(turn.authorUserId) ?? null : null
    // Which form this turn came out of.
    //
    // The turn's own submission envelope first (asks/ask-envelope.ts): it is
    // carried WITH the message, so it survives a reload and it cannot confuse
    // two identical submissions the way a content key did (audit P0.6). The
    // injected content resolver is the fallback for a turn that has none —
    // today that is every optimistic turn, until the send path carries the
    // envelope end to end.
    //
    // Only the local user's own turns can have come from a form on this
    // client; a teammate's message is attributed to them instead.
    const askProvenance = turn.authorUserId
      ? null
      : askProvenanceForTurn(chatId ?? "", turn) ?? resolveAskProvenance?.(textContent) ?? null
    const pageProvenance = pageProvenanceForTurn(turn)
    const userBody = (
      <>
        {askProvenance && (
          <div
            data-testid="ask-provenance"
            className="ml-auto mb-0.5 flex items-center gap-1 text-micro text-muted-foreground"
          >
            <ClipboardList className="h-3 w-3" aria-hidden="true" />
            <span>via {askProvenance}</span>
          </div>
        )}
        {pageProvenance && (
          <div data-testid="page-provenance" className="ml-auto mb-0.5 text-micro text-muted-foreground">
            Page: <a className="underline" href={chatItemHref(null, pageProvenance.pageId, `/pages/${encodeURIComponent(pageProvenance.slug)}`)}>{pageProvenance.name}</a>
            {" · "}snapshot {new Date(pageProvenance.snapshotAt).toLocaleString()}
          </div>
        )}
        {/* The name only. Every author's face is drawn in the gutter, this
            one included, so the initial-in-a-circle this used to carry would
            be a second, smaller portrait of the same person. */}
        {authorName && (
          <div className="ml-auto mb-0.5 text-micro text-muted-foreground">{authorName}</div>
        )}
        {onEditUserMessage && !authorName && !isNativeCraftInstruction(turn) ? (
          <EditableUserMessage
            text={textContent}
            timestamp={turn.timestamp}
            onSave={(next) => onEditUserMessage(turn.id, next)}
          />
        ) : (
          <Message from="user">
            <MessageContent>
              <div className="flex items-start gap-2">
                {/* pre-wrap, because a user turn is not always one line. A
                    message sent with an attachment carries the file's
                    agent-visible path in its own text (the payload is an
                    ordinary user message — lib/attachment-message.ts), so the
                    transcript already shows exactly what the agent got; it
                    only reads as such if the block's line breaks survive.
                    Every other multi-line paste was collapsing here too. */}
                <span className="min-w-0 whitespace-pre-wrap break-words [overflow-wrap:anywhere]">{shownUserText.files.length ? shownUserText.text : textContent}</span>
              </div>
              {/* The note naming the files is for the agent; the person sees a chip per file. */}
              <MessageFiles files={shownUserText.files} />
            </MessageContent>
            <div className="text-micro text-muted-foreground ml-auto opacity-0 group-hover:opacity-100 coarse:opacity-100 transition-opacity">
              {formatTimestamp(turn.timestamp)}
            </div>
          </Message>
        )}
        {/* The Sheets the message went with, under the bubble on either path (editable or not). */}
        <MessageSheets workspaceId={workspaceId} chatId={chatId} messageId={turn.originalMessageId} sentRefs={turn.metadata?.artifact_refs} />
        {/* A message action, below the bubble: quiet until hover, revealed by
            keyboard focus and always shown on touch. */}
        {workspaceId && chatId && turn.originalMessageId && turn.originalAuthorUserId && <RunInDocument workspaceId={workspaceId} chatId={chatId} messageId={turn.originalMessageId} authorId={turn.originalAuthorUserId} />}
      </>
    )

    return (
      <motion.div
        initial={initialAnim}
        animate={arrival.animate}
        exit={arrival.exit}
        transition={transition}
        data-turn-id={turn.id}
        className={TURN_GUTTER_GRID}
      >
        {/* Empty left gutter. It holds the column open so a user turn and the
            reply under it share one text edge — without it the two bubbles sit
            on different left margins and the transcript develops a zigzag
            nobody asked for. */}
        <div aria-hidden="true" />
        <div className="flex min-w-0 flex-col">{userBody}</div>
        <div className="pt-0.5">
          <ChatTurnUserAvatar authorName={authorName} />
        </div>
      </motion.div>
    )
  }

  if (turn.role === "system") {
    const part = turn.parts[0]
    const content = part?.content ?? ""
    const isError = part?.type === "error"
    const isInit = part?.type === "system_init"
    const isCrewProvisioning = part?.type === "crew_provisioning"

    if (isCrewProvisioning) {
      const meta = part?.metadata ?? {}
      const crewId = meta.crew_id as string | undefined
      const crewSlug = meta.crew_slug as string | undefined
      const enqueueStatus = meta.status as string | undefined
      const enqueueError = meta.error as string | undefined
      return (
        <motion.div
          initial={initialAnim}
          animate={arrival.animate}
          transition={transition}
          data-turn-id={turn.id}
          className="px-4 py-2"
        >
          <CrewProvisioningCard
            crewId={crewId}
            crewSlug={crewSlug}
            message={content}
            enqueueStatus={enqueueStatus}
            enqueueError={enqueueError}
          />
        </motion.div>
      )
    }

    if (isInit) {
      const meta = part?.metadata ?? {}
      const model = fieldText(meta.model)
      const version = fieldText(meta.claude_code_version)
      // Only a list has a length worth reporting: a string inventory would
      // otherwise be counted by characters and claim "4 tools" for "Bash".
      const toolCount = Array.isArray(meta.tools) ? meta.tools.length : 0
      const mcpServers = mcpEntries(meta.mcp_servers)
      // Degraded is decided by the PRESENCE of a report, never by our ability
      // to read it — the same rule every backend path follows, because a CLI
      // release that changes the shape must not be able to turn a degraded
      // session into a silent one.
      const skipReport = meta.mcp_server_errors
      const mcpErrors = mcpEntries(skipReport)
      // A scalar report says a server went and nothing about how many, so the
      // pill counts only when the shape is one that can be counted.
      const skipCountKnown = skipReport != null && typeof skipReport === "object"
      // Names only in the pill's summary — the category is a fallback for an
      // entry that has no name, not an annotation on every one.
      const skippedNames = mcpErrors.map((e) => mcpEntryLabel(e, false)).join(", ")
      const plural = mcpErrors.length === 1 ? "" : "s"
      const skippedSummary = skipCountKnown
        ? `${mcpErrors.length} MCP server${plural} skipped`
        : "MCP servers skipped"

      const details: Array<[string, string]> = []
      const addDetail = (label: string, value: unknown) => {
        const text = describeMetaValue(value)
        if (text) details.push([label, text])
      }
      if (model) details.push(["Model", model])
      if (version) details.push(["CLI version", version])
      if (toolCount > 0) details.push(["Tools", String(toolCount)])
      addDetail("Auth", meta.apiKeySource)
      addDetail("Permissions", meta.permissionMode)
      addDetail("Session", meta.session_id)
      addDetail("Working dir", meta.cwd)
      addDetail("Capabilities", meta.capabilities)
      addDetail("Skills", meta.skills)
      const hasDetails = details.length > 0 || mcpServers.length > 0 || mcpErrors.length > 0

      // A healthy start says nothing: the header already names the model, and
      // this turn exists only live (history does not carry it), so a pill here
      // jumped around the transcript when the run settled. What stays is the
      // one fact a person can act on — a skipped MCP server costs the agent a
      // capability while the run still exits 0 — with the start details
      // behind it.
      const skipped = skipCountKnown ? mcpErrors.length > 0 : skipReport != null
      if (!skipped) return null

      const pillClass = "flex items-center gap-1.5 rounded-md px-1 py-0.5 text-label text-warn"
      const pillContent = (
        <>
          <AlertTriangle className="h-3 w-3" aria-hidden="true" />
          <span aria-label={mcpErrors.length > 0 ? `${skippedSummary}: ${skippedNames}` : skippedSummary}>{skippedSummary}</span>
        </>
      )

      return (
        <motion.div
          initial={initialAnim}
          animate={arrival.animate}
          transition={transition}
          data-turn-id={turn.id}
          className="flex items-center py-1 pl-11"
        >
          {hasDetails ? (
            // HoverCard over Tooltip: the rest of the provenance is a labelled
            // table plus a per-server status list, which a tooltip's single
            // balanced line cannot carry.
            <HoverCard openDelay={200} closeDelay={80}>
              <HoverCardTrigger asChild>
                {/* A button, not a div — the hover card is the only route to
                    these fields, so it has to open on keyboard focus too. */}
                <button type="button" className={`${pillClass} cursor-default outline-none focus-visible:ring-ring/50 focus-visible:ring-[3px]`}>
                  {pillContent}
                </button>
              </HoverCardTrigger>
              <HoverCardContent align="start" className="w-80 space-y-2 text-micro">
                {details.length > 0 && (
                  <dl className="space-y-1">
                    {details.map(([label, value]) => (
                      <div key={label} className="flex gap-2">
                        <dt className="w-24 shrink-0 text-muted-foreground">{label}</dt>
                        <dd className="min-w-0 flex-1 font-mono break-all">{value}</dd>
                      </div>
                    ))}
                  </dl>
                )}
                {mcpServers.length > 0 && (
                  <div className="space-y-1 border-t pt-2">
                    <div className="text-muted-foreground">MCP servers</div>
                    {mcpServers.map((server, i) => (
                      <div key={`${server?.name ?? "server"}-${i}`} className="flex items-center justify-between gap-2">
                        <span className="truncate font-mono">{mcpEntryLabel(server, false)}</span>
                        <span className={server?.status === "connected" ? "text-success" : "text-muted-foreground"}>
                          {server?.status || "unknown"}
                        </span>
                      </div>
                    ))}
                  </div>
                )}
                {mcpErrors.length > 0 && (
                  // The `message` below is CLI-supplied free text, and the
                  // credential scrubber only rewrites an event's Content — it
                  // never touches Metadata. It is shown here anyway: the text
                  // describes the workspace's own .mcp.json to the operator
                  // who owns it, it is the one field you can act on, and this
                  // card is ephemeral. The journal entry for the same event
                  // deliberately carries only name + error type, because that
                  // record is hash-chained and cannot be redacted later.
                  <div className="space-y-1 border-t border-warn/30 pt-2">
                    <div className="text-warn">Skipped: {skippedNames}</div>
                    {!skipCountKnown && (
                      // The alarm is real and the detail is not ours to invent:
                      // say which of the two this is rather than let the
                      // category read as the server's name.
                      <div className="text-muted-foreground">
                        The CLI reported this in a shape this build does not recognise — which servers went, and how many, could not be read from it.
                      </div>
                    )}
                    {mcpErrors.map((err, i) => (
                      <div key={`${err?.name ?? "error"}-${i}`} className="text-muted-foreground">
                        <span className="font-mono">{mcpEntryLabel(err, false)}</span>
                        {err?.name && err?.type ? ` · ${err.type}` : ""}
                        {err?.message ? <div className="break-words">{err.message}</div> : null}
                      </div>
                    ))}
                  </div>
                )}
              </HoverCardContent>
            </HoverCard>
          ) : (
            <div className={pillClass}>{pillContent}</div>
          )}
        </motion.div>
      )
    }

    return (
      <motion.div
        initial={initialAnim}
        animate={arrival.animate}
        transition={transition}
        data-turn-id={turn.id}
      >
      <Message from="assistant">
        <MessageContent className={isError ? "border-destructive/50 bg-destructive/5 rounded-lg px-4 py-3" : ""}>
          <div className={`flex items-center gap-2 text-body ${isError ? "text-destructive" : "text-muted-foreground"}`}>
            <AlertCircle className="h-4 w-4 shrink-0" />
            {content}
          </div>
        </MessageContent>
      </Message>
      {onSendAgain && (
        <div className="flex -mt-1 mb-2">
          <button type="button" onClick={onSendAgain} className="flex items-center gap-1 text-xs text-muted-foreground hover:text-foreground transition-colors">
            <RefreshCw className="h-3 w-3" aria-hidden />
            <span>{sendAgainLabel}</span>
          </button>
        </div>
      )}
      </motion.div>
    )
  }

  // Older Codex streams stored a CLI progress line as an assistant turn.
  // The transient work indicator below the transcript is its replacement.
  const hasTerminalNote = !turn.isStreaming && !!chatTurnStatusNote(turn)
  if (!hasTerminalNote && (turn.parts.length === 0 || turn.parts.every((part) =>
    part.type === "text" && visibleAgentText(part.content) === ""
  ))) return null

  // Assistant turn - use the new grouped component
  const assistantBody = (
    <>
      <AssistantTurn turn={turn} onCopy={onCopy} onFileClick={onFileClick} agentId={agentId} chatId={chatId} workspaceId={workspaceId} />
      {/* A failed run says so in one sentence above (TurnEndNote) and offers
          Try again in plain sight. Otherwise Regenerate is an answer action:
          quiet until hover, revealed by keyboard focus, always on touch. */}
      {isLastAssistant && onRegenerate && !turn.isStreaming && (turn.turnState === "failed" ? (
        <div className="flex -mt-1 mb-2">
          <button
            type="button"
            onClick={onRegenerate}
            className="flex items-center gap-1 rounded-md border border-border px-2 py-1 text-label text-foreground hover:bg-muted/60 transition-colors coarse:min-h-[44px]"
          >
            <RefreshCw className="h-3 w-3" aria-hidden="true" />
            <span>Try again</span>
          </button>
        </div>
      ) : (
        <div className="flex -mt-1 mb-2 opacity-0 transition-opacity group-hover:opacity-100 focus-within:opacity-100 coarse:opacity-100">
          <button
            type="button"
            onClick={onRegenerate}
            className="flex items-center gap-1 text-xs text-muted-foreground hover:text-foreground transition-colors"
            title="Regenerate response"
          >
            <RefreshCw className="h-3 w-3" />
            <span>Regenerate</span>
          </button>
        </div>
      ))}
    </>
  )

  return (
    <motion.div
      initial={initialAnim}
      animate={arrival.animate}
      transition={transition}
      data-turn-id={turn.id}
      className={TURN_GUTTER_GRID}
    >
      {/* The face is the spinner. `turn.isStreaming` is the same flag the
          Regenerate affordance above waits on, so the ring stops at exactly
          the moment the turn becomes actionable. */}
      <div className="pt-0.5">
        <ThinkingAvatar agent={chatAgent} active={!!turn.isStreaming} />
      </div>
      <div className="flex min-w-0 flex-col">{assistantBody}</div>
      <div aria-hidden="true" />
    </motion.div>
  )
}

/** A cheap stand-in for "this turn's content changed".
 *
 *  It exists for the error boundary's `resetKeys` and nothing else, so the two
 *  properties it needs are: it MOVES whenever the payload the renderer reads
 *  moves, and it NEVER THROWS. The second one is not decoration — this runs
 *  outside the boundary, on the same untrusted turn that just brought the
 *  renderer down, so a throw here would escape to the route boundary and take
 *  the page exactly as before.
 *
 *  A streaming turn mutates in place under a constant id: same turn id, same
 *  part id, growing content. So the content LENGTH is what carries recovery,
 *  with the part timestamps for a replacement of equal length (history reload)
 *  and the metadata key count for a payload whose text never changes at all —
 *  a `system_init` turn is all metadata and no content. */
export function turnContentKey(turn: ChatTurn): string {
  // Object.keys does not invoke getters, so metadata that throws the moment it
  // is READ is still safe to count.
  const keyCount = (value: unknown) =>
    value && typeof value === "object" ? Object.keys(value).length : 0
  try {
    const parts = Array.isArray(turn.parts) ? turn.parts : []
    const marks = parts.map((p) => {
      const at = p?.timestamp instanceof Date ? p.timestamp.getTime() : 0
      return `${p?.id ?? ""}:${p?.content?.length ?? 0}:${p?.isStreaming ? 1 : 0}:${keyCount(p?.metadata)}:${at}`
    })
    // The turn's own metadata is rendered too (the ask-form envelope), so it
    // belongs in the key for the same reason the parts' does.
    return `${parts.length}:${turn.isStreaming ? 1 : 0}:${keyCount(turn.metadata)}|${marks.join("|")}`
  } catch {
    // Unreadable is itself a state, and a constant one: the boundary then
    // behaves as it would with an id-only key, which is the old behaviour for
    // this one turn rather than a crash for the whole page.
    return "unreadable"
  }
}

/** The fallback that replaces ONE turn. Deliberately inline and turn-shaped —
 *  it sits in the transcript where the message was, so the reader can see which
 *  message is missing and that the conversation around it is intact. */
function TurnErrorCard({ turn, onRetry }: { turn: ChatTurn; onRetry: () => void }) {
  return (
    <div
      role="alert"
      data-testid="turn-error"
      data-turn-id={turn.id}
      className="my-2 rounded-lg border border-destructive/40 bg-destructive/5 px-4 py-3"
    >
      <div className="flex items-start gap-2">
        <AlertTriangle className="h-4 w-4 shrink-0 text-destructive" aria-hidden="true" />
        <div className="min-w-0 flex-1">
          <p className="text-body text-destructive">This message could not be rendered.</p>
          <p className="mt-1 text-micro text-muted-foreground">
            The rest of the conversation is unaffected and the session is still live.
          </p>
          <button
            type="button"
            onClick={onRetry}
            className="mt-2 flex items-center gap-1 text-micro text-muted-foreground hover:text-foreground transition-colors"
          >
            <RefreshCw className="h-3 w-3" aria-hidden="true" />
            <span>Try again</span>
          </button>
          <p className="mt-2 text-micro text-muted-foreground font-mono">Turn ID: {turn.id}</p>
        </div>
      </div>
    </div>
  )
}

/**
 * Render a single turn, inside its own error boundary.
 *
 * The boundary is here rather than at the two call sites (`chat-panel` and
 * `virtual-conversation`) so that neither can forget it, and it is per TURN
 * rather than per route because of what the route boundary costs: it replaces
 * the page, which unmounts `chat-page-client`, discards `useChat`'s turns and
 * drops the live WebSocket — of the very session that just degraded. A turn
 * renders adapter-supplied values that nothing type-checks (see
 * `lib/adapter-field`), so one of them being unreadable must cost that message
 * and nothing else.
 *
 * Honest limit, same as every React boundary: this catches throws from render
 * and lifecycle only. An event handler or an awaited callback that throws still
 * goes uncaught.
 */
export const TurnRenderer = React.memo(function TurnRenderer(props: TurnRendererProps) {
  const { turn } = props
  return (
    <ErrorBoundary
      // The turn's CONTENT has to be in here, not just its identity.
      //
      // registry.tsx documents what an identity-only key does: a panel that
      // threw once stayed broken until a full reload, because nothing in its
      // keys moved when a good payload arrived. A streaming turn is the same
      // shape of trap and worse — `turn.id` is constant for the whole run while
      // tokens land, so one bad intermediate shape would wedge the message even
      // after the text that follows it renders perfectly.
      resetKeys={[turn.id, turnContentKey(turn)]}
      onError={(error) => {
        // Reporting runs in the boundary's own `componentDidCatch`, which is
        // OUTSIDE anything this boundary catches: a throw here propagates to
        // the route boundary and replaces the page — the exact failure the
        // boundary exists to prevent, reintroduced at the one moment it
        // matters, when a turn has already thrown. Same reasoning as
        // `turnContentKey`'s catch: the reporting path is never allowed to
        // cost more than the turn it is reporting on.
        try {
          Sentry.captureException(error, {
            tags: { boundary: "chat-turn", turnId: turn.id, turnRole: turn.role },
          })
        } catch {
          // Losing one crash report is strictly cheaper than losing the session.
        }
      }}
      fallbackRender={({ resetErrorBoundary }) => (
        <TurnErrorCard turn={turn} onRetry={resetErrorBoundary} />
      )}
    >
      <TurnBody {...props} />
      {props.entityCards && <div className="min-w-0 pl-12 pr-4 md:pr-0">{props.entityCards}</div>}
    </ErrorBoundary>
  )
})
