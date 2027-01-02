import { readFileSync } from "node:fs"
import { expect, test } from "@playwright/test"

// The job log says which applications the shared editing tests cover, so a missing one is never silent.
const TRIED: Record<string, string> = { wordcraft: "Word", gridcraft: "Sheet", cadcraft: "CAD", figcraft: "FigCraft" }
// PDF runs whenever it is pinned; today's catalog may go without it.
const TRIED_WHEN_PINNED: Record<string, string> = { pdfcraft: "PDF" }
const NAMES: Record<string, string> = { ...TRIED, ...TRIED_WHEN_PINNED, deckcraft: "Presentation" }

test("the applications of this catalog", () => {
  const pinned = readFileSync(process.env.CRAFT_GATE_CATALOG!, "utf8").trim().split(",").map((pin) => pin.split("=")[0])
  for (const app of Object.keys(TRIED)) expect(pinned, `${app} must be in the catalog`).toContain(app)
  for (const app of pinned) expect(NAMES, "an application this file does not know").toHaveProperty(app)
  for (const [app, name] of Object.entries(NAMES)) {
    if (!pinned.includes(app)) console.log(`Shared editing: ${name} is not in this catalog, not tried`)
    else if (!TRIED[app] && !TRIED_WHEN_PINNED[app]) console.log(`Shared editing: ${name} has no test yet`)
  }
})
