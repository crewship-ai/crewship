import type { TurnPart } from "@/hooks/use-chat"
import { isTool, toolInputOf, toolNameOf } from "./tool-part"

/** One step of the agent's plan as the card shows it. */
export type PlanStepState = "done" | "current" | "waiting" | "pending"
export interface PlanStep { text: string; state: PlanStepState }
export interface Plan { steps: PlanStep[]; done: number; total: number; complete: boolean }

const MAX_STEPS = 30
const MAX_TEXT = 240

function clip(text: string): string {
  const trimmed = text.trim().replace(/\s+/g, " ")
  return trimmed.length > MAX_TEXT ? `${trimmed.slice(0, MAX_TEXT - 1)}…` : trimmed
}

/** Is this part a plan update the card renders (Claude Code `TodoWrite`, or a
 *  Codex `todo_list` item surfaced as a system/status part)? */
export function isPlanPart(part: TurnPart): boolean {
  if (part.metadata?.subtype === "todo_list") return true
  return (part.type === "tool_call" || part.type === "activity") && isTool(toolNameOf(part), "TodoWrite")
}

/**
 * The plan a part describes, or null when it carries no readable steps.
 *
 * `waitingForYou` marks the current step as waiting on the person: the run has
 * a pending question or approval, which only the caller knows. Codex reports
 * done/not-done only, so its current step is the first unfinished one while the
 * turn is still running and none once it has stopped.
 */
export function planFromPart(part: TurnPart, opts: { waitingForYou?: boolean; streaming?: boolean } = {}): Plan | null {
  let steps: PlanStep[] = []
  if (part.metadata?.subtype === "todo_list") {
    const items = Array.isArray(part.metadata.items) ? part.metadata.items : []
    let current = false
    for (const item of items.slice(0, MAX_STEPS)) {
      if (!item || typeof item !== "object") continue
      const text = typeof (item as { text?: unknown }).text === "string" ? clip((item as { text: string }).text) : ""
      if (!text) continue
      const completed = (item as { completed?: unknown }).completed === true
      let state: PlanStepState = completed ? "done" : "pending"
      if (!completed && !current && opts.streaming) { state = "current"; current = true }
      steps.push({ text, state })
    }
  } else {
    const todos = toolInputOf(part).todos
    if (!Array.isArray(todos)) return null
    for (const todo of todos.slice(0, MAX_STEPS)) {
      if (!todo || typeof todo !== "object") continue
      const t = todo as { content?: unknown; activeForm?: unknown; status?: unknown }
      const text = typeof t.content === "string" ? clip(t.content) : ""
      if (!text) continue
      const state: PlanStepState = t.status === "completed" ? "done" : t.status === "in_progress" ? "current" : "pending"
      steps.push({ text, state })
    }
  }
  if (steps.length === 0) return null
  if (opts.waitingForYou) {
    const at = steps.findIndex(step => step.state === "current")
    const index = at >= 0 ? at : steps.findIndex(step => step.state === "pending")
    if (index >= 0) steps = steps.map((step, i) => i === index ? { ...step, state: "waiting" } : step)
  }
  const done = steps.filter(step => step.state === "done").length
  return { steps, done, total: steps.length, complete: done === steps.length }
}

/** Only the newest plan in a turn is live; earlier snapshots are superseded. */
export function latestPlanPartId(parts: readonly TurnPart[]): string | undefined {
  for (let i = parts.length - 1; i >= 0; i--) if (isPlanPart(parts[i])) return parts[i].id
  return undefined
}
