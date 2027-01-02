import type { ChatTurn, TurnPart } from "@/hooks/use-chat"
import { currentStepLabel, flattenSteps, formatElapsed, settleRetries, stepPhrase, toolIdOf, toolState, type ActivityState } from "@/lib/chat-activity"
import { reasoningSeconds, safeThinking } from "@/lib/chat-event-contract"
import { thoughtForLabel } from "@/components/ai-elements/reasoning"
import { getModelLabel } from "@/lib/cli-adapters"
import { formatCost } from "@/lib/utils/format"
import { joinReplyText } from "@/lib/chat-text"
import { groupTurnParts, type ToolNode } from "../../turn-grouping"
import { singleToolErrorJSON, toolNameOf, toolOutcomeOf } from "../cards/tool-part"

/**
 * Pure reads of one assistant turn for the v5 thread. Nothing here renders;
 * the components read these so the rules (what counts as a step, when a turn
 * says "Stopped") are testable without a DOM.
 */

/** One row of the collapsed activity (V5): a thinking pass or a tool step. */
export interface ActivityRow {
  id: string
  kind: "thinking" | "tool"
  /** "Thought for 3 seconds", "Read Loan book.xlsx", "Reading Loan book.xlsx". */
  label: string
  state: ActivityState
  /** Readable detail behind the row's chevron: the reasoning summary, or the tool's output. */
  detail?: string
}

function thinkingRow(part: TurnPart): ActivityRow {
  const thinking = safeThinking(part.thinking)
  const running = thinking.state === "running" || (!part.thinking && !!part.isStreaming)
  const seconds = reasoningSeconds(thinking)
  const label = running ? "Thinking…" : seconds !== undefined ? thoughtForLabel(seconds) : "Thought"
  const detail = thinking.visibility === "summary" ? thinking.summary : part.thinking ? undefined : part.content || undefined
  return { id: part.id, kind: "thinking", label, state: running ? "running" : "succeeded", detail: detail?.trim() || undefined }
}

// Keep the server identity. A different MCP server can export the same tool.
const memoryWriteName = /^(?:memory\.|(?:mcp__crewship-memory__|crewship-memory[._])memory[._])(write|append_daily)$/

function memoryWriteRow({ call, result }: ToolNode, state: ActivityState): ActivityRow | undefined {
  const match = memoryWriteName.exec(toolNameOf(call))
  if (!match) return undefined

  // A refusal can contain current_entries. Never use the raw result as detail.
  const row: ActivityRow = { id: call.id, kind: "tool", label: stepPhrase({ call }, state === "running" ? "doing" : "done"), state }
  // Codex sends the MCP envelope without metadata.is_error, which makes
  // toolState default to succeeded even for an error (parser_codex.go).
  const implicitSuccess = state === "succeeded" && !call.activity && result && result.metadata?.is_error === undefined
  if (call.activity?.truncated || (state !== "failed" && !implicitSuccess)) return row
  const tool = `memory.${match[1]}`
  if (call.metadata?.mcp_server !== undefined && call.metadata.mcp_server !== "crewship-memory") return row
  if (call.metadata?.mcp_tool !== undefined && call.metadata.mcp_tool !== tool) return row
  // Legacy grouping also pairs adjacent parts without IDs. Only attribute a
  // decision to an identified call, or to the activity carrying its own output.
  if (result && (!toolIdOf(call) || toolIdOf(call) !== toolIdOf(result))) return row
  const outcome = toolOutcomeOf(call, result)
  // The MCP envelope's own isError is explicit even when Codex drops
  // metadata.is_error and the body carries no code (a host 500).
  const failed: ActivityRow = { ...row, state: "failed" }
  const envelopeError = implicitSuccess && mcpEnvelopeIsError(outcome?.content)
  const body = singleToolErrorJSON(outcome)
  if (!body || (body.tool !== undefined && body.tool !== tool)) return envelopeError ? failed : row
  if (body.code !== undefined && body.error_code !== undefined && body.code !== body.error_code) return row
  const code = body.error_code ?? body.code
  if (body.rejected === true && body.kind === "cap" && code === undefined) {
    return { ...row, label: "This write exceeded the memory limit", state: "failed" }
  }
  if (code === "memory_mutation_unknown" && body.rejected === undefined && body.kind === undefined) {
    return { ...row, label: "This write is unconfirmed", state: "unknown" }
  }
  // Any other error code from the memory server (memory_conflict,
  // operation_conflict on a retry, …) is a failed write, never a limit.
  // Codex leaves metadata.is_error out, so without this it reads as success.
  if (implicitSuccess && ((typeof code === "string" && code !== "") || envelopeError)) return failed
  return row
}

