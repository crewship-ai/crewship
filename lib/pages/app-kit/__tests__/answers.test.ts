import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { AnswersForm, type AnswersPort, type AnswersReply, type SavedAnswers } from "../answers"
import type { FormBlock } from "../check"

const BLOCK: FormBlock = { id: "wishes", type: "form", title: "Wishes", answers: true, fields: [{ name: "style", label: "Style", kind: "text" }, { name: "area", label: "Area", kind: "number" }, { name: "kids", label: "Kids", kind: "yes_no" }] }
const saved = (revision: number, draft: SavedAnswers["draft"] = null, sent: Record<string, unknown> | null = null): AnswersReply => ({ ok: true, saved: { revision, draft, sent: sent && { sent_at: "2026-12-22T10:00:00Z", values: sent } } })
const refused = (reason: Extract<AnswersReply, { ok: false }>["reason"]): AnswersReply => ({ ok: false, reason })

let port: { [K in keyof AnswersPort]: ReturnType<typeof vi.fn<AnswersPort[K]>> }
const opened = async (reply = saved(0), closed = false) => {
  port.load.mockResolvedValue(reply)
  const form = new AnswersForm(BLOCK, "cs", port, closed)
  form.start()
  await vi.advanceTimersByTimeAsync(0)
  return form
}
beforeEach(() => {
  vi.useFakeTimers()
  port = { load: vi.fn(), save: vi.fn(), send: vi.fn(), reload: vi.fn(async () => {}) }
})
afterEach(() => vi.useRealTimers())

