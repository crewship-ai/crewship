"use client"

import { AGENT_LINKS } from "./links/agent-link"
import { Check, Copy, ThumbsUp, ThumbsDown, AlertCircle, AlertTriangle, Crown, CheckCircle2, ChevronDown, Clock, FileText, DollarSign, Zap, CircleDot, FileCode } from "lucide-react"
import { useArtifactStore } from "@/stores/artifact-store"
import { useEffect, useRef, useState } from "react"
import { feedbackTurnKey, useFeedbackStore } from "@/stores/feedback-store"
import { useSession } from "@/hooks/use-auth"
import { useCurrentWorkspaceId } from "@/hooks/use-workspace"
import { TurnPreferenceFeedback } from "./turn-preference-feedback"
import { InlineRunImages } from "./artifact/inline-run-images"
import { TurnReactions } from "./reactions/turn-reactions"
import {
  Message,
  MessageContent,
  MessageResponse,
  MessageActions,
  MessageAction,
} from "@/components/ai-elements/message"
import {
  Reasoning,
  ReasoningContent,
  ReasoningTrigger,
  useReasoning,
  thinkingLiveLabel,
  thoughtForLabel,
} from "@/components/ai-elements/reasoning"
import { Shimmer } from "@/components/ai-elements/shimmer"
import { Tool, ToolContent, ToolHeader } from "@/components/ai-elements/tool"
import { CodeBlock } from "@/components/ai-elements/code-block"
import { StatusIndicator } from "@/components/features/chat/status-indicator"
import { useChatAgent } from "./chat-agent-context"
import { useSmoothText } from "@/hooks/use-smooth-text"
import type { ChatTurn, TurnPart } from "@/hooks/use-chat"
import { reasoningSeconds, safeThinking } from "@/lib/chat-event-contract"
import { groupTurnParts } from "./turn-grouping"
import { useArtifactToolCardsEnabled } from "./artifact-context/projects/artifact-viewer-context"
import { useSheetRunAudit } from "./artifact-context/sheet/sheet-run-audit"
import { SheetChatCard } from "./artifact-context/sheet/sheet-chat-card"
import { isRepairedSheetAttempt } from "./artifact-context/sheet/sheet-tool-result"
import { CraftCreatedCard, craftCreatedOfTool } from "./artifact-context/craft/craft-created-card"
import { CraftConfirmationOutcomes } from "./artifact-context/craft/craft-confirmation-outcome"
import { CraftConfirmationCard, craftConfirmationOfTool } from "./artifact-context/craft/craft-confirmation-card"
import { ContentRequestCard, contentRequestOfTool } from "./artifact-context/content/content-request-card"
import { useCraftAgentVersions } from "./artifact-context/craft/use-craft-agent-versions"
import { useSheetCardsWorkspace } from "./artifact-context/sheet/sheet-panel-context"
import { ArtifactToolCard, liftArtifactToolNodes, sheetActivityOfTool, sheetRequestKey } from "./artifact-context/projects/artifact-tool-card"
import {
  ACTIVITY_STATE_LABEL,
  plainToolName,
  redactSensitiveKeys,
  stepPhrase,
  toolState,
  type ActivityState,
} from "@/lib/chat-activity"
import { TurnActivity } from "./turn-activity"
import { thinkingHeadline } from "@/lib/chat-thinking"
import { cn } from "@/lib/utils"
import { joinReplyText, visibleAgentText } from "@/lib/chat-text"
import { chatTurnStatusNote } from "@/lib/chat-turn-status"
import { formatCost } from "@/lib/utils/format"
import { formatDurationMillis } from "@/lib/time"

interface AssistantTurnProps {
  turn: ChatTurn
  /** Resolves true once the clipboard confirmed the copy. */
  onCopy: (content: string) => Promise<boolean>
  onFileClick: (fileName: string) => void
  /** Active agent — required for "Open in Artifact" so tabs are scoped
   *  to the agent that produced them. When omitted (older callers,
   *  tests), the affordance is hidden rather than risk cross-agent
   *  reads/writes against the global artifact store. */
  agentId?: string
  /** Active chat id — passed into feedback POSTs so the row lands in
   *  the workspace the chat belongs to (the server derives via
   *  chats.workspace_id) rather than the user's primary workspace
   *  fallback. Optional; tests can omit it. */
  chatId?: string
  /** Workspace that owns the displayed chat. */
  workspaceId?: string
}

function formatTokens(n: number): string {
  if (n >= 1000) return `${(n / 1000).toFixed(1)}k`
  return String(n)
}