function mcpEnvelopeIsError(content: unknown): boolean {
  if (typeof content !== "string") return false
  try {
    const parsed: unknown = JSON.parse(content)
    if (typeof parsed !== "object" || parsed === null) return false
    const envelope = parsed as Record<string, unknown>
    return envelope.isError === true || envelope.is_error === true
  } catch {
    return false
  }
}

function resultText(step: ToolNode): string | undefined {
  const r = step.result
  if (!r) return undefined
  const text = typeof r.content === "string" ? r.content.trim() : ""
  return text ? text.slice(0, 4000) : undefined
}

/** Every thinking pass and tool step of a turn, in order, as activity rows. */
export function activityRows(turn: Pick<ChatTurn, "parts" | "isStreaming">): ActivityRow[] {
  const streaming = !!turn.isStreaming
  const rows: ActivityRow[] = []
  for (const node of groupTurnParts(turn.parts)) {
    if (node.kind === "part") {
      const part = node.part
      if (part.type === "thinking") rows.push(thinkingRow(part))
      // A plan, a sub-agent or a question the grouping keeps apart is still a
      // step of this turn; its own card comes from the cards work (F6).
      else if (part.type === "tool_call" || part.type === "activity") {
        const state = toolState({ call: part }, streaming)
        rows.push({ id: part.id, kind: "tool", label: stepPhrase({ call: part }, state === "running" ? "doing" : "done"), state })
      }
      continue
    }
    const steps = flattenSteps(node.tools)
    const raw = steps.map((s) => toolState(s, streaming))
    const { states } = settleRetries(steps, raw)
    steps.forEach((step, i) => {
      const state = states[i]
      rows.push(memoryWriteRow(step, state) ?? {
        id: step.call.id,
        kind: "tool",
        label: stepPhrase(step, state === "running" ? "doing" : "done"),
        state,
        detail: resultText(step),
      })
    })
  }
  return rows
}

/**
 * How the server's own words begin for a start that can wait up to half an hour
 * (capacityHoldSink in internal/chatbridge/bridge.go; the test compares them).
 * Every other status is internal progress and stays hidden.
 */
export const WAIT_STATUSES = [
  "Waiting for host capacity",
  "Waiting for existing work before updating the environment.",
  "Preparing the updated environment.",
]

/** The one muted sentence under the sail while the agent works (V4). */
export function liveStatusLabel(turn: Pick<ChatTurn, "parts" | "isStreaming"> | undefined): string {
  if (!turn) return "Working on it…"
  const tools = groupTurnParts(turn.parts).flatMap((n) => (n.kind === "activity" ? n.tools : []))
  const steps = flattenSteps(tools)
  const states = steps.map((s) => toolState(s, true))
  const current = currentStepLabel(steps, states)
  if (current) return current
  const last = turn.parts[turn.parts.length - 1]
  if (last?.type === "thinking" && (last.isStreaming || safeThinking(last.thinking).state === "running")) return "Thinking…"
  if (last?.type === "status" && WAIT_STATUSES.some((wait) => last.content.startsWith(wait))) return last.content
  return "Working on it…"
}

/** The line under a finished answer while a command the agent left running still is. */
export const ANSWER_READY_LABEL = "The answer is ready. A command is still running in the background."

/**
 * The agent has reported its result and the answer is the last thing it wrote,
 * but the run has not ended. Normally the end follows within a moment, so the
 * working line says so only after a pause (v5-turn.tsx).
 */
export function answerReady(turn: Pick<ChatTurn, "parts" | "isStreaming">): boolean {
  if (!turn.isStreaming) return false
  const results = turn.parts.filter((part) => part.type === "result")
  if (!results.length || results.some((part) => part.metadata?.is_error === true)) return false
  const last = turn.parts.findLast((part) => part.type !== "result" && part.type !== "system_init" && part.type !== "status")
  return last?.type === "text" && !!last.content.trim()
}

