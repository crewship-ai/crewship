import { describe, expect, it } from "vitest"
import type { TurnPart } from "@/hooks/use-chat"
import { craftConfirmationOfTool } from "../craft/craft-confirmation-card"
import { craftCreatedOfTool } from "../craft/craft-created-card"
import { contentRequestOfTool } from "../content/content-request-card"
import { craftAgentVersionsOfTools } from "../craft/use-craft-agent-versions"
import { artifactToolActivity } from "../projects/tool-result"
import { isGridCraftWriteToolName, isSheetApplyToolName } from "../sheet/sheet-tool-result"

// Claude reports a tool of an MCP server as mcp__server__tool, Codex as server.tool.
const PREFIXES = ["", "mcp__crewship-routines__", "crewship-routines."]
const call = (name: string) => ({ type: "tool_call", content: name, metadata: { tool_name: name } }) as unknown as TurnPart
/** The result as Codex passes it on: an MCP envelope with the JSON inside as text. */
const result = (value: unknown) => ({ type: "tool_result", content: JSON.stringify({ content: [{ type: "text", text: `${JSON.stringify(value)}\n` }], structured_content: null }) }) as unknown as TurnPart

describe.each(PREFIXES)("tools named with the prefix %j", prefix => {
  it("finds a created document", () => {
    expect(craftCreatedOfTool(call(`${prefix}craft_create`), result({ status: "created", page_id: "p1", app: "gridcraft", version: 1 }))).toBe("p1")
    expect(craftCreatedOfTool(call(`${prefix}craft_documents`), result({ status: "created", page_id: "p1" }))).toBeUndefined()
  })
  it("finds a saved version", () => {
    expect(craftAgentVersionsOfTools([{ call: call(`${prefix}craft_call`), result: result({ status: "saved", app: "wordcraft", page_id: "p1", version: 3 }) }]).length)
      .toBe(craftAgentVersionsOfTools([{ call: call("mcp__crewship-routines__craft_call"), result: result({ status: "saved", app: "wordcraft", page_id: "p1", version: 3 }) }]).length)
  })
  it("finds a question to the person", () => {
    const question = result({ status: "needs_confirmation", confirmation: { id: "cfm_0123abcd", summary: "Add text", tool: "text.add", page_id: "p1", base_version: 1, expires_at: "2026-12-23T20:00:00Z" } })
    expect(craftConfirmationOfTool(call(`${prefix}craft_call`), question)?.id).toBe("cfm_0123abcd")
    expect(contentRequestOfTool(call(`${prefix}artifact_content_request`), result({ request_id: "acr_1" }))).toBe("acr_1")
  })
  it("finds an App and a Sheet change", () => {
    expect(artifactToolActivity({ toolName: `${prefix}artifact_create`, input: { name: "Board" } })?.name).toBe("Board")
    expect(isSheetApplyToolName(`${prefix}craft_sheet_apply`)).toBe(true)
  })
})

it("knows the Sheet engine's own tools under both names", () => {
  expect(isGridCraftWriteToolName("gridcraft.set_cell")).toBe(true)
  expect(isGridCraftWriteToolName("mcp__gridcraft__set_cell")).toBe(true)
  expect(isGridCraftWriteToolName("other.set_cell")).toBe(false)
})
