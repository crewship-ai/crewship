import { afterEach, describe, expect, it, vi } from "vitest"
import { waitpointDecide } from "../api/waitpoints"
import { approvedText, readQueuePaused, savedDecision } from "../approval-outcome"

const PAUSED = "Approved. Waiting for an administrator to resume the queue."

afterEach(() => vi.unstubAllGlobals())

describe("what an approval says", () => {
  it.each([
    ["paused", { ok: true, approved: true, queue_paused: true }, PAUSED],
    ["not paused", { ok: true, approved: true, queue_paused: false }, "Approved"],
    ["an older server", { ok: true, approved: true }, "Approved"],
    ["a field of another type", { ok: true, queue_paused: "true" }, "Approved"],
  ])("%s", async (_name, body, text) => {
    const paused = await readQueuePaused(new Response(JSON.stringify(body)))
    expect(approvedText(savedDecision(paused))).toBe(text)
  })

  it("a saved decision with an unreadable answer is still saved", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response("<html>", { status: 200 })))
    const res = await waitpointDecide("ws", "tok", true)
    expect(res).toEqual({ ok: true, queuePaused: undefined })
    expect(res.ok && approvedText(res)).toBe("Approved")
  })

  it("the shared call passes on what the server said", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response(JSON.stringify({ ok: true, queue_paused: true }))))
    expect(await waitpointDecide("ws", "tok", true)).toEqual({ ok: true, queuePaused: true })
  })
})
