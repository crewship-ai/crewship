import { renderHook } from "@testing-library/react"
import { expect, it, vi } from "vitest"
import type { TurnPart } from "@/hooks/use-chat"
import { subscribeAgentVersions } from "@/lib/mooring/native-agent-version"
import { craftAgentVersionsOfTools, useCraftAgentVersions } from "../use-craft-agent-versions"

const editor = { type: "craft.agent_version", app: "wordcraft", page_id: "pg1", version: "3", base_version: "2", mode: "lease_handoff", tool: "rewrite_paragraph", changes: [], agent_id: "riley", run_id: "run" }
const call = (name: string) => ({ kind: "tool", content: name, activity: { name } }) as unknown as TurnPart
const result = (body: unknown) => ({ kind: "tool_result", content: JSON.stringify({ content: [{ type: "text", text: JSON.stringify(body) }] }) }) as unknown as TurnPart

it("a saved craft_call result reaches the open editor once, with the tool's event", () => {
  const seen = vi.fn()
  const off = subscribeAgentVersions("pg1", seen)
  const tools = [{ call: call("mcp__crewship__craft_call"), result: result({ status: "saved", editor }) }, { call: call("Bash"), result: result({ status: "saved", editor }) }]
  const { rerender } = renderHook(({ t }) => useCraftAgentVersions(t), { initialProps: { t: tools } })
  rerender({ t: [...tools] })
  off()
  expect(seen).toHaveBeenCalledTimes(1)
  expect(seen.mock.calls[0][0]).toMatchObject({ pageId: "pg1", version: "3", craft: { app: "wordcraft", mode: "lease_handoff" } })
})

it("refused, read or malformed results publish nothing", () => {
  expect(craftAgentVersionsOfTools([
    { call: call("craft_call"), result: result({ status: "refused", refusal: { reason: "holder_human" } }) },
    { call: call("craft_call"), result: result({ status: "read" }) },
    { call: call("craft_call"), result: result({ status: "saved", editor: { ...editor, version: "x" } }) },
    { call: call("craft_call") },
  ])).toEqual([])
})