/** Tokens the run has reported so far, when it reported any. */
function usageTokens(usage: unknown): number | undefined {
  if (!usage || typeof usage !== "object") return undefined
  const u = usage as Record<string, unknown>
  const num = (v: unknown) => (typeof v === "number" && Number.isFinite(v) && v > 0 ? v : 0)
  const total = num(u.total_tokens) || num(u.totalTokens)
  if (total) return total
  const n = ["input_tokens", "output_tokens", "inputTokens", "outputTokens"].reduce((sum, k) => sum + num(u[k]), 0)
  return n > 0 ? n : undefined
}

/**
 * Tokens the stream has reported so far, from the newest usage a part (or
 * the turn) carries: `metadata.usage`, or a runtime message's
 * `metadata.message.usage`. Undefined when nothing was reported, and the
 * working row then shows time only.
 */
export function reportedTokens(turn: Pick<ChatTurn, "parts"> & { metadata?: Record<string, unknown> }): number | undefined {
  for (let i = turn.parts.length - 1; i >= 0; i--) {
    const meta = turn.parts[i].metadata
    const message = meta?.message as Record<string, unknown> | undefined
    const n = usageTokens(meta?.usage) ?? usageTokens(message?.usage)
    if (n) return n
  }
  return usageTokens(turn.metadata?.usage)
}

function formatTokenCount(n: number): string {
  return n >= 1000 ? `${(n / 1000).toFixed(1)}k tokens` : `${n} tokens`
}

/** "8 s · 308 tokens": elapsed time and, when reported, tokens so far. */
export function liveMeta(elapsedMs: number, tokens?: number): string {
  return [formatElapsed(elapsedMs), tokens ? formatTokenCount(tokens) : ""].filter(Boolean).join(" · ")
}

function positiveCount(value: unknown): number {
  return typeof value === "number" && Number.isSafeInteger(value) && value > 0 ? value : 0
}

/**
 * End-of-turn line (V6, references 06 and 09): model · time · steps ·
 * retries · tokens · cost, each only when reported. Steps and model retries
 * come from the run result (`steps`, `retries`); none is shown as nothing.
 */
export function endOfTurnMeta(turn: Pick<ChatTurn, "parts">): string | null {
  const result = [...turn.parts].reverse().find((p) => p.type === "result")
  if (!result) return null
  const meta = result.metadata ?? {}
  const model = typeof meta.model === "string" && meta.model ? getModelLabel(meta.model) : ""
  const duration = typeof meta.duration_ms === "number" && meta.duration_ms > 0 ? formatElapsed(meta.duration_ms) : ""
  const tokens = reportedTokens({ parts: [result] })
  const cost = typeof meta.total_cost_usd === "number" && meta.total_cost_usd > 0 ? formatCost(meta.total_cost_usd, true) : ""
  const steps = positiveCount(meta.steps)
  const retries = positiveCount(meta.retries)
  const line = [
    model,
    duration,
    steps ? `${steps} ${steps === 1 ? "step" : "steps"}` : "",
    retries ? `${retries} ${retries === 1 ? "retry" : "retries"}` : "",
    tokens ? formatTokenCount(tokens) : "",
    cost,
  ].filter(Boolean).join(" · ")
  return line || null
}

/** Stopped by the person (V10): the backend's `Metadata.interrupted` (B2) or the run state. */
export function isStoppedTurn(turn: Pick<ChatTurn, "turnState" | "metadata" | "isStreaming">): boolean {
  if (turn.isStreaming) return false
  return turn.metadata?.interrupted === true || turn.turnState === "cancelled"
}

/** Interrupted by a restart or an outage (V11), not by Stop. */
export function isInterruptedTurn(turn: Pick<ChatTurn, "turnState" | "metadata" | "isStreaming">): boolean {
  if (turn.isStreaming) return false
  return turn.turnState === "interrupted" && turn.metadata?.interrupted !== true
}

/** A file the reply says it created ("File created: report.pdf"), as a relative path; never absolute or with "..". */
export function createdFilePath(turn: Pick<ChatTurn, "parts">): string | null {
  const part = turn.parts.find((p) => p.type === "text" && /file (created|written|saved)/i.test(p.content))
  const path = part?.content.match(/[`"]?([a-zA-Z0-9_\-/.]+\.[a-zA-Z0-9]+)[`"]?/)?.[1]
  return path && !path.includes("..") && !path.startsWith("/") ? path : null
}

/** The reply text a person reads, for Copy. */
export function replyText(turn: Pick<ChatTurn, "parts">): string {
  return joinReplyText(turn.parts)
}
