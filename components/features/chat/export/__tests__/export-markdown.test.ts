import { describe, expect, it } from "vitest"
import type { TurnPart } from "@/hooks/use-chat"
import { composeMessageWithAttachments } from "@/lib/attachment-message"
import { exportFileName, turnsToMarkdown } from "../export-dialog"

const at = new Date("2026-11-26T10:00:00Z")
const part = (type: TurnPart["type"], content: string, metadata: Record<string, unknown> = {}): TurnPart => ({ id: `${type}-${content}`, type, content, metadata, timestamp: at })

describe("exported conversation", () => {
  it("names a step as a person reads it, never by its MCP name or a raw input object", () => {
    const md = turnsToMarkdown([
      { id: "u", role: "user", parts: [part("text", "Number the loans in sheet L.")], timestamp: at, isStreaming: false },
      { id: "a", role: "assistant", timestamp: at, isStreaming: false, parts: [
        part("tool_call", "mcp__crewship-routines__craft_sheet_read", { tool_name: "mcp__crewship-routines__craft_sheet_read", input: { query: { command: "sheet.read", params: { sheet: "L" } } } }),
        part("tool_call", "Bash", { tool_name: "Bash", input: { command: "ls" } }),
        part("text", "Done."),
      ] },
    ], "Jamie")
    expect(md).toContain("> _Step:_ Read sheet L")
    expect(md).toContain("> _Step:_ Ran a command")
    expect(md).not.toMatch(/mcp__|crewship-routines|\[object Object\]/)
  })

  it("exports what the person wrote and the file names, never the agent's attachment paths (live on dev3)", () => {
    const sent = composeMessageWithAttachments("Summarize these.", [
      { name: "note.pdf", status: "ready", path: "attachments/cmx7zf1fm/att_1/note.pdf" },
      { name: "sales.xlsx", status: "ready", path: "attachments/cmx7zf1fm/att_2/sales.xlsx" },
    ])
    expect(sent).toContain("attachments/cmx7zf1fm/att_1/note.pdf")
    const md = turnsToMarkdown([{ id: "u", role: "user", parts: [part("text", sent)], timestamp: at, isStreaming: false }], "Sam", "Q3 numbers")
    expect(md).toContain("# Q3 numbers")
    expect(md).toContain("Summarize these.\n\n_Attached: note.pdf, sales.xlsx_")
    expect(md).not.toMatch(/attachments\/|I've attached|att_1/)
  })

  it("keeps the answer out of the step quote and falls back to the agent when the chat has no title", () => {
    const md = turnsToMarkdown([{ id: "a", role: "assistant", timestamp: at, isStreaming: false, parts: [
      part("text", "Looking."),
      part("tool_call", "Bash", { tool_name: "Bash", input: { command: "ls" } }),
      part("tool_call", "Bash", { tool_name: "Bash", input: { command: "pwd" } }),
      part("text", "Two files."),
    ] }], "Sam", "  ")
    expect(md).toContain("# Conversation with Sam")
    expect(md).toContain("Looking.\n\n> _Step:_ Ran a command\n>\n> _Step:_ Ran a command\n\nTwo files.")
  })

  it("names the file after the chat", () => {
    expect(exportFileName("Přehled Q3: tržby", "Sam", 7)).toBe("Prehled-Q3-trzby-7.md")
    expect(exportFileName(null, "Sam", 7)).toBe("Sam-7.md")
    expect(exportFileName("///", undefined, 7)).toBe("conversation-7.md")
  })
})
