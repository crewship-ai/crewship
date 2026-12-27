import { describe, expect, it, vi } from "vitest"
const host = vi.hoisted(() => ({ mounted: false, ask: vi.fn() }))
vi.mock("@/components/ui/confirm-host", () => ({ confirmHostMounted: () => host.mounted, askConfirm: host.ask }))
import { confirmLeaveUnsavedSheet } from "../confirm-unsaved-sheet"

describe("leaving a Sheet with changes not saved yet", () => {
  it("without the app's dialog keeps the Sheet open and never asks the browser", async () => {
    // jsdom has no window.confirm: a stub stands for the browser's dialog.
    const native = vi.fn(() => true)
    vi.stubGlobal("confirm", native)
    window.confirm = native
    try {
      await expect(confirmLeaveUnsavedSheet()).resolves.toBe(false)
      expect(native).not.toHaveBeenCalled()
    } finally { vi.unstubAllGlobals() }
  })

  it("calls a change unsaved only where that is known", async () => {
    host.mounted = true
    host.ask.mockResolvedValue(false)
    try {
      await confirmLeaveUnsavedSheet("document")
      await confirmLeaveUnsavedSheet("document", true)
      const says = host.ask.mock.calls.map(([q]) => [q.title, q.description, q.consequences[0].text, q.confirmLabel, q.cancelLabel])
      expect(says).toEqual([
        ["Leave this document?", "It has changes that are not saved yet.", "Changes not saved yet are lost if you leave now.", "Leave without saving", "Keep editing"],
        ["Leave this document?", "We couldn't confirm the save. It may still finish.", "If you leave now, you may lose changes.", "Leave anyway", "Keep editing"],
      ])
    } finally { host.mounted = false }
  })
})
