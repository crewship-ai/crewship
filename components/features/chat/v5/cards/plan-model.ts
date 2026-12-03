import type { TurnPart } from "@/hooks/use-chat"
import { toolIdOf } from "@/lib/chat-activity"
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

const isCall = (part: TurnPart) => part.type === "tool_call" || part.type === "activity"

/** A task-list call of newer agent CLIs, which plan with TaskCreate/TaskUpdate
 *  instead of one TodoWrite snapshot. The plan is folded from every such call. */
function isTaskPlanCall(part: TurnPart): boolean {
  if (!isCall(part)) return false
  const name = toolNameOf(part)
  return isTool(name, "TaskCreate") || isTool(name, "TaskUpdate")
}

/** Is this part a plan update the card renders (a `TodoWrite` snapshot, a
 *  `TaskCreate`/`TaskUpdate` call, or a Codex `todo_list` item surfaced as a
 *  system/status part)? */
export function isPlanPart(part: TurnPart): boolean {
  if (part.metadata?.subtype === "todo_list") return true
  return isCall(part) && (isTool(toolNameOf(part), "TodoWrite") || isTaskPlanCall(part))
}

const CREATED = /Task #(\S+) created successfully/

/** What a call's result said: a separate tool_result part or the activity's output. */
function resultText(call: TurnPart, parts: readonly TurnPart[]): string {
  if (call.activity?.output) return call.activity.output
  const id = toolIdOf(call)
  if (!id) return ""
  const result = parts.find(p => p.type === "tool_result" && toolIdOf(p) === id)
  return result?.content ?? ""
}

/**
 * The task list as it stands after `upTo`, folded the way the agent CLI folds
 * it: a TaskCreate adds a pending task (its id is in the create result, else
 * the order of creation), a TaskUpdate changes a task's status or subject, and
 * status "deleted" removes it. Updates to a task this turn never created keep
 * only what they name.
 */
function taskPlanSteps(parts: readonly TurnPart[], upTo: TurnPart): PlanStep[] {
  const tasks = new Map<string, { text: string; status: string }>()
  let created = 0
  const end = parts.indexOf(upTo)
  const calls = end >= 0 ? parts.slice(0, end + 1) : [...parts, upTo]
  for (const part of calls) {
    if (!isTaskPlanCall(part)) continue
    const input = toolInputOf(part)
    if (isTool(toolNameOf(part), "TaskCreate")) {
      created++
      const subject = typeof input.subject === "string" ? clip(input.subject) : ""
      if (!subject) continue
      const id = CREATED.exec(resultText(part, parts))?.[1] ?? String(created)
      tasks.set(id, { text: subject, status: "pending" })
      continue
    }
    const id = typeof input.taskId === "string" ? input.taskId : typeof input.taskId === "number" ? String(input.taskId) : ""
    if (!id) continue
    if (input.status === "deleted") { tasks.delete(id); continue }
    const known = tasks.get(id)
    const subject = typeof input.subject === "string" ? clip(input.subject) : ""
    const text = subject || known?.text
    if (!text) continue
    tasks.set(id, { text, status: typeof input.status === "string" ? input.status : known?.status ?? "pending" })
  }
  return [...tasks.values()].slice(0, MAX_STEPS).map(({ text, status }) => ({
    text, state: status === "completed" ? "done" : status === "in_progress" ? "current" : "pending",
  }))
}

/**
 * The plan a part describes, or null when it carries no readable steps.
 *
 * `waitingForYou` marks the current step as waiting on the person: the run has
 * a pending question or approval, which only the caller knows. Codex reports
 * done/not-done only, so its current step is the first unfinished one while the
 * turn is still running and none once it has stopped.
 */
export function planFromPart(part: TurnPart, opts: { waitingForYou?: boolean; streaming?: boolean; turnParts?: readonly TurnPart[] } = {}): Plan | null {
  let steps: PlanStep[] = []
  if (isTaskPlanCall(part)) {
    steps = taskPlanSteps(opts.turnParts ?? [part], part)
  } else if (part.metadata?.subtype === "todo_list") {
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
