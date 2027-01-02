// @vitest-environment node
import { expect, it, vi } from "vitest"
import { activateWordDefault } from "../e2e/craft-packages/word-upgrade"

it("keeps the retained editor open through exactly one live activation", async () => {
  const editor = {}
  const order: string[] = []
  const retained = await activateWordDefault(async () => {
    order.push("preview")
    return editor
  }, async () => { order.push("activate") })
  expect(retained).toBe(editor)
  expect(order).toEqual(["preview", "activate"])
})

it("leaves the next Word test on the current default after a retained editor timeout", async () => {
  const timeout = new Error("old editor timed out")
  const activate = vi.fn(async () => {})
  await expect(activateWordDefault(async () => { throw timeout }, activate)).rejects.toBe(timeout)
  expect(activate).toHaveBeenCalledTimes(1)
})

it("fails an unsuccessful activation without retrying it", async () => {
  const failure = new Error("install failed")
  const activate = vi.fn(async () => { throw failure })
  await expect(activateWordDefault(async () => ({}), activate)).rejects.toBe(failure)
  expect(activate).toHaveBeenCalledTimes(1)
})

it("preserves the first error and never prints the installation payload on a double failure", async () => {
  const first = new Error("retained editor failed")
  const activate = vi.fn(async () => { throw new Error("private diagnostic") })
  const log = vi.spyOn(console, "error").mockImplementation(() => {})
  try {
    await expect(activateWordDefault(async () => { throw first }, activate)).rejects.toBe(first)
    expect(activate).toHaveBeenCalledTimes(1)
    expect(log).toHaveBeenCalledTimes(1)
    expect(log).toHaveBeenCalledWith("WordCraft default activation also failed after retained editor setup failed.")
  } finally {
    log.mockRestore()
  }
})
