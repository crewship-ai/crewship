import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { forgetAskDraft, keepAskDraft, readAskDraft, sweepAskDrafts } from "../ask-draft"

const storage = new Map<string, string>()
beforeEach(() => {
  storage.clear()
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
  sweepAskDrafts()
  expect(readAskDraft("a", "me")).toEqual({ text: "What is this?" })
  vi.advanceTimersByTime(2 * 60_000)
  expect(readAskDraft("a", "me")).toEqual({ lost: "missing" })
  sweepAskDrafts()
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
  storage.set("crewship.askDrafts", "{broken")
  expect(readAskDraft("a", "me")).toEqual({ lost: "missing" })
  expect(readAskDraft("constructor", "me")).toEqual({ lost: "missing" })
  sweepAskDrafts()
  expect(storage.size).toBe(0)
})
