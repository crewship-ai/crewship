import { afterEach, beforeEach, describe, expect, it, vi, type Mock } from "vitest"
import { CHAT_V5_PREVIEW_KEY, chatV5 } from "@/lib/feature-flags"

function at(search: string) {
  window.history.replaceState(null, "", `/chat${search}`)
}

// The test setup installs localStorage as a set of vi.fn stubs (non-writable),
// so give those stubs a real in-memory store for this suite.
const storage = window.localStorage as unknown as Record<"getItem" | "setItem" | "removeItem" | "clear", Mock>
const memory = new Map<string, string>()
function useMemoryStorage() {
  memory.clear()
  storage.getItem.mockImplementation((k: string) => memory.get(k) ?? null)
  storage.setItem.mockImplementation((k: string, v: string) => { memory.set(k, String(v)) })
  storage.removeItem.mockImplementation((k: string) => { memory.delete(k) })
  storage.clear.mockImplementation(() => memory.clear())
}

describe("chatV5", () => {
  beforeEach(() => {
    useMemoryStorage()
    at("")
  })
  afterEach(() => {
    vi.unstubAllEnvs()
    storage.getItem.mockImplementation(() => null)
    storage.setItem.mockImplementation(() => {})
    storage.removeItem.mockImplementation(() => {})
    storage.clear.mockImplementation(() => {})
    at("")
  })

  it("is off by default", () => {
    vi.stubEnv("NEXT_PUBLIC_CHAT_V5", "")
    expect(chatV5()).toBe(false)
  })

  it("is on when the build says so", () => {
    vi.stubEnv("NEXT_PUBLIC_CHAT_V5", "true")
    expect(chatV5()).toBe(true)
  })

  it("reads only a literal true from the build", () => {
    vi.stubEnv("NEXT_PUBLIC_CHAT_V5", "1")
    expect(chatV5()).toBe(false)
  })

  it("?chat_v5=1 stores the preview opt-in for this browser", () => {
    vi.stubEnv("NEXT_PUBLIC_CHAT_V5", "")
    at("?chat_v5=1")
    expect(chatV5()).toBe(true)
    expect(memory.get(CHAT_V5_PREVIEW_KEY)).toBe("1")
    // The opt-in outlives the parameter.
    at("")
    expect(chatV5()).toBe(true)
  })

  it("?chat_v5=0 clears the opt-in", () => {
    vi.stubEnv("NEXT_PUBLIC_CHAT_V5", "")
    memory.set(CHAT_V5_PREVIEW_KEY, "1")
    at("?chat_v5=0")
    expect(chatV5()).toBe(false)
    expect(memory.has(CHAT_V5_PREVIEW_KEY)).toBe(false)
  })

  it("treats blocked storage as off instead of throwing", () => {
    vi.stubEnv("NEXT_PUBLIC_CHAT_V5", "")
    at("?chat_v5=1")
    storage.setItem.mockImplementation(() => { throw new Error("blocked") })
    storage.getItem.mockImplementation(() => { throw new Error("blocked") })
    expect(chatV5()).toBe(false)
  })
})
