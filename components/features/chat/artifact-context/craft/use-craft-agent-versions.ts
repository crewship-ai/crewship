"use client"
// A craft_call step that saved a version tells the open native editor of that
// document (publishCraftAgentVersion → the editor host's CraftAgentEditorTarget),
// once per version: the chat card is one of the two sources, the document's
// event stream (agent_version) the other; the editor ignores what it already shows.
import { useEffect } from "react"
import { useSheetPanel } from "../sheet/sheet-panel-context"
import type { TurnPart } from "@/hooks/use-chat"
import { craftAgentVersionOfToolResult, publishCraftAgentVersion } from "@/lib/mooring/craft-agent-tools"
import { noteCraftAgentBetween, noteCraftAgentCall } from "@/lib/craft-agent-activity"
import { isTool, toolInputOf, toolOutcomeOf, toolResultJSON } from "../../v5/cards/tool-part"

const toolName = (p: TurnPart): string => p.activity?.name || (typeof p.metadata?.tool_name === "string" ? p.metadata.tool_name : "") || p.content || ""
const published = new Set<string>()

export function craftAgentVersionsOfTools(tools: readonly { call: TurnPart; result?: TurnPart }[]) {
  return tools.flatMap(({ call, result }) => {
    if (!isTool(toolName(call), "craft_call")) return []
    const content = result ? result.content : call.activity?.output
    const event = content === undefined ? undefined : craftAgentVersionOfToolResult(content)
    return event ? [event] : []
  })
}

/** A document the agent changed in the live turn opens beside the chat, once per conversation. */
export function useOpenChangedDocument(tools: readonly { call: TurnPart; result?: TurnPart }[], live: boolean) {
  const panel = useSheetPanel()
  const last = live ? craftAgentVersionsOfTools(tools).at(-1) : undefined
  useEffect(() => {
    if (!last || !panel) return
    if (last.app === "gridcraft") panel.noteChanged(last.pageId)
    else panel.noteDocument?.(last.pageId)
  }, [last?.pageId, last?.version, panel?.noteChanged, panel?.noteDocument]) // eslint-disable-line react-hooks/exhaustive-deps -- once per saved change
}

/** The craft_call that runs now is said in the open editor of the document it names. */
export function useRunningCraftCall(tools: readonly { call: TurnPart; result?: TurnPart }[], live: boolean, agentName?: string) {
  const call = live ? tools.findLast(({ call, result }) => isTool(toolName(call), "craft_call") && !toolOutcomeOf(call, result)
    && (!call.activity || call.activity.state === "running"))?.call : undefined
  const input = call && toolInputOf(call)
  // Without doc the call names no document here; copy_as leaves this one as it is.
  const step = input && typeof input.doc === "string" && typeof input.tool === "string" && !input.copy_as
    ? { doc: input.doc, tool: input.tool, params: input.params && typeof input.params === "object" ? input.params as Record<string, unknown> : {} } : undefined
  const key = step && JSON.stringify([call!.id, step.doc, step.tool, step.params.page, step.params.slide, step.params.paragraph, step.params.after, agentName])
  useEffect(() => {
    if (step && call) return noteCraftAgentCall(step.doc, call.id, { tool: step.tool, params: step.params, agentName })
  }, [key]) // eslint-disable-line react-hooks/exhaustive-deps -- once per running call
  // A step just ended and the turn goes on: the agent is still at the document of its last step.
  const pair = live && !call ? tools.findLast(({ call }) => call.type === "tool_call") : undefined
  const outcome = pair && toolOutcomeOf(pair.call, pair.result)
  const last = outcome && !outcome.isError && toolResultJSON(outcome)?.status === "saved" ? pair?.call : undefined
  const at = last && isTool(toolName(last), "craft_call") ? toolInputOf(last) : undefined
  const doc = at && typeof at.doc === "string" && typeof at.tool === "string" && !at.copy_as ? at.doc : undefined
  useEffect(() => {
    if (doc) return noteCraftAgentBetween(doc, agentName)
  }, [doc, last?.id, agentName])
}

export function useCraftAgentVersions(tools: readonly { call: TurnPart; result?: TurnPart }[]) {
  const events = craftAgentVersionsOfTools(tools)
  const key = events.map(e => `${e.pageId}:${e.version}`).join(",")
  useEffect(() => {
    for (const event of events) {
      const id = `${event.pageId}:${event.version}`
      if (published.has(id)) continue
      published.add(id)
      publishCraftAgentVersion(event)
    }
  }, [key]) // eslint-disable-line react-hooks/exhaustive-deps -- once per set of saved versions
}
