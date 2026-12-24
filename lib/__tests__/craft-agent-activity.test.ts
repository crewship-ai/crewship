import { readFileSync } from "node:fs"
import { expect, it } from "vitest"
import { craftActivityRunning, craftActivitySaved } from "../craft-agent-activity"

it.each(["wordcraft", "gridcraft", "cadcraft", "pdfcraft", "figcraft", "deckcraft"])("has words for each %s tool that changes a document, and for none that reads it", app => {
  const policy = JSON.parse(readFileSync(`internal/craftagent/policy/${app}.json`, "utf8")) as { tools: { name: string; access: string }[] }
  const unnamed = policy.tools.filter(tool => (craftActivityRunning(app, tool.name, {}) !== undefined) !== (tool.access === "write")).map(tool => tool.name)
  expect(unnamed).toEqual([])
})

it("names a page or slide only when the call does", () => {
  expect(craftActivityRunning("deckcraft", "text.set", { slide: 2 }, "Alex")).toBe("Alex is changing text on slide 2…")
  expect(craftActivityRunning("deckcraft", "text.set", { slide: "2" }, " ")).toBe("The agent is changing text…")
  expect(craftActivityRunning("wordcraft", "insert_paragraph", { page: 2 })).toBe("The agent is adding a paragraph…")
})

it("says an undo as an undo", () => {
  expect(craftActivitySaved({ app: "wordcraft", tool: "insert_paragraph", undo: { undoesVersion: 3, restoresVersion: 2 } })).toBe("The agent undid a change. Opening the new version…")
})