function ResultCard({ part }: { part: TurnPart }) {
  const meta = part.metadata ?? {}
  const cost = meta.total_cost_usd as number | undefined
  const durationMs = meta.duration_ms as number | undefined
  const numTurns = meta.num_turns as number | undefined
  const isError = meta.is_error as boolean | undefined
  const usage = meta.usage as Record<string, number> | undefined
  const modelUsage = meta.model_usage as Record<string, Record<string, number>> | undefined
  const errors = meta.errors as string[] | undefined

  const inputTokens = usage?.input_tokens ?? 0
  const outputTokens = usage?.output_tokens ?? 0
  const cacheRead = usage?.cache_read_input_tokens ?? 0

  // The model this turn actually ran on.
  //
  // `meta.model` is the scalar the server stamps from the system/init event —
  // authoritative, and what the durable run record stores. Prefer it always.
  //
  // The fallback exists for events produced before that stamp (an older
  // server, a replayed transcript). It must NOT be `Object.keys(...)[0]`,
  // which is how this line read and why the badge was wrong: `model_usage` is
  // keyed by EVERY model the turn touched, including the small housekeeping
  // model the CLI uses for its own bookkeeping, and Go's encoding/json emits
  // map keys sorted, so "claude-haiku-4-5-…" always arrived ahead of
  // "claude-opus-5". The bug was therefore stable, not flaky.
  //
  // Ranking by token volume rather than by name is deliberate: an agent
  // legitimately configured on the cheap model reports that model as its main
  // one, so any name-based blacklist would then show nothing. Both camelCase
  // and snake_case token fields are read — `model_usage`'s inner objects come
  // through from the CLI camelCase while the sibling `usage` object above is
  // snake_case, and the adapter passes both through untouched.
  const modelName =
    (meta.model as string | undefined) ||
    (modelUsage
      ? Object.entries(modelUsage)
          .map(([id, u]) => {
            const usageRecord = (u ?? {}) as Record<string, number>
            const input = usageRecord.inputTokens ?? usageRecord.input_tokens ?? 0
            const output = usageRecord.outputTokens ?? usageRecord.output_tokens ?? 0
            return { id, total: input + output }
          })
          .sort((a, b) => b.total - a.total)[0]?.id
      : undefined)

  if (isError && errors?.length) {
    return (
      <div className="flex items-center gap-2 px-3 py-2 bg-destructive/10 dark:bg-destructive/30 border border-destructive/25 dark:border-destructive rounded-lg text-label text-destructive dark:text-destructive max-w-lg">
        <AlertCircle className="h-4 w-4 shrink-0" />
        <span>{errors.join("; ")}</span>
      </div>
    )
  }

  // Compact one-line summary for the trigger
  const summaryParts: string[] = []
  if (cost != null && cost > 0) summaryParts.push(formatCost(cost, true))
  if (durationMs != null && durationMs > 0) summaryParts.push(formatDurationMillis(durationMs))
  if (numTurns != null && numTurns > 0) summaryParts.push(`${numTurns} turn${numTurns !== 1 ? "s" : ""}`)
  if (modelName) summaryParts.push(modelName)

  return (
    <details
      // The numbers stay exactly as accurate and stop being what the eye lands
      // on. `group-hover` is the turn's own group, set on the turn wrapper in
      // turn-renderer, so the line appears when the reader is already looking
      // at this reply; `focus-within` keeps it reachable without a pointer.
      className={cn(
        "max-w-lg group",
        "opacity-0 transition-opacity focus-within:opacity-100 group-hover:opacity-100 coarse:opacity-100 open:opacity-100",
      )}
    >
      <summary className="flex items-center gap-2 text-micro text-muted-foreground cursor-pointer hover:text-foreground select-none list-none">
        <DollarSign className="h-3 w-3 shrink-0" />
        <span>{summaryParts.join(" · ") || "Run complete"}</span>
        <span className="text-micro opacity-60 group-open:hidden">&#9654;</span>
        <span className="text-micro opacity-60 hidden group-open:inline">&#9660;</span>
      </summary>
      <div className="mt-1.5 bg-muted/30 border rounded-lg px-4 py-3 space-y-2">
        <div className="flex items-center gap-4 flex-wrap text-label">
          {cost != null && cost > 0 && (
            <span className="flex items-center gap-1 text-success dark:text-success font-medium">
              <DollarSign className="h-3 w-3" />
              {formatCost(cost, true)}
            </span>
          )}
          {durationMs != null && durationMs > 0 && (
            <span className="flex items-center gap-1 text-muted-foreground">
              <Clock className="h-3 w-3" />
              {formatDurationMillis(durationMs)}
            </span>
          )}
          {numTurns != null && numTurns > 0 && (
            <span className="flex items-center gap-1 text-muted-foreground">
              <Zap className="h-3 w-3" />
              {numTurns} turn{numTurns !== 1 ? "s" : ""}
            </span>
          )}
          {modelName && (
            <span className="text-muted-foreground font-mono text-micro">
              {modelName}
            </span>
          )}
        </div>
        {(inputTokens > 0 || outputTokens > 0) && (
          <div className="flex items-center gap-3 text-micro text-muted-foreground">
            <span>In: <strong className="text-foreground">{formatTokens(inputTokens)}</strong></span>
            <span>Out: <strong className="text-foreground">{formatTokens(outputTokens)}</strong></span>
            {cacheRead > 0 && <span>Cache: <strong className="text-foreground">{formatTokens(cacheRead)}</strong></span>}
          </div>
        )}
      </div>
    </details>
  )
}

interface TodoItem {
  content: string
  status: "pending" | "in_progress" | "completed"
  activeForm?: string
}

