import type { TurnPart } from "@/hooks/use-chat"
import { describeCron } from "@/lib/cron-describe"
import { isTool, toolInputOf, toolNameOf, toolOutcomeOf, toolResultJSON, type ToolOutcome } from "./tool-part"
import { skillBodyOf } from "@/components/features/skills/skill-draft-handoff"

/**
 * K4/K5/K6 view models read from the agent's own tool calls.
 *
 * Every identity a card acts on (the staged skill's file, the draft's slug and
 * editor link) comes from the SERVER's tool result, never from the model's
 * input. Input is only used for display text that the result does not carry
 * (the skill's steps, the routine's schedule), and a card without a server
 * result offers no action.
 */

const str = (value: unknown): string => typeof value === "string" ? value : ""

/** An absolute filesystem path of three or more segments, as raw OS errors
 *  carry them. A two-segment route such as /skills/author is not one. */
const HOST_PATH = /(?:^|[\s:"'(=])\/[\w.-]+\/[\w.-]+\/[^\s]*/

/** The reason a tool result gives for a failure: its `error` or `message`,
 *  or a short plain-text result. Empty when it says nothing usable, and
 *  when it would show a server path: such a reason is a raw storage error
 *  meant for the server log, so the card falls back to its own title. */
export function failureReason(outcome: ToolOutcome, body: Record<string, unknown> | undefined): string | undefined {
  const said = str(body?.error) || str(body?.message) || (body ? "" : outcome?.content.trim() ?? "")
  const line = said.split("\n")[0].trim()
  return line && line.length <= 200 && !HOST_PATH.test(line) ? line : undefined
}

/**
 * One cause, one message (PRD ch. 7): an agent that retries a failed skill or
 * routine draft in the same turn gets one card. Returns the ids of the failed
 * attempts that render as an ordinary activity row instead: every failed
 * attempt when another attempt of the same kind was saved or is still running,
 * otherwise every failed attempt but the last.
 */
export function foldedProposalAttempts(attempts: ReadonlyArray<{ call: TurnPart; result?: TurnPart }>, streaming = false): Set<string> {
  const folded = new Set<string>()
  const kinds: Array<(a: { call: TurnPart; result?: TurnPart }) => { state: string } | null> = [
    a => skillProposalFromPart(a.call, a.result, streaming),
    a => routineProposalFromPart(a.call, a.result, streaming),
  ]
  for (const proposalOf of kinds) {
    const states = attempts.map(a => ({ id: a.call.id, state: proposalOf(a)?.state }))
    const failed = states.filter(s => s.state === "failed")
    if (failed.length === 0) continue
    const recovered = states.some(s => s.state === "proposed" || s.state === "drafting")
    for (const attempt of recovered ? failed : failed.slice(0, -1)) folded.add(attempt.id)
  }
  return folded
}

// ── K4 skill proposal ─────────────────────────────────────────────────────

export interface SkillProposal {
  state: "drafting" | "proposed" | "failed"
  name: string
  description: string
  steps: string[]
  /** Staging file the approve/reject routes take. Only from the server. */
  fileName?: string
  slug?: string
  /** The SKILL.md body without front matter, for "Edit first" (K4). */
  body?: string
  /** Why a failed proposal was not saved, when the tool result says. */
  reason?: string
}

/** The agent proposes a skill by POSTing a SKILL.md to the sidecar's
 *  /skills/author (internal/orchestrator/exec.go documents the call). */
export function isSkillAuthorPart(part: TurnPart): boolean {
  if (part.type !== "tool_call" && part.type !== "activity") return false
  const name = toolNameOf(part)
  if (!isTool(name, "Bash") && !/shell|exec_command|bash/i.test(name)) return false
  const command = str(toolInputOf(part).command)
  return /localhost:9119\/skills\/author\b/.test(command)
}

function skillDocument(command: string): string {
  // The body is JSON {"content": "<SKILL.md>"}; find the first JSON object.
  const start = command.indexOf("{\"content\"")
  if (start >= 0) {
    for (let end = command.lastIndexOf("}"); end > start; end = command.lastIndexOf("}", end - 1)) {
      try {
        const body = JSON.parse(command.slice(start, end + 1)) as { content?: unknown }
        if (typeof body.content === "string") return body.content
      } catch { /* keep shrinking */ }
    }
  }
  return ""
}

export function parseSkillDocument(markdown: string): { name: string; description: string; steps: string[] } {
  let name = "", description = "", body = markdown
  const front = /^---\s*\n([\s\S]*?)\n---\s*\n?/.exec(markdown)
  if (front) {
    body = markdown.slice(front[0].length)
    for (const line of front[1].split("\n")) {
      const m = /^(name|description)\s*:\s*(.+)$/.exec(line.trim())
      if (m?.[1] === "name") name = m[2].replace(/^["']|["']$/g, "").trim()
      if (m?.[1] === "description") description = m[2].replace(/^["']|["']$/g, "").trim()
    }
  }
  if (!name) name = /^#\s+(.+)$/m.exec(body)?.[1]?.trim() ?? ""
  const steps: string[] = []
  for (const line of body.split("\n")) {
    const m = /^\s*(?:\d+[.)]|[-*])\s+(.+)$/.exec(line)
    if (m && steps.length < 6) steps.push(m[1].trim().replace(/\*\*/g, ""))
  }
  return { name, description, steps }
}

const humanizeSlug = (slug: string) => slug.replace(/[-_]+/g, " ").replace(/^\w/, c => c.toUpperCase())

export function skillProposalFromPart(call: TurnPart, result?: TurnPart, streaming = false): SkillProposal | null {
  if (!isSkillAuthorPart(call)) return null
  const document = skillDocument(str(toolInputOf(call).command))
  const parsed = parseSkillDocument(document)
  const outcome = toolOutcomeOf(call, result)
  if (!outcome) return streaming ? { state: "drafting", ...parsed } : null
  const body = toolResultJSON(outcome)
  const fileName = str(body?.file_name)
  if (outcome.isError || !fileName || body?.pending_review !== true) return { state: "failed", ...parsed, reason: failureReason(outcome, body) }
  const slug = str(body?.slug)
  return { state: "proposed", ...parsed, name: parsed.name || humanizeSlug(slug), fileName, slug, body: skillBodyOf(document) || undefined }
}

// ── K5 routine proposal ───────────────────────────────────────────────────

export interface RoutineProposal {
  state: "drafting" | "proposed" | "failed"
  name: string
  slug: string
  /** "Every Monday at 08:00", "Runs when you start it", or empty when unknown. */
  when: string
  /** Server editor link from the draft save; the only place a draft is published. */
  editorUrl?: string
  /** Why a failed draft was not saved, when the tool result says. */
  reason?: string
}

export function isRoutineDraftPart(part: TurnPart): boolean {
  return (part.type === "tool_call" || part.type === "activity") && isTool(toolNameOf(part), "save_routine_draft")
}

function scheduleText(document: Record<string, unknown>): string {
  const trigger = document.trigger
  if (!trigger || typeof trigger !== "object") return ""
  const t = trigger as Record<string, unknown>
  if (t.kind === "manual") return "Runs when you start it"
  const cron = str(t.cron) || str(t.schedule) || str(t.expression)
  return cron ? describeCron(cron) : ""
}

export function routineProposalFromPart(call: TurnPart, result?: TurnPart, streaming = false): RoutineProposal | null {
  if (!isRoutineDraftPart(call)) return null
  const input = toolInputOf(call)
  const draft = input.draft && typeof input.draft === "object" ? input.draft as Record<string, unknown> : {}
  const document = draft.document && typeof draft.document === "object" ? draft.document as Record<string, unknown> : {}
  const slug = str(input.slug) || str(draft.slug)
  const base = { name: str(document.name) || humanizeSlug(slug), slug, when: scheduleText(document) }
  const outcome = toolOutcomeOf(call, result)
  if (!outcome) return streaming ? { state: "drafting", ...base } : null
  const body = toolResultJSON(outcome)
  const editorUrl = str(body?.editor_url)
  // Only a same-origin path is followed; the server always returns one.
  if (outcome.isError || !editorUrl.startsWith("/routines?")) return { state: "failed", ...base, reason: failureReason(outcome, body) }
  return { state: "proposed", ...base, editorUrl }
}

// ── K6 document drafting ──────────────────────────────────────────────────

/** A document the agent is creating right now. The finished card comes from
 *  the server's saved-documents list, never from this call's output. */
export function isDocumentCreatePart(part: TurnPart): boolean {
  return (part.type === "tool_call" || part.type === "activity") && isTool(toolNameOf(part), "doc_create")
}

export function draftingDocumentTitle(part: TurnPart): string {
  const input = toolInputOf(part)
  return (str(input.title) || str(input.name)).slice(0, 120)
}
