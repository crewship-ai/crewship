import { expect, it } from "vitest"
import { pageStatus } from "../page-content"

it.each([
  [undefined, null, /^$/],
  [[], null, /^$/],
  [["fresh", "fresh"], "Current", /Every panel/],
  [["fresh", "stale", "fresh"], "Stale", /^1 of 3 panels is past/],
  [["stale", "stale"], "Stale", /^All panels are past/],
  [["failed", "stale", "fresh"], "Refresh failed", /^1 of 3 panels failed to refresh\. 1 of 3 panels has old data/],
  [["never_produced", "fresh"], "Waiting for data", /^1 of 2 panels has no data yet/],
  [["never_produced"], "No data yet", /Nothing has sent data/],
] as const)("the header says the state of %j panels as %s", (states, label, detail) => {
  const status = pageStatus(states as never)
  expect(status?.label ?? null).toBe(label)
  expect(status?.detail ?? "").toMatch(detail)
})