function TodoWriteCard({ part, agentId }: { part: TurnPart; agentId?: string }) {
  const input = part.metadata?.input as { todos?: TodoItem[] } | undefined
  const todos = input?.todos
  if (!todos?.length) return <DefaultToolCall part={part} agentId={agentId} />

  const completed = todos.filter((t) => t.status === "completed").length
  const inProgress = todos.filter((t) => t.status === "in_progress").length
  const pct = Math.round((completed / todos.length) * 100)

  return (
    <div className="max-w-md">
      <div className="bg-muted/30 border rounded-lg overflow-hidden">
        <div className="px-4 py-2.5 border-b flex items-center justify-between">
          <span className="text-label font-medium flex items-center gap-1.5">
            <CheckCircle2 className="h-3.5 w-3.5 text-muted-foreground" />
            Agent Progress
          </span>
          <span className="text-micro text-muted-foreground">{completed}/{todos.length}</span>
        </div>
        <div className="px-4 py-2 space-y-1">
          {todos.map((todo, i) => (
            <div key={i} className="flex items-start gap-2 text-label py-0.5">
              {todo.status === "completed" ? (
                <CheckCircle2 className="h-3.5 w-3.5 text-success shrink-0 mt-0.5" />
              ) : todo.status === "in_progress" ? (
                <Clock className="h-3.5 w-3.5 text-warn shrink-0 mt-0.5 animate-spin" />
              ) : (
                <CircleDot className="h-3.5 w-3.5 text-muted-foreground-soft shrink-0 mt-0.5" />
              )}
              <span className={todo.status === "completed" ? "text-muted-foreground line-through" : ""}>{todo.content}</span>
            </div>
          ))}
        </div>
        <div className="px-4 py-2 border-t">
          <progress
            value={pct}
            max={100}
            aria-label={`Progress ${pct}%`}
            className="h-1.5 w-full overflow-hidden rounded-full bg-muted [&::-webkit-progress-bar]:bg-muted [&::-webkit-progress-bar]:rounded-full [&::-webkit-progress-value]:bg-success [&::-webkit-progress-value]:rounded-full [&::-webkit-progress-value]:transition-all [&::-moz-progress-bar]:bg-success [&::-moz-progress-bar]:rounded-full"
          />
          {inProgress > 0 && (
            <p className="text-micro text-warn mt-1">{inProgress} in progress</p>
          )}
        </div>
      </div>
    </div>
  )
}

function TaskCard({ part, agentId }: { part: TurnPart; agentId?: string }) {
  const input = part.metadata?.input as { description?: string; prompt?: string; subagent_type?: string } | undefined
  if (!input?.description) return <DefaultToolCall part={part} agentId={agentId} />

  const isCompleted = part.activity ? part.activity.state === "succeeded" : !!part.metadata?.completed
  const promptPreview = input.prompt ? (input.prompt.length > 120 ? input.prompt.slice(0, 120) + "..." : input.prompt) : null

  return (
    <div className="max-w-lg">
      <div className="bg-primary/5 border border-primary/20 border-l-4 border-l-amber-400 rounded-lg overflow-hidden">
        <div className="px-4 py-3">
          <div className="flex items-center gap-2 text-label">
            <Crown className="h-3.5 w-3.5 text-warn" />
            <span className="font-medium">Subagent: {input.subagent_type ?? "worker"}</span>
            {isCompleted ? (
              <span className="ml-auto inline-flex items-center gap-1 px-2 py-0.5 rounded-full text-micro bg-success/10 dark:bg-success/30 text-success dark:text-success">
                <CheckCircle2 className="h-3 w-3" /> Done
              </span>
            ) : (
              <span className="ml-auto inline-flex items-center gap-1 px-2 py-0.5 rounded-full text-micro bg-warn/10 dark:bg-warn/30 text-warn dark:text-warn">
                <Clock className="h-3 w-3 animate-spin" /> Working
              </span>
            )}
          </div>
          <p className="text-body font-medium mt-1.5">{input.description}</p>
          {promptPreview && (
            <p className="text-label text-muted-foreground mt-1 bg-background rounded px-2.5 py-1.5 border">{promptPreview}</p>
          )}
        </div>
      </div>
    </div>
  )
}

const FILE_TOOLS = new Set(["Edit", "Write", "MultiEdit", "Read", "NotebookEdit"])