describe("the answers of one person", () => {
  it("saves after a pause in typing and not more often than every five seconds", async () => {
    const form = await opened()
    port.save.mockImplementation(async (_, revision, values) => saved(revision + 1, values))
    form.write("style", "Wi"); await vi.advanceTimersByTimeAsync(1000)
    form.write("style", "Wild"); form.write("area", "12,5"); await vi.advanceTimersByTimeAsync(1500)
    expect(port.save.mock.calls).toEqual([["wishes", 0, { style: "Wild", area: 12.5 }, false]])
    expect(form.read()).toMatchObject({ said: "saved", unsaved: false, unsent: true, wasSent: false })
    form.write("style", "Wilder"); await vi.advanceTimersByTimeAsync(3000)
    expect(port.save).toHaveBeenCalledTimes(1)
    await vi.advanceTimersByTimeAsync(2000)
    expect(port.save).toHaveBeenLastCalledWith("wishes", 1, { style: "Wilder", area: 12.5 }, false)
  })

  it("shows the draft before what was sent, in the language of the App", async () => {
    const form = await opened(saved(4, { area: 2.5, kids: false }, { style: "Old" }))
    expect(form.read()).toMatchObject({ values: { style: "", area: "2,5", kids: "no" }, wasSent: true, unsent: true, unsaved: false })
    expect(form.unsentAnswers()).toEqual(["2,5", "Ne"])
  })

  it("sends again with the same key when the reply was lost", async () => {
    const form = await opened()
    form.write("style", "Wild")
    port.send.mockResolvedValueOnce(refused("offline")).mockResolvedValueOnce(saved(1, null, { style: "Wild" }))
    await form.send()
    expect(form.read()).toMatchObject({ said: "offline", values: { style: "Wild" } })
    await vi.advanceTimersByTimeAsync(10_000)
    const keys = port.send.mock.calls.map(call => call[3])
    expect(keys).toHaveLength(2)
    expect(keys[0]).toBe(keys[1])
    expect(port.save).not.toHaveBeenCalled()
    expect(form.read()).toMatchObject({ said: "sent", unsent: false })
  })

  it("does not send by itself what was written after a failed send", async () => {
    const form = await opened()
    form.write("style", "Wild")
    port.send.mockResolvedValue(refused("offline"))
    port.save.mockImplementation(async (_, revision, values) => saved(revision + 1, values))
    await form.send()
    form.write("style", "Wilder"); await vi.advanceTimersByTimeAsync(20_000)
    expect(port.send).toHaveBeenCalledTimes(1)
    expect(port.save).toHaveBeenCalledTimes(1)
  })

  it("takes a newer revision with its own answers for its own", async () => {
    const form = await opened()
    form.write("style", "Wild")
    port.send.mockResolvedValue(refused("stale"))
    port.load.mockResolvedValue(saved(1, null, { style: "Wild" }))
    await form.send()
    expect(form.read()).toMatchObject({ said: "sent", conflict: false, unsent: false })
  })

  it.each([["theirs", "Phone", 0], ["mine", "Desk", 1]] as const)("asks when another device saved something else: %s", async (choice, text, saves) => {
    const form = await opened()
    port.save.mockResolvedValueOnce(refused("stale"))
    form.write("style", "Desk")
    port.load.mockResolvedValue(saved(7, { style: "Phone" }))
    await form.save()
    expect(form.read()).toMatchObject({ conflict: true, values: { style: "Desk" } })
    form.write("style", "ignored while the question is open")
    await vi.advanceTimersByTimeAsync(60_000)
    expect(port.save).toHaveBeenCalledTimes(1)
    port.save.mockResolvedValue(saved(8, { style: "Desk" }))
    form.choose(choice); await vi.advanceTimersByTimeAsync(0)
    expect(form.read()).toMatchObject({ conflict: false, unsaved: false, values: { style: text } })
    expect(port.save.mock.calls.slice(1).map(call => call[1])).toEqual(Array(saves).fill(7))
  })

  it("keeps the text and says so when the form has changed", async () => {
    const form = await opened()
    port.reload.mockImplementation(async () => form.follow({ ...BLOCK, fields: [...BLOCK.fields, { name: "pond", label: "Pond", kind: "yes_no" }] }, false))
    port.send.mockResolvedValue(refused("release"))
    port.save.mockImplementation(async (_, revision, values) => saved(revision + 1, values))
    form.write("style", "Wild")
    await form.send(); await vi.advanceTimersByTimeAsync(10_000)
    expect(port.save).toHaveBeenCalledTimes(1)
    expect(form.read()).toMatchObject({ said: "release", unsaved: false, values: { style: "Wild" } })
    expect(port.send).toHaveBeenCalledTimes(1)
  })

  it("keeps to copy what was written to a question that is gone, until the question is back", async () => {
    const form = await opened(saved(3, null, { area: 5 }))
    port.save.mockImplementation(async (_, revision, values) => saved(revision + 1, values))
    form.write("style", "Wild"); form.write("kids", "yes")
    const [style, area, kids] = BLOCK.fields
    form.follow({ ...BLOCK, fields: [kids] }, false)
    expect(form.leftover()).toEqual(["Wild"])
    expect(form.unsentAnswers()).toEqual(["Wild", "Ano"])
    await form.save()
    expect(port.save).toHaveBeenLastCalledWith("wishes", 3, { kids: true }, false)
    expect(form.leftover()).toEqual(["Wild"])
    form.follow({ ...BLOCK, fields: [style, area] }, false)
    expect(form.leftover()).toEqual(["Ano"])
    expect(form.read().values.style).toBe("Wild")
  })

  it("keeps an answer whose option is gone or whose question asks for something else", async () => {
    const choice = (options: string[]): FormBlock => ({ ...BLOCK, fields: [{ name: "style", label: "Style", kind: "choice", options }, { name: "kids", label: "Kids", kind: "yes_no" }] })
    port.load.mockResolvedValue(saved(0))
    port.save.mockImplementation(async (_, revision, values) => saved(revision + 1, values))
    const form = new AnswersForm(choice(["Wild", "Formal"]), "cs", port, false)
    form.start(); await vi.advanceTimersByTimeAsync(0)
    form.write("style", "Wild"); form.write("kids", "no")
    form.follow({ ...BLOCK, fields: [choice(["Formal"]).fields[0], { name: "kids", label: "Which kids", kind: "text" }] }, false)
    expect(form.leftover()).toEqual(["Wild", "Ne"])
    form.write("kids", "Ema"); await form.save()
    expect(port.save).toHaveBeenLastCalledWith("wishes", 0, { kids: "Ema" }, false)
  })

  it("finds in a draft of an earlier form what is not asked any more", async () => {
    const form = await opened(saved(4, { style: "Wild", pond: true, area: 2, fence: "Old" }, { fence: "Old" }))
    expect(form.leftover()).toEqual(["Ano"])
    expect(form.read()).toMatchObject({ values: { style: "Wild", area: "2" }, unsaved: false })
  })

  it("saves nothing once answers are closed or the link has ended", async () => {
    const closed = await opened(saved(0), true)
    closed.write("style", "x"); await closed.save()
    const ended = await opened()
    ended.write("style", "Kept"); ended.stop()
    await vi.advanceTimersByTimeAsync(60_000)
    expect(port.save).not.toHaveBeenCalled()
    expect(ended.unsentAnswers()).toEqual(["Kept"])
  })
})
