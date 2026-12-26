import { readFileSync } from "node:fs"
import { expect, it } from "vitest"
import { craftActivityRunning, craftActivitySaved } from "../craft-agent-activity"

it.each(["wordcraft", "gridcraft", "cadcraft", "pdfcraft", "figcraft", "deckcraft"])("has words for each %s tool that changes a document, and for none that reads it", app => {
  const policy = JSON.parse(readFileSync(`internal/craftagent/policy/${app}.json`, "utf8")) as { tools: { name: string; access: string }[] }
  // A tool that can change anything says what only from its call.
  const call = { sheets: [{ sheet: "Data" }], commands: [{}, {}] }
  const unnamed = policy.tools.filter(tool => (craftActivityRunning(app, tool.name, call) !== undefined) !== (tool.access === "write")).map(tool => tool.name)
  expect(unnamed).toEqual([])
})

it("names a page or slide only when the call does", () => {
  expect(craftActivityRunning("deckcraft", "text.set", { slide: 2 }, "Alex")).toBe("Alex is changing text on slide 2…")
  expect(craftActivityRunning("deckcraft", "text.set", { slide: "2" }, " ")).toBe("The agent is changing text…")
  expect(craftActivityRunning("wordcraft", "insert_paragraph", { page: 2 })).toBe("The agent is adding a paragraph…")
})

it("says an undo as an undo", () => {
  expect(craftActivitySaved({ app: "wordcraft", tool: "insert_paragraph", changes: [], undo: { undoesVersion: 3, restoresVersion: 2 } })).toBe("The agent undid a change. Opening the new version…")
})

it("uses the Word body block index, never unverified paragraph numbers or submitted text", () => {
  const running = (params: Record<string, unknown>) => craftActivityRunning("wordcraft", "rewrite_paragraph", params)
  expect(running({ paragraph: 0, text: "private" })).toBe("The agent is rewriting block 1…")
  expect(craftActivityRunning("wordcraft", "insert_table", { after: 2 })).toBe("The agent is adding a table after block 3…")
  for (const paragraph of [-1, 0.1, "1", Number.MAX_SAFE_INTEGER]) {
    expect(running({ paragraph })).toBe("The agent is rewriting a paragraph…")
  }
  expect(craftActivityRunning("wordcraft", "replace_text", { paragraph: 1 })).toBe("The agent is replacing text…")
})
