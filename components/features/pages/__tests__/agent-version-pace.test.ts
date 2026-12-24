import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { createAgentVersionPace } from "../agent-version-pace"

beforeEach(() => { vi.useFakeTimers() })
afterEach(() => { vi.useRealTimers() })
const waits = (pace: ReturnType<typeof createAgentVersionPace>, signal = new AbortController().signal) => {
  const state = { done: false }
  void pace.settled(signal).then(() => { state.done = true })
  return state
}

it("opens the first version, and one long after another, at once", async () => {
  const pace = createAgentVersionPace()
  await pace.settled(new AbortController().signal)
  pace.opened()
  expect(pace.recent()).toBe(true)
  await vi.advanceTimersByTimeAsync(5_000)
  expect(pace.recent()).toBe(false)
  const next = waits(pace)
  await vi.advanceTimersByTimeAsync(0)
  expect(next.done).toBe(true)
})

it("waits for a pause between versions", async () => {
  const pace = createAgentVersionPace()
  pace.opened()
  const next = waits(pace)
  for (let i = 0; i < 3; i++) { pace.saved(); await vi.advanceTimersByTimeAsync(1_500) }
  expect(next.done).toBe(false)
  await vi.advanceTimersByTimeAsync(500)
  expect(next.done).toBe(true)
})

it("does not wait for ever when the versions never pause", async () => {
  const pace = createAgentVersionPace()
  pace.opened()
  const next = waits(pace)
  for (let i = 0; i < 7; i++) { pace.saved(); await vi.advanceTimersByTimeAsync(1_000) }
  expect(next.done).toBe(false)
  pace.saved()
  await vi.advanceTimersByTimeAsync(1_000)
  expect(next.done).toBe(true)
})

it("ends with the editor", async () => {
  const pace = createAgentVersionPace(), abort = new AbortController()
  pace.opened()
  const next = waits(pace, abort.signal)
  abort.abort()
  await vi.advanceTimersByTimeAsync(0)
  expect(next.done).toBe(true)
  expect(vi.getTimerCount()).toBe(0)
})