function DefaultToolCall({ part, agentId, state }: { part: TurnPart; agentId?: string; state?: ActivityState }) {
  const toolName = part.activity?.name ?? part.activity?.kind ?? (part.metadata?.tool_name as string) ?? part.content ?? "Tool"
  // `state` is the resolved step state (typed activity, paired result, or turn
  // liveness); without it fall back to what this one part says about itself.
  const resolved = state ?? (part.activity ? toolState({ call: part }, true) : undefined)
  const isCompleted = resolved ? resolved === "succeeded" : !!part.metadata?.completed
  const rawInput = part.activity ? part.activity.parameters : part.metadata?.input as Record<string, unknown> | undefined
  const input = rawInput ? redactSensitiveKeys(rawInput) as Record<string, unknown> : undefined
  const openArtifact = useArtifactStore((s) => s.openFile)

  // An MCP tool (mcp__<server>__<tool>) is named by what it did, from its
  // input; a subtitle is only ever a string field, never an object as text.
  const plain = plainToolName(toolName)
  const named = plain !== toolName || plain.startsWith("craft_sheet_")
  const str = (v: unknown) => (typeof v === "string" && v ? v : undefined)
  let subtitle = ""
  let filePath: string | null = null
  if (input && !named) {
    if (str(input.file_path)) {
      subtitle = str(input.file_path)!
      filePath = subtitle
    }
    else if (str(input.command)) subtitle = `$ ${str(input.command)!.slice(0, 60)}${str(input.command)!.length > 60 ? "..." : ""}`
    else if (str(input.url)) subtitle = str(input.url)!
    else if (str(input.query)) subtitle = str(input.query)!
    else if (str(input.pattern)) subtitle = str(input.pattern)!
  }
  const title = named ? stepPhrase({ call: part }, resolved === "succeeded" ? "done" : "doing") : subtitle ? `${toolName}  ${subtitle}` : toolName

  // Reject absolute paths and traversal segments before exposing the
  // "Open in Artifact" affordance — a crafted tool payload could
  // otherwise surface arbitrary host paths.
  const isSafeArtifactPath = (p: string | null): p is string => {
    if (!p) return false
    if (p.startsWith("/") || p.startsWith("\\")) return false
    if (/(^|\/)\.\.(\/|$)/.test(p)) return false
    return p.length > 0
  }
  const safeFilePath = isSafeArtifactPath(filePath) ? filePath : null
  // agentId is required for safe scoping — without it we can't bind the
  // tab to the agent that produced it, so don't expose the affordance.
  const canOpenArtifact = safeFilePath && FILE_TOOLS.has(toolName) && !!agentId
  const fileName = safeFilePath ? safeFilePath.split("/").pop() ?? safeFilePath : ""

  const details = <>
    {input != null && <CodeBlock code={JSON.stringify(input, null, 2)} language="json" />}
    {part.activity?.output !== undefined && <pre className="text-xs whitespace-pre-wrap break-all max-h-64 overflow-y-auto">{part.activity.output}</pre>}
    {part.activity?.diff !== undefined && <CodeBlock code={part.activity.diff} language="diff" />}
    {part.activity?.truncated && <p className="text-label text-muted-foreground">Details truncated</p>}
  </>
  return (
    <div className="flex flex-col gap-1.5">
      <Tool defaultOpen={false}>
        <ToolHeader
          title={title}
          type="tool-invocation"
          state={resolved === "denied" ? "output-denied"
            : resolved === "failed" || resolved === "interrupted" || resolved === "unknown" ? "output-error"
            : resolved === "awaiting_approval" ? "approval-requested"
            : part.activity?.state === "input_streaming" ? "input-streaming"
            : isCompleted ? "output-available" : "input-available"}
          statusLabel={resolved === "unknown" ? ACTIVITY_STATE_LABEL.unknown : undefined}
        />
        <ToolContent>
          {details}
        </ToolContent>
      </Tool>
      {resolved && ["failed", "denied", "interrupted"].includes(resolved) && (
        <span className="text-label text-warn">{ACTIVITY_STATE_LABEL[resolved]}</span>
      )}
      {canOpenArtifact && safeFilePath && agentId && (
        <button
          type="button"
          onClick={() =>
            openArtifact({
              id: `${agentId}::${safeFilePath}`,
              agentId,
              path: safeFilePath,
              title: fileName,
            })
          }
          className="flex items-center gap-2 px-3 py-1.5 bg-primary/5 border border-primary/20 rounded-lg text-label text-primary hover:bg-primary/10 max-w-md transition-colors w-fit"
        >
          <FileCode className="h-3.5 w-3.5" />
          <span>Open in Artifact</span>
          <span className="font-mono text-micro text-muted-foreground truncate max-w-[200px]">{fileName}</span>
        </button>
      )}
    </div>
  )
}

function InlineToolCall({ part, agentId }: { part: TurnPart; agentId?: string }) {
  if (part.activity) return <DefaultToolCall part={part} agentId={agentId} state={toolState({ call: part }, true)} />
  const toolName = (part.metadata?.tool_name as string) ?? part.content ?? "Tool"

  switch (toolName) {
    case "TodoWrite": return <TodoWriteCard part={part} agentId={agentId} />
    case "Task": return <TaskCard part={part} agentId={agentId} />
    default: return <DefaultToolCall part={part} agentId={agentId} state={toolState({ call: part }, true)} />
  }
}

function InlineToolResult({ part }: { part: TurnPart }) {
  const content = part.content ?? ""
  const isLong = content.length > 200

  return (
    <Tool defaultOpen={false}>
      <ToolHeader
        title={`Result${isLong ? ` (${content.length} chars)` : ""}`}
        type="tool-invocation"
        state={part.metadata?.is_error === true ? "output-error" : "output-available"}
      />
      <ToolContent>
        <pre className="text-xs whitespace-pre-wrap break-all max-h-64 overflow-y-auto">{content || "(empty)"}</pre>
      </ToolContent>
    </Tool>
  )
}

