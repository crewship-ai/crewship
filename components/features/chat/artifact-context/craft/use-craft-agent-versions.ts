"use client"
// A craft_call step that saved a version tells the open native editor of that
// document (publishCraftAgentVersion → the editor host's CraftAgentEditorTarget),
// once per version: the chat card is one of the two sources, the document's
// event stream (agent_version) the other; the editor ignores what it already shows.
import { useEffect } from "react"
import type { TurnPart } from "@/hooks/use-chat"
import { craftAgentVersionOfToolResult, publishCraftAgentVersion } from "@/lib/mooring/craft-agent-tools"

const toolName = (p: TurnPart): string => p.activity?.name || (typeof p.metadata?.tool_name === "string" ? p.metadata.tool_name : "") || p.content || ""
const published = new Set<string>()

export function craftAgentVersionsOfTools(tools: readonly { call: TurnPart; result?: TurnPart }[]) {
  return tools.flatMap(({ call, result }) => {
    if (!/(^|__)craft_call$/.test(toolName(call))) return []
    const content = result ? result.content : call.activity?.output
    const event = content === undefined ? undefined : craftAgentVersionOfToolResult(content)
    return event ? [event] : []
  })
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
