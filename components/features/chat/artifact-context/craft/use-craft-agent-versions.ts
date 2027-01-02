"use client"
// A craft_call step that saved a version tells the open native editor of that
// document (publishCraftAgentVersion → the editor host's CraftAgentEditorTarget),
// once per version: the chat card is one of the two sources, the document's
// event stream (agent_version) the other; the editor ignores what it already shows.
import { useEffect, useMemo, useRef } from "react"
import { useSheetPanel } from "../sheet/sheet-panel-context"
import type { TurnPart } from "@/hooks/use-chat"
import { craftAgentSavedOf, publishCraftAgentVersion } from "@/lib/mooring/craft-agent-tools"
import { craftPlaceParams } from "@/lib/craft-agent-place"
import { noteCraftAgentBetween, noteCraftAgentCall } from "@/lib/craft-agent-activity"
import { isTool, toolInputOf, toolOutcomeOf } from "../../v5/cards/tool-part"

const toolName = (p: TurnPart): string => p.activity?.name || (typeof p.metadata?.tool_name === "string" ? p.metadata.tool_name : "") || p.content || ""
const published = new Set<string>()

/** What a finished craft_call saved; undefined while it runs, and when the runtime or the result says it failed. */
function savedBy(call: TurnPart, result?: TurnPart) {
  const outcome = isTool(toolName(call), "craft_call") && call.activity?.state !== "failed" ? toolOutcomeOf(call, result) : null
  return outcome && !outcome.isError ? craftAgentSavedOf(outcome.content) : undefined
}

export function craftAgentVersionsOfTools(tools: readonly { call: TurnPart; result?: TurnPart }[]) {
  return tools.flatMap(({ call, result }) => {
    const event = savedBy(call, result)?.event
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

/** Each active call belongs to its own document, even within a single turn. */
export function useRunningCraftCall(tools: readonly { call: TurnPart; result?: TurnPart }[], live: boolean, agentName?: string, workspaceId?: string) {
  const steps = useMemo(() => live ? tools.flatMap(({ call, result }) => {
    if (!isTool(toolName(call), "craft_call") || toolOutcomeOf(call, result) || (call.activity && call.activity.state !== "running")) return []
    const { doc, tool, params, copy_as } = toolInputOf(call)
    if (typeof doc !== "string" || !doc || typeof tool !== "string" || copy_as) return []
    return [{ id: call.id, doc, tool, params: craftPlaceParams(params) }]
  }) : [], [live, tools])
  // Keep the insertion order of calls which are still running. In particular,
  // finishing a step in another document must not promote this turn's older call.
  const active = useRef(new Map<string, () => void>())
  useEffect(() => {
    const calls = active.current
    return () => { calls.forEach(end => end()); calls.clear() }
  }, [])
  useEffect(() => {
    const calls = active.current
    const next = new Map(steps.map(step => [JSON.stringify([workspaceId, agentName, step]), step]))
    for (const [key, end] of calls) {
      if (!next.has(key)) { end(); calls.delete(key) }
    }
    for (const [key, step] of next) {
      if (!calls.has(key)) calls.set(key, noteCraftAgentCall(step.doc, step.id, { tool: step.tool, params: step.params, agentName }, workspaceId))
    }
  }, [steps, agentName, workspaceId])
  const pair = live && !steps.length ? tools.findLast(({ call }) => call.type === "tool_call") : undefined
  const saved = pair && savedBy(pair.call, pair.result), event = saved?.event
  const at = saved ? toolInputOf(pair.call) : undefined
  // The version saved is of the document the call named, or nothing is said about either.
  const doc = at && typeof at.doc === "string" && typeof at.tool === "string" && !at.copy_as && (!event || event.pageId === at.doc) ? at.doc : undefined
  useEffect(() => {
    if (doc) return noteCraftAgentBetween(doc, agentName, workspaceId, { tool: at!.tool as string, saved: event })
  }, [doc, saved && pair.call.id, event?.version, agentName, workspaceId]) // eslint-disable-line react-hooks/exhaustive-deps -- once per finished step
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
