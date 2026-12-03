import type { TurnPart } from "@/hooks/use-chat"
import type { MemoryDestination } from "@/lib/chat-v5-api"
import { looksLikeSecret } from "@/lib/memory-credential"
import { isTool, toolInputOf, toolNameOf, toolOutcomeOf, toolResultJSON } from "./tool-part"

/**
 * "Remember from this chat": the card renders from the agent's one
 * `propose_memory` call (internal/sidecar/propose_memory_mcp.go). The tool's
 * result is the normalised suggestion with its proposal id, which is the
 * save's idempotency key. Nothing here writes memory.
 */

export const PROPOSE_MEMORY_TOOL = "propose_memory"

export interface MemoryProposalItem {
  text: string
  destination: MemoryDestination
  /** Looks like a password or key: shown locked and masked, never saved. */
  secret: boolean
}

export interface MemoryProposal {
  /** `proposal`: lines to review; `empty`: nothing new to remember. */
  state: "proposal" | "empty"
  proposalId: string
  items: MemoryProposalItem[]
}

const DESTINATIONS: readonly MemoryDestination[] = ["agent", "you", "crew"]

export function isMemoryDestination(value: unknown): value is MemoryDestination {
  return typeof value === "string" && (DESTINATIONS as readonly string[]).includes(value)
}

export function isProposeMemoryPart(part: TurnPart): boolean {
  return (part.type === "tool_call" || part.type === "activity") && isTool(toolNameOf(part), PROPOSE_MEMORY_TOOL)
}

function itemsFrom(raw: unknown): MemoryProposalItem[] {
  if (!Array.isArray(raw)) return []
  const out: MemoryProposalItem[] = []
  for (const value of raw) {
    if (!value || typeof value !== "object") continue
    const item = value as { text?: unknown; destination?: unknown; secret?: unknown }
    const text = typeof item.text === "string" ? item.text.replace(/\s+/g, " ").trim() : ""
    if (!text) continue
    const destination = isMemoryDestination(item.destination) ? item.destination : "agent"
    out.push({ text, destination, secret: item.secret === true || looksLikeSecret(text) })
  }
  return out
}

/** A stable id for a call that finished without a readable result (an old run): the save stays one save. */
function fallbackProposalId(part: TurnPart): string {
  let hash = 0
  for (const ch of part.id) hash = (hash * 31 + ch.charCodeAt(0)) | 0
  return `mp_call_${(hash >>> 0).toString(16)}_${part.id.slice(-24).replace(/[^A-Za-z0-9_-]/g, "")}`.slice(0, 64)
}

/**
 * The card's content, or null while the call runs, or when it failed (the
 * agent sees the error and calls again; a failed call stays an activity row).
 */
export function memoryProposalFromPart(part: TurnPart, result: TurnPart | undefined, streaming: boolean): MemoryProposal | null {
  const outcome = toolOutcomeOf(part, result)
  if (outcome?.isError) return null
  const json = toolResultJSON(outcome)
  if (json) {
    const items = itemsFrom(json.items)
    const proposalId = typeof json.proposal_id === "string" && json.proposal_id ? json.proposal_id.slice(0, 64) : fallbackProposalId(part)
    return { state: json.status === "nothing" || items.length === 0 ? "empty" : "proposal", proposalId, items }
  }
  // Still running, or an answer the stream has not delivered yet.
  if (streaming) return null
  const items = itemsFrom(toolInputOf(part).items)
  return { state: items.length ? "proposal" : "empty", proposalId: fallbackProposalId(part), items }
}

/** The id of the newest propose_memory call in the thread: older cards show as replaced. */
export function latestMemoryProposalPartId(turns: readonly { parts: readonly TurnPart[] }[]): string | undefined {
  for (let t = turns.length - 1; t >= 0; t--) {
    const parts = turns[t].parts
    for (let p = parts.length - 1; p >= 0; p--) if (isProposeMemoryPart(parts[p])) return parts[p].id
  }
  return undefined
}

export function plural(n: number, word: string): string {
  return `${n} ${word}${n === 1 ? "" : "s"}`
}

/** "1 about Scout, 1 about you, 1 for the crew". */
export function savedBreakdown(counts: Partial<Record<MemoryDestination, number>>, agentName: string): string {
  return ([["agent", `about ${agentName}`], ["you", "about you"], ["crew", "for the crew"]] as const)
    .map(([d, label]) => (counts[d] ? `${counts[d]} ${label}` : ""))
    .filter(Boolean)
    .join(", ")
}
