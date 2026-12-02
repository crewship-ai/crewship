import type { ChatTurn, TurnPart } from "@/hooks/use-chat"
import { groupTurnParts, type ToolNode } from "../../turn-grouping"
import { artifactToolActivity } from "../../artifact-context/projects/tool-result"
import { toolInputOf, toolNameOf, toolOutcomeOf } from "../cards/tool-part"

/**
 * What the running agent is making right now (P6 "Drafting…"): the artifacts
 * its current run is creating, read from that run's own tool calls. An
 * `artifact_create` call that has no outcome yet is a draft, named by its
 * input (`name`, else `slug`). Done or failed calls, other turns and a run
 * that is not active give nothing, so the panel never shows a stale draft.
 */
export function artifactDraftsOf(turns: readonly ChatTurn[], runActive: boolean): string[] {
  if (!runActive) return []
  const last = [...turns].reverse().find((turn) => turn.role === "assistant")
  // The draft belongs to the run going now: an older reply under a newer
  // message of the person's is not it.
  if (!last || turns[turns.length - 1] !== last) return []
  const titles: string[] = []
  const visit = (tool: ToolNode) => {
    const call = tool.call
    const activity = artifactToolActivity({ toolName: toolNameOf(call), input: toolInputOf(call) }, outcome(call, tool.result))
    if (activity?.tool === "create" && activity.state === "running") {
      const title = (activity.name ?? activity.slug ?? "").trim()
      if (title && !titles.includes(title)) titles.push(title)
    }
    tool.children?.forEach(visit)
  }
  for (const node of groupTurnParts(last.parts)) {
    if (node.kind === "activity") node.tools.forEach(visit)
    else if (node.kind === "part" && (node.part.type === "tool_call" || node.part.type === "activity")) visit({ call: node.part })
  }
  return titles
}

function outcome(call: TurnPart, result?: TurnPart) {
  const value = toolOutcomeOf(call, result)
  return value ? { content: value.content, isError: value.isError } : null
}