function DelegationContent({ content }: { content: string }) {
  const targetMatch = content.match(/to\s+([^]]+?)(?:\s*\(|$)/)
  const taskMatch = content.match(/"([^"]+)"/)
  const completedMatch = content.match(/Completed in (.+)/)
  const isCompleted = !!completedMatch

  return (
    <div className="max-w-xl">
      <div className="bg-primary/5 border border-primary/20 border-l-4 border-l-[#4ECDC4] rounded-lg overflow-hidden">
        <div className="px-4 py-3">
          <div className="flex items-center gap-2 text-label">
            <Crown className="h-3.5 w-3.5 text-warn" />
            <span className="font-medium text-muted-foreground">Delegated to</span>
            <span className="font-semibold">{targetMatch?.[1] ?? "Agent"}</span>
          </div>
          {taskMatch && (
            <div className="mt-1.5 text-label text-muted-foreground bg-background rounded px-2.5 py-1.5 border">
              {taskMatch[1]}
            </div>
          )}
          <div className="mt-2 flex items-center gap-2">
            {isCompleted ? (
              <span className="inline-flex items-center gap-1 px-2 py-0.5 rounded-full text-micro font-medium bg-success/10 dark:bg-success/30 text-success dark:text-success">
                <CheckCircle2 className="h-3 w-3" />
                Completed in {completedMatch[1]}
              </span>
            ) : (
              <span className="inline-flex items-center gap-1 px-2 py-0.5 rounded-full text-micro font-medium bg-warn/10 dark:bg-warn/30 text-warn dark:text-warn">
                <Clock className="h-3 w-3 animate-spin" />
                In progress...
              </span>
            )}
          </div>
        </div>
      </div>
    </div>
  )
}

/** Streamed prose bubble. useSmoothText decouples bursty WS chunk arrival
 *  from the visual reveal (constant-rate, backlog-adaptive) so text flows
 *  in smoothly instead of popping in sentence-sized jumps. The trailing
 *  space while streaming reduces Streamdown reflow at the growing edge. */
function StreamingProse({ content, streaming }: { content: string; streaming: boolean }) {
  const text = useSmoothText(content, streaming)
  return (
    <MessageContent>
      <MessageResponse components={AGENT_LINKS}>{streaming ? text + " " : text}</MessageResponse>
    </MessageContent>
  )
}

/**
 * The v2 reasoning header: one line, no glyph of its own.
 *
 * Classic draws a brain icon here. v2 does not, because the turn already has
 * a face in the left gutter and that face IS the activity indicator — two
 * animated marks on one turn is one more than the reader can attribute.
 * Named, too: in a crew of seven, "Morgan is thinking" is the sentence the
 * reader is actually waiting on, where "Thinking…" could be anyone.
 *
 * Rendered as a component rather than an element so it can call
 * `useReasoning()` — the timer and the open state live in the Reasoning
 * provider, and its children render inside it.
 */
function ReasoningLabel({ agentName, headline }: { agentName: string | null; headline?: string }) {
  const { isStreaming, isOpen, duration, elapsed } = useReasoning()
  const who = agentName?.trim() || "Agent"
  return (
    <>
      {/* aria-live off for the same reason the default trigger sets it: the
          label ticks once a second and must not be announced each time. */}
      <span aria-live="off" className="text-label">
        {isStreaming ? (
          <Shimmer duration={1.6}>{`${who} is ${thinkingLiveLabel(elapsed).toLowerCase()}`}</Shimmer>
        ) : (
          thoughtForLabel(duration)
        )}
      </span>
      {!isStreaming && headline && <span className="min-w-0 truncate text-label text-muted-foreground" data-testid="thinking-headline">· {headline}</span>}
      <ChevronDown
        aria-hidden="true"
        className={cn("h-3.5 w-3.5 transition-transform", isOpen ? "rotate-180" : "rotate-0")}
      />
    </>
  )
}

/** One reasoning block: typed safe summary with persisted timing only,
 *  smooth-revealed content while streaming. Same trailing-space reflow
 *  workaround as StreamingProse — the reasoning body is Streamdown too.
 *
 *  On `defaultOpen`: classic opens the block while it streams, which puts the
 *  model's private deliberation in the middle of the conversation and then
 *  takes it away a second later. v2 never opens it for you — the chevron is
 *  still there, because a wrong answer is exactly when you want to read the
 *  reasoning, but reaching for it is the reader's decision. */
function ThinkingBlock({ part }: { part: TurnPart }) {
  const thinking = safeThinking(part.thinking)
  const streaming = thinking.state === "running"
  const body = thinking.visibility === "summary" ? thinking.summary ?? "" : thinking.visibility === "redacted" ? "Reasoning redacted" : "Reasoning unavailable"
  const text = useSmoothText(body, streaming)
  const agent = useChatAgent()
  return (
    <Reasoning isStreaming={streaming} duration={reasoningSeconds(thinking)} defaultOpen={false}>
      <ReasoningTrigger>
        <ReasoningLabel agentName={agent?.name ?? null} headline={thinkingHeadline(thinking)} />
      </ReasoningTrigger>
      <ReasoningContent>{(streaming ? text + " " : text) + (thinking.state === "cut_off" ? " — interrupted" : "")}</ReasoningContent>
    </Reasoning>
  )
}

/** Says how a turn ended when it did not complete, and that Stop is pending until the server confirms it. */
function TurnEndNote({ turn }: { turn: ChatTurn }) {
  const text = chatTurnStatusNote(turn)
  if (!text) return null
  return <p role="status" className="text-label text-muted-foreground">{text}</p>
}

