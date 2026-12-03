import type { ChatTurn, TurnPart } from "@/hooks/use-chat"
import { groupTurnParts, type ToolNode } from "../../turn-grouping"
import { artifactToolActivity } from "../../artifact-context/projects/tool-result"
import { isTool, toolInputOf, toolNameOf, toolOutcomeOf } from "../cards/tool-part"
import { draftingDocumentTitle } from "../cards/proposal-model"

/** The Docs drafting tools an admitted `doc_create` may go on with in the same run. */
const DOC_DRAFT_TOOLS = ["doc_draft_prepare", "doc_draft_apply", "doc_draft_propose", "doc_draft_checkpoint"] as const

/**
 * What the running agent is making right now (P6 "Drafting…"), read from the
 * current run's own tool calls as they stream in:
 *
 * - an `artifact_create` call without an outcome yet, named by its input
 *   (`name`, else `slug`);
 * - a `doc_create` call without an outcome yet, named by its `title`/`name`;
 * - a document `doc_create` made in this run that the agent goes on writing
 *   with the `doc_draft_*` tools: it stays a draft while the run goes on.
 *
 * Done or failed calls, other turns and a run that is not active give
 * nothing, so the panel never shows a stale draft.
 */
export function artifactDraftsOf(turns: readonly ChatTurn[], runActive: boolean): string[] {
  if (!runActive) return []
  const last = [...turns].reverse().find((turn) => turn.role === "assistant")
  // The draft belongs to the run going now: an older reply under a newer
  // message of the person's is not it.
  if (!last || turns[turns.length - 1] !== last) return []
  const titles: string[] = []
  const add = (title: string) => {
    const trimmed = title.trim()
    if (trimmed && !titles.includes(trimmed)) titles.push(trimmed)
  }
  // Documents this run created, for the doc_draft_* calls that follow (one run drafts one new Document).
  let createdDoc = ""
  const visit = (tool: ToolNode) => {
    const call = tool.call
    const name = toolNameOf(call)
    if (isTool(name, "doc_create")) {
      const title = draftingDocumentTitle(call)
      const done = toolOutcomeOf(call, tool.result)
      if (!done) add(title)
      else if (!done.isError && title) createdDoc = title
    } else if (DOC_DRAFT_TOOLS.some((base) => isTool(name, base))) {
      if (createdDoc) add(createdDoc)
    } else {
      const activity = artifactToolActivity({ toolName: name, input: toolInputOf(call) }, outcome(call, tool.result))
      if (activity?.tool === "create" && activity.state === "running") add(activity.name ?? activity.slug ?? "")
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
