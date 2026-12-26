import { afterAll, beforeAll, expect, it, vi } from "vitest"
import { readNewChatDraft, writeNewChatDraft, type NewChatDraft } from "../new-chat/new-chat-draft"

let room = Infinity

beforeAll(() => {
  const write = Storage.prototype.setItem
  vi.spyOn(Storage.prototype, "setItem").mockImplementation(function (this: Storage, key: string, value: string) {
    if (value.length > room) throw new DOMException("full", "QuotaExceededError")
    write.call(this, key, value)
  })
})
afterAll(() => { vi.restoreAllMocks(); sessionStorage.clear() })

const draft = (text: string): NewChatDraft => ({ text, recipient: "agent", agentId: null, fileNames: [], attempt: { key: "k", agentId: "a", text: null }, room: null, roomAttempt: null })

/** Every beginning that is stored as the room in the tab grows. */
function beginnings(text: string): string[] {
  const found: string[] = []
  for (room = 0; room < 400; room++) {
    sessionStorage.clear()
    writeNewChatDraft("d", draft(text))
    const kept = readNewChatDraft("d")
    if (kept && kept.text !== found.at(-1)) found.push(kept.text)
  }
  return found
}

it.each([
  ["an accent written on its own", "ae\u0301b", ["", "a", "ae\u0301", "ae\u0301b"]],
  ["an emoji joined of several", "a👩‍💻b", ["", "a", "a👩‍💻", "a👩‍💻b"]],
  ["an emoji with a skin tone", "a👍🏽b", ["", "a", "a👍🏽", "a👍🏽b"]],
  ["a plain emoji and letter", "č😀b", ["", "č", "č😀", "č😀b"]],
])("keeps %s whole or not at all", (_name, text, kept) => {
  // Long enough that a beginning takes less room than the whole.
  expect(beginnings(text + "b".repeat(40)).slice(0, kept.length)).toEqual(kept)
})