export function AssistantTurn({ turn, onCopy, onFileClick, agentId, chatId, workspaceId }: AssistantTurnProps) {
  const artifactCards = useArtifactToolCardsEnabled()
  // Sheet cards come with the chat that shows Sheets, whatever the artifact projects flag says.
  const sheetCards = useSheetCardsWorkspace() !== null
  const visibleParts = turn.parts
    .map((part) => part.type === "text" ? { ...part, content: visibleAgentText(part.content) } : part)
    .filter((part) => part.type !== "text" || part.content !== "")
  const partOrder = new Map(visibleParts.map((part, index) => [part.id, index] as const))
  const orderOf = (part: TurnPart) => partOrder.get(part.id)
  // Collect all text content for copy action
  const fullText = joinReplyText(turn.parts)

  // Check if any text part has delegation content
  const hasDelegation = visibleParts.some(
    (p) => p.type === "text" && p.content.startsWith("[DELEGATED")
  )

  // Check for file creation notification
  const fileCreationPart = visibleParts.find(
    (p) => p.type === "text" && /file (created|written|saved)/i.test(p.content)
  )
  const fileMatchRaw = fileCreationPart?.content.match(/[`"]?([a-zA-Z0-9_\-/.]+\.[a-zA-Z0-9]+)[`"]?/)
  // Sanitize: reject path traversal and absolute paths
  const fileMatch = fileMatchRaw && fileMatchRaw[1] &&
    !fileMatchRaw[1].includes("..") &&
    !fileMatchRaw[1].startsWith("/") ? fileMatchRaw : null

  const grouped = groupTurnParts(visibleParts)
  // Every tool step, the ones lifted into cards included, counts in the line
  // and is listed in its dialog; questions and approvals are their own parts.
  const turnTools = grouped.flatMap((node) => node.kind === "activity" ? node.tools : [])
  // A craft_call that saved a version reaches the open editor of that document.
  useCraftAgentVersions(turnTools)
  // A Craft change the person must confirm first (craft_call needs_confirmation), or an agent asking to add
  // content to one of their pages, is a card below the activity line.
  const confirmationCards = workspaceId && agentId && chatId
    ? turnTools.flatMap((t) => {
        const request = contentRequestOfTool(t.call, t.result)
        if (request) return [<ContentRequestCard key={`content-${request}`} requestId={request} workspaceId={workspaceId} agentId={agentId} chatId={chatId} />]
        const created = craftCreatedOfTool(t.call, t.result)
        if (created) return [<CraftCreatedCard key={`created-${created}`} pageId={created} workspaceId={workspaceId} chatId={chatId} live={turn.isStreaming} />]
        const confirmation = craftConfirmationOfTool(t.call, t.result)
        return confirmation ? [<CraftConfirmationCard key={`confirm-${confirmation.id}`} confirmation={confirmation} workspaceId={workspaceId} agentId={agentId} chatId={chatId} group={`turn:${turn.id}`} />] : []
      })
    : []
  const nodes = liftArtifactToolNodes(grouped, { projects: artifactCards, sheets: sheetCards || artifactCards })
  const activityAt = turnTools.length > 0 ? nodes.findIndex((node) => node.kind === "activity" || node.kind === "artifact") : -1
  const audit = useSheetRunAudit(sheetCards && !turn.isStreaming ? workspaceId : undefined, chatId, turn.runId)
  const auditByRequest = new Map(audit.map(item => [item.requestKey, item]))
  const displayedAudits = new Set<string>()
  const sheetSteps = nodes.map((node) => node.kind === "artifact" ? sheetActivityOfTool(node.tool) : null)

  return (
    <Message from="assistant">
      {turn.streamIncomplete && <p role="status" className="text-sm text-muted-foreground">Partial response — stream recovery pending</p>}
      {nodes.map((node, index) => {
        // The turn's tool steps are one activity line, at the place of the
        // first of them; the steps themselves open in its dialog. A Sheet or
        // artifact card is a result the person needs and stays in place.
        const activity = index === activityAt ? [<TurnActivity key="turn-activity" tools={turnTools} turn={turn} order={orderOf} onCopy={onCopy} />, ...confirmationCards] : null
        if (node.kind === "artifact") {
          const shown = sheetSteps[index]
          if (isRepairedSheetAttempt(sheetSteps, index)) return activity
          const key = audit.length > 0 ? sheetRequestKey(node.tool.call) : undefined
          const durable = key ? auditByRequest.get(key) : undefined
          if (durable && (shown?.state === "running" || shown?.reason === "engine_failed")) {
            displayedAudits.add(durable.auditId)
            return [activity, <SheetChatCard key={`audit-${durable.auditId}`} activity={durable} turnStreaming={false} />]
          }
          if (shown?.auditId) displayedAudits.add(shown.auditId)
          return [activity, <ArtifactToolCard key={`art-${node.tool.call.id}`} call={node.tool.call} result={node.tool.result} turnStreaming={turn.isStreaming} />]
        }
        if (node.kind === "activity") return activity
        const part = node.part
        switch (part.type) {
          case "status":
            return <StatusIndicator key={part.id} content={part.content} />

          case "thinking":
            return <ThinkingBlock key={part.id} part={part} />

          case "activity":
            return part.activity ? <InlineToolCall key={part.id} part={part} agentId={agentId} /> : <p key={part.id}>Activity unavailable</p>

          case "tool_call":
            return <InlineToolCall key={part.id} part={part} agentId={agentId} />

          case "tool_result":
            return <InlineToolResult key={part.id} part={part} />

          case "output":
            return <p key={part.id} role="status" className="text-label text-muted-foreground">{part.output?.label ?? `Output ${part.output?.state ?? "unavailable"}`}</p>

          case "error":
            if (part.content.toLowerCase().includes("rate limit") || part.content.toLowerCase().includes("429")) {
              return (
                <div key={part.id} className="flex items-center gap-2 px-3 py-2 bg-warn/10 dark:bg-warn/30 border border-warn/25 dark:border-warn rounded-lg text-label text-warn dark:text-warn max-w-md">
                  <AlertTriangle className="h-4 w-4 shrink-0" />
                  <span>{part.content}</span>
                </div>
              )
            }
            return (
              <MessageContent key={part.id} className="border-destructive/50 bg-destructive/5 rounded-lg px-4 py-3">
                <div className="flex items-center gap-2 text-destructive text-body">
                  <AlertCircle className="h-4 w-4 shrink-0" />
                  {part.content}
                </div>
              </MessageContent>
            )

          case "image": {
            const allowedMedia = new Set(["image/png", "image/jpeg", "image/webp", "image/gif"])
            const rawMedia = typeof part.metadata?.media_type === "string" ? part.metadata.media_type : "image/png"
            const mediaType = allowedMedia.has(rawMedia) ? rawMedia : "image/png"
            return (
              <div key={part.id} className="max-w-md rounded-lg overflow-hidden border">
                <img
                  src={`data:${mediaType};base64,${part.content}`}
                  alt="Agent screenshot"
                  className="w-full h-auto"
                  loading="lazy"
                  decoding="async"
                />
              </div>
            )
          }

          case "result":
            return <ResultCard key={part.id} part={part} />

          case "text":
            if (part.content.startsWith("[DELEGATED")) {
              return <DelegationContent key={part.id} content={part.content} />
            }
            return <StreamingProse key={part.id} content={part.content} streaming={!!part.isStreaming} />

          default:
            return null
        }
      })}

      {!turn.isStreaming && <CraftConfirmationOutcomes group={`turn:${turn.id}`} />}
      <TurnEndNote turn={turn} />

      {audit.filter(item => !displayedAudits.has(item.auditId)).map(item =>
        <SheetChatCard key={`audit-${item.auditId}`} activity={item} turnStreaming={false} />
      )}
      {agentId && workspaceId && chatId && turn.runId && !turn.isStreaming && <InlineRunImages agentId={agentId} workspaceId={workspaceId} chatId={chatId} runId={turn.runId} />}

      {/* File creation notification */}
      {fileMatch && !turn.isStreaming && (
        <button
          onClick={() => onFileClick(fileMatch[1])}
          className="flex items-center gap-2 px-3 py-2 bg-primary/5 border border-primary/20 rounded-lg text-label text-primary hover:bg-primary/10 max-w-md transition-colors"
        >
          <FileText className="h-4 w-4" />
          <span>File created: <span className="font-mono font-medium">{fileMatch[1]}</span></span>
          <span className="ml-auto font-medium">Preview &rarr;</span>
        </button>
      )}

      {/* Reactions row — server-backed, so it needs the chat id */}
      <TurnReactions chatId={chatId} messageId={turn.id} streaming={turn.isStreaming} />

      {/* Actions (only when done streaming and has text content) */}
      {!turn.isStreaming && fullText && !hasDelegation && (
        <TurnFeedbackActions turn={turn} onCopy={onCopy} fullText={fullText} chatId={chatId} workspaceId={workspaceId} agentId={agentId} />
      )}
    </Message>
  )
}

// TurnFeedbackActions wires the per-turn message actions (Copy / thumbs /
// emoji picker) into the typed feedback store. The thumbs are kept
// separate from the open-emoji ReactionPicker on purpose: thumbs are a
// structured eval signal that the ADLC phase-7 loop reads, while emoji
// reactions are social/decorative. Mixing them would force the eval
// dataset builder to filter on Unicode codepoints.
//
// The parent supplies the displayed chat and its owning workspace. POST
// uses the chat for server-side workspace derivation; the workspace scopes
// local votes and DELETE after a fork copies message IDs.
function TurnFeedbackActions({
  turn,
  onCopy,
  fullText,
  chatId,
  workspaceId: chatWorkspaceId,
  agentId,
}: {
  turn: ChatTurn
  /** Resolves true once the clipboard confirmed the copy. */
  onCopy: (content: string) => Promise<boolean>
  fullText: string
  chatId?: string
  workspaceId?: string
  agentId?: string
}) {
  // Bind the feedback store to the authenticated user. Without this,
  // signing out and back in as a different account on the same browser
  // would rehydrate the previous user's votes — a privacy leak the
  // store's setUser action guards against by clearing byTurn on any
  // user switch (including null → real user on first auth resolve).
  const session = useSession()
  const setUser = useFeedbackStore((s) => s.setUser)
  const boundUserId = useFeedbackStore((s) => s.userId)
  useEffect(() => {
    const currentId = session.data?.user.id ?? null
    if (boundUserId !== currentId) {
      setUser(currentId)
    }
  }, [session.data?.user.id, boundUserId, setUser])

  const selectedWorkspaceId = useCurrentWorkspaceId()
  const workspaceId = chatWorkspaceId ?? selectedWorkspaceId ?? undefined
  const turnKey = feedbackTurnKey(turn.id, workspaceId)
  const submitted = useFeedbackStore((s) => s.byTurn[turnKey]) ?? {}
  const submit = useFeedbackStore((s) => s.submit)
  const reset = useFeedbackStore((s) => s.reset)

  // trace_id is plumbed through ChatTurn.metadata when the WS event
  // for the assistant turn carries it. Backend wiring (orchestrator →
  // WS payload → useChat → ChatTurn) is a tracked follow-up — until
  // then this resolves to undefined and the feedback POST simply omits
  // the field. No double-cast: the optional shape is now part of the
  // ChatTurn interface in hooks/use-chat.ts.
  const traceId = turn.metadata?.trace_id

  // "Copied" is said only after the clipboard confirmed it; a refusal is said too.
  const [copy, setCopy] = useState<"idle" | "copied" | "failed">("idle")
  const copyTimer = useRef<ReturnType<typeof setTimeout>>(undefined)
  const mounted = useRef(true)
  useEffect(() => { mounted.current = true; return () => { mounted.current = false; clearTimeout(copyTimer.current) } }, [])
  const copyReply = async () => {
    const ok = await onCopy(fullText)
    if (!mounted.current) return
    clearTimeout(copyTimer.current)
    setCopy(ok ? "copied" : "failed")
    copyTimer.current = setTimeout(() => setCopy("idle"), ok ? 2000 : 6000)
  }

  const handle = (signal: "helpful" | "not_helpful") => {
    // Per-(turn, signal) sequencing lives inside the store — submit
    // and reset chain through the same in-flight Promise so a fast
    // click → click again can't have its DELETE land before the prior
    // POST creates the row. We don't need to gate at the call site.
    if (submitted[signal]) {
      void reset(turn.id, signal, { workspaceId })
      return
    }
    void submit(turn.id, signal, { workspaceId, chatId, traceId })
  }

  return (
    <MessageActions
      // Same treatment as the cost line, for the same reason: four controls
      // under every single reply is four controls the eye has to step over to
      // reach the next thing anybody said. They appear on the turn the reader
      // is actually looking at.
      //
      // `focus-within` is not optional here — these are the only way to
      // register feedback, and hover-only would put them out of reach of a
      // keyboard entirely.
      // A touch screen has no hover: there they always show (#3874), as the
      // Issues board's card actions do.
      className={cn("flex-wrap transition-opacity focus-within:opacity-100 group-hover:opacity-100 pointer-coarse:opacity-100", submitted.helpful || submitted.not_helpful || copy !== "idle" ? "opacity-100" : "opacity-0")}
    >
      <MessageAction tooltip={copy === "copied" ? "Copied" : "Copy"} label="Copy" onClick={() => void copyReply()}>
        {copy === "copied" ? <Check className="h-3.5 w-3.5 text-success" /> : <Copy className="h-3.5 w-3.5" />}
      </MessageAction>
      {copy !== "idle" && <span role="status" className={copy === "failed" ? "basis-full text-label text-muted-foreground" : "sr-only"}>
        {copy === "copied" ? "Copied to clipboard" : "Copy failed. Select the text and copy it with your keyboard."}
      </span>}
      <MessageAction
        tooltip={submitted.helpful ? "Marked good — click to undo" : "Good response"}
        onClick={() => handle("helpful")}
        aria-pressed={!!submitted.helpful}
        data-active={submitted.helpful ? "true" : "false"}
      >
        <ThumbsUp
          className={"h-3.5 w-3.5 " + (submitted.helpful ? "text-success" : "")}
        />
      </MessageAction>
      <MessageAction
        tooltip={submitted.not_helpful ? "Marked bad — click to undo" : "Bad response"}
        onClick={() => handle("not_helpful")}
        aria-pressed={!!submitted.not_helpful}
        data-active={submitted.not_helpful ? "true" : "false"}
      >
        <ThumbsDown
          className={"h-3.5 w-3.5 " + (submitted.not_helpful ? "text-destructive" : "")}
        />
      </MessageAction>
      {agentId && workspaceId && session.data?.user.id && (submitted.helpful || submitted.not_helpful) && <TurnPreferenceFeedback
        key={`${session.data.user.id}:${workspaceId}:${turn.id}:${submitted.not_helpful ? "not_helpful" : "helpful"}`}
        agentId={agentId} workspaceId={workspaceId} userId={session.data.user.id} messageId={turn.id}
        signal={submitted.not_helpful ? "not_helpful" : "helpful"} chatId={chatId} traceId={traceId} />}
      {/* No emoji picker.
       *
       * Reactions persist — `message_reactions`, keyed per (chat, message,
       * emoji, user) — and they render back, which is why `TurnReactions`
       * above stays. But an emoji is addressed to somebody, and in a
       * one-person chat there is nobody in the room to read it: nothing
       * downstream consumes the table, and the only reader is the person who
       * clicked. The thumbs stay because they are a different thing wearing a
       * similar shape — `message_feedback` carries a trace_id back to the run
       * that produced the answer, and `crewship feedback` reads it.
       *
       * When more than one person is in a thread this comes back, because then
       * the emoji finally has an audience — `TurnReactionPicker` is still
       * exported and tested for that day. */}
    </MessageActions>
  )
}
