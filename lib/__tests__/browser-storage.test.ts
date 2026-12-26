import { afterEach, expect, it, vi } from "vitest"
import { create } from "zustand"
import { persist } from "zustand/middleware"
import { localPersistStorage, rememberLocally } from "@/lib/browser-storage"

const refuse = () => { throw new DOMException("full", "QuotaExceededError") }
afterEach(() => { vi.mocked(localStorage.setItem).mockReset(); vi.mocked(localStorage.getItem).mockReset() })

it("says whether the value was stored, and never throws", () => {
  expect(rememberLocally("k", "v")).toBe(true)
  expect(localStorage.setItem).toHaveBeenCalledWith("k", "v")
  vi.mocked(localStorage.setItem).mockImplementation(refuse)
  expect(rememberLocally("k", "v")).toBe(false)
})

it("a persisted store keeps working in memory when the storage refuses reads and writes", () => {
  vi.mocked(localStorage.getItem).mockImplementation(refuse)
  vi.mocked(localStorage.setItem).mockImplementation(refuse)
  const store = create<{ n: number }>()(persist(() => ({ n: 1 }), { name: "s", storage: localPersistStorage() }))
  expect(() => store.setState({ n: 2 })).not.toThrow()
  expect(store.getState().n).toBe(2)
})

it.each(["@/stores/drawer-store", "@/stores/feedback-store", "@/components/features/chat/v5/panel/panel-store"])("%s does not throw in a full storage", async (path) => {
  const stores = Object.values(await import(path)).filter((value): value is { setState: (next: object) => void } => typeof value === "function" && "persist" in value)
  expect(stores).toHaveLength(1)
  vi.mocked(localStorage.setItem).mockImplementation(refuse)
  expect(() => stores[0].setState({})).not.toThrow()
})
