// @vitest-environment node
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { trackGateRun } from "../e2e/craft-packages/run-lifecycle"

beforeEach(() => { vi.useFakeTimers() })
afterEach(() => { vi.useRealTimers() })

it("keeps a slow editor turn alive beyond the lease and releases it once on assertion failure", async () => {
  const phase = vi.fn(async () => {})
  const exit = vi.fn(async () => {})
  const turn = trackGateRun(phase, exit)
  await turn.start()
  await vi.advanceTimersByTimeAsync(70_000)
  expect(phase.mock.calls.flat()).toEqual(["request", "started", ...Array(7).fill("heartbeat")])
  await turn.fail()
  await turn.fail()
  await vi.advanceTimersByTimeAsync(20_000)
  expect(phase).toHaveBeenCalledTimes(9)
  expect(exit.mock.calls).toEqual([[1]])
})

it("joins a pending heartbeat before settling a successful turn", async () => {
  let release!: () => void
  const waiting = new Promise<void>(resolve => { release = resolve })
  const phase = vi.fn(async (name: string) => { if (name === "heartbeat") await waiting })
  const exit = vi.fn(async () => {})
  const turn = trackGateRun(phase, exit)
  await turn.start()
  await vi.advanceTimersByTimeAsync(20_000)
  expect(phase).toHaveBeenCalledTimes(3)
  const done = turn.finish()
  expect(exit).not.toHaveBeenCalled()
  release()
  await done
  await turn.fail()
  expect(exit.mock.calls).toEqual([[0]])
})

it("reports a refused heartbeat after attempting to release the turn", async () => {
  const exit = vi.fn(async () => {})
  const turn = trackGateRun(async name => { if (name === "heartbeat") throw Error("not current") }, exit)
  await turn.start()
  await vi.advanceTimersByTimeAsync(10_000)
  await expect(turn.finish()).rejects.toThrow("not current")
  expect(exit.mock.calls).toEqual([[1]])
})

it("surfaces a cleanup failure even if startup failed", async () => {
  const turn = trackGateRun(async () => { throw Error("startup") }, async () => { throw Error("finish refused") })
  await expect(turn.start()).rejects.toThrow("startup")
  await expect(turn.fail()).rejects.toThrow("finish refused")
  expect(vi.getTimerCount()).toBe(0)
})
