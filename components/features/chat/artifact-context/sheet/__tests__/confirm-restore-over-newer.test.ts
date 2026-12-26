import { expect, it, vi } from "vitest"
const ask = vi.hoisted(() => vi.fn(async (_: { consequences: { tone: string; text: string }[] }) => true))
vi.mock("@/components/ui/confirm-host", () => ({ confirmHostMounted: () => true, askConfirm: ask }))
import { readHistoryState } from "@/lib/mooring/version-history-text"
import { confirmRestoreOverNewer } from "../confirm-unsaved-sheet"

const said = async (history?: "on" | "off" | "unknown") => {
  await confirmRestoreOverNewer("4", "5", history)
  return ask.mock.lastCall![0].consequences.find(line => line.tone === "warn")!.text
}

it("promises the version history only where it can be opened", async () => {
  const start = "What changed in version 5 is not in that new version. "
  expect(await said("on")).toBe(start + "It stays in version 5 in the version history.")
  expect(await said("off")).toBe(start + "It stays saved on the server in version 5. Version history is turned off in this workspace, so that version can be opened only after it is turned on.")
  expect(await said()).toBe(start + "It stays saved on the server in version 5.")
})

it("says who saved the newer version only when that was the person", async () => {
  const description = () => (ask.mock.lastCall![0] as unknown as { description: string }).description
  await confirmRestoreOverNewer("1", "3", "on", true)
  expect(description()).toBe("Your changes were made on version 1. You saved version 3 since.")
  await confirmRestoreOverNewer("1", "3", "on")
  expect(description()).toBe("Your changes were made on version 1. Someone saved version 3 since.")
})

it("takes only the server's own answer for off; a failure or a late answer stays unknown", async () => {
  const signal = new AbortController().signal
  expect(await readHistoryState(async () => "off", signal)).toBe("off")
  expect(await readHistoryState(async () => { throw new Error("404") }, signal)).toBe("unknown")
  vi.useFakeTimers()
  try {
    const late = readHistoryState(() => new Promise(() => {}), signal)
    await vi.advanceTimersByTimeAsync(3000)
    expect(await late).toBe("unknown")
  } finally { vi.useRealTimers() }
})
