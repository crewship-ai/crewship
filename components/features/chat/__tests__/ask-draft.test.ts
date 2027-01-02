import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { forgetAskDraft, keepAskDraft, readAskDraft, sweepAskDrafts } from "../ask-draft"

const storage = new Map<string, string>()
beforeEach(() => {
  storage.clear()
  Object.defineProperty(localStorage, "length", { configurable: true, get: () => storage.size })
  localStorage.key = i => [...storage.keys()][i] ?? null
  vi.mocked(localStorage.getItem).mockImplementation(key => storage.get(key) ?? null)
  vi.mocked(localStorage.setItem).mockImplementation((key, value) => { storage.set(key, value) })
  vi.mocked(localStorage.removeItem).mockImplementation(key => { storage.delete(key) })
})
afterEach(() => vi.useRealTimers())

it("keeps the question for its author until the chat has it", () => {
  keepAskDraft("a", "What is this?", "me")
  expect(readAskDraft("a", "me")).toEqual({ text: "What is this?" })
  expect(readAskDraft("a", "me")).toEqual({ text: "What is this?" })
  expect(readAskDraft("a", "someone-else")).toEqual({ lost: "someone-else" })
  forgetAskDraft("a")
  expect(readAskDraft("a", "me")).toEqual({ lost: "missing" })
  expect(storage.size).toBe(0)
})

it("erases a question nobody came for after ten minutes, and not before", () => {
  vi.useFakeTimers()
  keepAskDraft("a", "What is this?", "me")
  vi.advanceTimersByTime(9 * 60_000)
  expect(readAskDraft("a", "me")).toEqual({ text: "What is this?" })
  vi.advanceTimersByTime(60_000)
  expect(readAskDraft("a", "me")).toEqual({ lost: "missing" })
  expect(storage.size).toBe(0)
})

it("erases the questions of the person who signs out, and only theirs", () => {
  keepAskDraft("a", "Mine", "me")
  keepAskDraft("b", "Theirs", "someone-else")
  sweepAskDrafts("me")
  expect(readAskDraft("a", "me")).toEqual({ lost: "missing" })
  expect(readAskDraft("b", "someone-else")).toEqual({ text: "Theirs" })
})

it("reads broken storage as a missing question and clears it", () => {
  storage.set("crewship.askDrafts.a", "{broken")
  expect(readAskDraft("a", "me")).toEqual({ lost: "missing" })
  expect(readAskDraft("constructor", "me")).toEqual({ lost: "missing" })
  sweepAskDrafts()
  expect(storage.size).toBe(0)
})

it("keeps another tab's question when a new one does not fit", () => {
  expect(keepAskDraft("a", "First", "me")).toBe(true)
  vi.mocked(localStorage.setItem).mockImplementationOnce(() => { throw new DOMException("full", "QuotaExceededError") })
  expect(keepAskDraft("b", "Second", "me")).toBe(false)
  expect(readAskDraft("a", "me")).toEqual({ text: "First" })
})

it("does not erase a newer question when an old timer wakes", () => {
  vi.useFakeTimers()
  keepAskDraft("a", "First", "me")
  vi.advanceTimersByTime(60_000)
  keepAskDraft("a", "Next", "me")
  vi.advanceTimersByTime(9 * 60_000)
  expect(readAskDraft("a", "me")).toEqual({ text: "Next" })
  vi.advanceTimersByTime(60_000)
  expect(storage.size).toBe(0)
})
