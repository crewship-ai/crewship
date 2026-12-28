import { beforeEach, describe, expect, it, vi } from "vitest"

vi.mock("sonner", () => ({ toast: Object.assign(vi.fn(), { warning: vi.fn(), error: vi.fn(), success: vi.fn(), info: vi.fn() }) }))

// vitest.setup.ts replaces localStorage with an inert mock; give it a real one, shared by both "tabs".
const disk = new Map<string, string>()
function realStorage() {
  vi.mocked(localStorage.getItem).mockImplementation((k) => disk.get(k) ?? null)
  vi.mocked(localStorage.setItem).mockImplementation((k, v) => { disk.set(k, String(v)) })
  vi.mocked(localStorage.removeItem).mockImplementation((k) => { disk.delete(k) })
}

/** One browser tab: its own copy of the store over the shared localStorage. */
async function openTab() {
  vi.resetModules()
  return (await import("@/stores/composer-store")).useComposerStore
}
const KEY = "crewship-composer"
const stored = () => JSON.parse(localStorage.getItem(KEY) ?? "{}").state ?? {}
/** What the browser tells every other tab after a write. */
const announce = () => window.dispatchEvent(new StorageEvent("storage", { key: KEY, newValue: localStorage.getItem(KEY) }))

beforeEach(() => { disk.clear(); realStorage() })

describe("unsent messages with two tabs open", () => {
  it("keeps the other tab's message when this one is typed in", async () => {
    const a = await openTab()
    const b = await openTab()
    a.getState().setDraft("chat-a", "a long message in the first tab")
    b.getState().setDraft("chat-b", "typed in the second tab")
    expect(stored().drafts).toEqual({ "chat-a": "a long message in the first tab", "chat-b": "typed in the second tab" })

    // The first tab is reloaded: its message is still there.
    expect((await openTab()).getState().drafts["chat-a"]).toBe("a long message in the first tab")
  })

  it("does not bring back a message the other tab has sent", async () => {
    const a = await openTab()
    a.getState().setDraft("chat-a", "hello")
    const b = await openTab()
    a.getState().clearDraft("chat-a")
    b.getState().setDraft("chat-b", "other")
    expect(stored().drafts).toEqual({ "chat-b": "other" })
  })

  it("keeps the artifact and the model chosen in the other tab", async () => {
    const a = await openTab()
    const b = await openTab()
    a.getState().setModel("model-test")
    a.getState().setPageContext("chat-a", { slug: "report", version: 3 })
    b.getState().setDraft("chat-b", "x")
    expect(stored()).toMatchObject({ modelId: "model-test", pageContexts: { "chat-a": { slug: "report", version: 3 } } })
  })

  it("learns what another tab typed, sent or chose", async () => {
    const store = await openTab()
    store.getState().setDraft("mine", "kept")
    const before = store.getState().attachments
    localStorage.setItem(KEY, JSON.stringify({ state: { modelId: null, drafts: { mine: "kept", theirs: "from the other tab" }, pageContexts: {} }, version: 0 }))
    announce()
    expect(store.getState().drafts).toEqual({ mine: "kept", theirs: "from the other tab" })
    expect(store.getState().attachments).toBe(before)
    localStorage.setItem(KEY, JSON.stringify({ state: { modelId: null, drafts: { mine: "kept" }, pageContexts: {} }, version: 0 }))
    announce()
    expect(store.getState().drafts).toEqual({ mine: "kept" })
  })
})

describe("a tab that only reads what another one wrote", () => {
  const chat = JSON.stringify(["user", "me", "chat-a"])
  const record = (drafts: Record<string, string>) => JSON.stringify({
    state: { modelId: null, drafts, pageContexts: { [chat]: { slug: "report", version: 3 } } }, version: 0,
    ids: Object.keys(drafts).length ? { [chat]: ["send-1", Date.now()] } : undefined,
  })

  // Browsers hand another tab's writes over with a delay: this tab still reads the first one when the second is stored.
  it.each([["the artifact, then its question", {}, "What is this?"], ["one word, then the next", { [chat]: "What" }, "What is"]])("does not write it back over a newer one: %s", async (_name, first, text) => {
    const store = await openTab()
    const older = record(first), newer = record({ [chat]: text })
    disk.set(KEY, newer)
    vi.mocked(localStorage.getItem).mockImplementation((k) => k === KEY ? older : null)
    announce()
    expect(store.getState().pageContexts[chat]).toEqual({ slug: "report", version: 3 })
    expect(disk.get(KEY)).toBe(newer)

    realStorage()
    announce()
    expect(store.getState().drafts[chat]).toBe(text)
    expect(disk.get(KEY)).toBe(newer)
  })
})

describe("a browser with no room left", () => {
  const full = () => vi.mocked(localStorage.setItem).mockImplementation(() => { throw new DOMException("full", "QuotaExceededError") })

  it("keeps the message in the open tab, never throws, and says so once", async () => {
    const store = await openTab()
    const { toast } = await import("sonner")
    full()
    expect(() => store.getState().setDraft("chat-a", "h")).not.toThrow()
    expect(() => store.getState().setDraft("chat-a", "hello")).not.toThrow()
    expect(() => store.getState().clearAttachments("chat-a")).not.toThrow()
    expect(store.getState().drafts["chat-a"]).toBe("hello")
    expect(toast.warning).toHaveBeenCalledTimes(1)
  })

  it("saves everything written meanwhile once there is room again", async () => {
    const store = await openTab()
    full()
    store.getState().setDraft("chat-a", "written while full")
    realStorage()
    store.getState().setDraft("chat-b", "later")
    expect(stored().drafts).toEqual({ "chat-a": "written while full", "chat-b": "later" })
  })

  it("does not lose it to another tab's write either", async () => {
    const store = await openTab()
    full()
    store.getState().setDraft("chat-a", "written while full")
    realStorage()
    localStorage.setItem(KEY, JSON.stringify({ state: { modelId: null, drafts: { "chat-b": "theirs" }, pageContexts: {} }, version: 0 }))
    announce()
    expect(store.getState().drafts).toEqual({ "chat-a": "written while full", "chat-b": "theirs" })
  })
})
