"use client"
import type { TurnPart } from "@/hooks/use-chat"
import { sha256Hex } from "@/lib/slides/sha256"
import { toolIdOf } from "@/lib/chat-activity"
import type { RenderNode, ToolNode } from "../../turn-grouping"
import { ArtifactChatCard } from "./artifact-chat-card"
import { ArtifactStepCard } from "./artifact-step-card"
import { artifactToolActivity, isArtifactToolName } from "./tool-result"
import { SheetChatCard } from "../sheet/sheet-chat-card"
import { gridCraftWriteActivity, isGridCraftWriteToolName, isSheetApplyToolName, sheetApplyActivity } from "../sheet/sheet-tool-result"

const toolNameOf = (p: TurnPart): string =>
  p.activity?.name || (typeof p.metadata?.tool_name === "string" ? p.metadata.tool_name : "") || p.content

function resultOf(call: TurnPart, result?: TurnPart): { content: string; isError?: boolean } | null {
  if (result) return { content: result.content ?? "", isError: result.metadata?.is_error === true }
  // Typed activity parts carry their own outcome instead of a separate result part.
  const a = call.activity
  if (a && (a.state === "succeeded" || a.state === "failed") && a.output !== undefined) return { content: a.output, isError: a.state === "failed" }
  return null
}

export function sheetActivityOfTool({ call, result }: ToolNode) {
  const name = toolNameOf(call)
  if (isSheetApplyToolName(name)) return sheetApplyActivity(resultOf(call, result), call.activity?.parameters ?? call.metadata?.input)
  return isGridCraftWriteToolName(name) ? gridCraftWriteActivity(resultOf(call, result)) : null
}

export function sheetRequestKey(call: TurnPart) {
  if (!isSheetApplyToolName(toolNameOf(call))) return undefined
  let input: unknown = call.activity?.parameters ?? call.metadata?.input
  if (typeof input === "string") {
    try { input = JSON.parse(input) } catch { return undefined }
  }
  if (!input || typeof input !== "object" || !("request_id" in input) || typeof input.request_id !== "string" ||
    !/^[a-zA-Z0-9_.:-]{1,128}$/.test(input.request_id)) return undefined
  return sha256Hex(new TextEncoder().encode(input.request_id))
}

interface ArtifactToolCardProps {
  call: TurnPart
  result?: TurnPart
  /** A call with no result on a turn that stopped streaming is not running any more; show no stale spinner. */
  turnStreaming?: boolean
}

/** The agent's artifact step on top, the project card below once the slug is known. */
export function ArtifactToolCard({ call, result, turnStreaming = true }: ArtifactToolCardProps) {
  const sheet = sheetActivityOfTool({ call, result })
  if (sheet) {
    return <div className="flex flex-col gap-2" data-testid="artifact-tool-card">
      <SheetChatCard activity={sheet} turnStreaming={turnStreaming} />
    </div>
  }
  const input = call.activity ? call.activity.parameters : call.metadata?.input
  const activity = artifactToolActivity({ toolName: toolNameOf(call), input }, resultOf(call, result))
  if (!activity) return null
  const running = activity.state === "running"
  const source = toolIdOf(call) ?? call.id
  // A create that did not report a version never made a project; a card would only fetch a missing one.
  const projectExists = activity.tool !== "create" || activity.state === "done"
  // While the agent works only the progress card shows; the project card joins once the step settled.
  // A call left without a result on a finished turn shows no stale progress, just the project if known.
  return <div className="flex flex-col gap-2" data-testid="artifact-tool-card">
    {(!running || turnStreaming) && <ArtifactStepCard activity={activity} startedAt={running ? call.timestamp : undefined} source={source} />}
    {activity.slug && projectExists && (!running || !turnStreaming) && <ArtifactChatCard slug={activity.slug} fallbackName={activity.name} activity={activity} source={source} live={turnStreaming} />}
  </div>
}

export type ArtifactRenderNode = RenderNode | { kind: "artifact"; tool: ToolNode }

/** Which cards this chat shows; a kind that is off stays an ordinary step. */
export interface ArtifactCardKinds { projects: boolean; sheets: boolean }

const isArtifactCall = (t: ToolNode, kinds: ArtifactCardKinds) => t.call.type !== "tool_result"
  && ((kinds.projects && isArtifactToolName(toolNameOf(t.call))) || (kinds.sheets && sheetActivityOfTool(t) !== null))

/** Prefer a committed change over a no-op, then the latest version of the Sheet. */
function sheetCardChoice(tool: ToolNode) {
  const activity = sheetActivityOfTool(tool)
  if (activity?.state !== "done") return undefined
  const key = activity.pageId ?? activity.slug
  if (!key) return undefined
  const saved = activity.saved
  const version = saved ? BigInt(saved.version) : 0n
  const committed = Boolean(saved && (saved.baseVersion
    ? version > BigInt(saved.baseVersion)
    : activity.summary?.cellsChanged !== 0))
  return { key, tool, version, committed }
}

/**
 * Lifts artifact tool calls out of activity groups so the card is never hidden
 * inside a collapsed "Worked · N steps" disclosure. The surrounding run is split
 * at the card, which keeps the on-wire order. A result that the grouping could
 * not pair (orphan) but whose id belongs to a lifted call is dropped: the card
 * already shows it. Nested (subagent) steps stay with their parent.
 */
export function liftArtifactToolNodes(nodes: RenderNode[], kinds: ArtifactCardKinds = { projects: true, sheets: true }): ArtifactRenderNode[] {
  if (!kinds.projects && !kinds.sheets) return nodes
  const lifted = new Set<string>()
  const sheetKeys = new Map<ToolNode, string>()
  const sheetCards = new Map<string, NonNullable<ReturnType<typeof sheetCardChoice>>>()
  for (const node of nodes) {
    if (node.kind !== "activity") continue
    for (const t of node.tools) {
      if (!isArtifactCall(t, kinds)) continue
      const id = toolIdOf(t.call)
      if (id) lifted.add(id)
      if (!kinds.sheets) continue
      const choice = sheetCardChoice(t)
      if (!choice) continue
      sheetKeys.set(t, choice.key)
      const previous = sheetCards.get(choice.key)
      if (!previous || (choice.committed === previous.committed ? choice.version > previous.version : choice.committed)) {
        sheetCards.set(choice.key, choice)
      }
    }
  }
  const out: ArtifactRenderNode[] = []
  for (const node of nodes) {
    if (node.kind !== "activity") { out.push(node); continue }
    let run: ToolNode[] = []
    const flush = () => { if (run.length) out.push({ kind: "activity", tools: run }); run = [] }
    for (const t of node.tools) {
      if (isArtifactCall(t, kinds)) {
        const key = sheetKeys.get(t)
        if (key !== undefined && sheetCards.get(key)?.tool !== t) continue
        flush(); out.push({ kind: "artifact", tool: t }); continue
      }
      const id = t.call.type === "tool_result" ? toolIdOf(t.call) : undefined
      if (id && lifted.has(id)) continue
      run.push(t)
    }
    flush()
  }
  return out
}
