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

  it.each([["named", "Brief.docx", "Leave “Brief.docx”?"], ["without a name", " ", "Leave this document?"]])("says why a document %s is asked about where another one is kept", async (_, leaves, title) => {
    host.mounted = true
    host.ask.mockReset().mockResolvedValue(false)
    try {
      await confirmLeaveUnsavedSheet("document", false, undefined, { leaves, returning: "To return to the Sheet, close this Word document first." })
      expect(host.ask.mock.calls[0][0]).toMatchObject({ title, description: "It has changes that are not saved yet. To return to the Sheet, close this Word document first." })
    } finally { host.mounted = false }
  })

  const long = (end: string) => `${"Quarterly budget ".repeat(5)}${end}.xlsx`
  it.each([
    ["both names", { leaves: "Budget.xlsx", opens: "Plan.xlsx" }, "Leave “Budget.xlsx”?", " “Plan.xlsx” opens instead."],
    ["no name for the one that opens", { leaves: "Budget.xlsx", opens: null }, "Leave “Budget.xlsx”?", " The Sheet you’re opening will replace it."],
    ["no name for the one that is left", { opens: "Plan.xlsx" }, "Leave the previous Sheet?", " This warning is about unsaved changes in the previous Sheet. “Plan.xlsx” opens instead."],
    ["no names", { leaves: " ", opens: null }, "Leave the previous Sheet?", " This warning is about unsaved changes in the previous Sheet. The Sheet you’re opening will replace it."],
    ["the same name", { leaves: "Plan", opens: "Plan" }, "Leave the previous Sheet?", " This warning is about unsaved changes in the previous Sheet. The Sheet you’re opening will replace it."],
    ["names that read the same once cut", { leaves: long("A"), opens: long("B") }, "Leave the previous Sheet?", " This warning is about unsaved changes in the previous Sheet. The Sheet you’re opening will replace it."],
    ["a document over it", { leaves: "Budget.xlsx", over: "Brief.docx" }, "Leave “Budget.xlsx”?", ""],
    ["a document of the same name over it", { leaves: "Budget.xlsx", over: "Budget.xlsx" }, "Leave the previous Sheet?", " This warning is about unsaved changes in the previous Sheet."],
  ])("says which Sheet it means: %s", async (_, names, title, about) => {
    host.mounted = true
    host.ask.mockReset().mockResolvedValue(false)
    try {
      await confirmLeaveUnsavedSheet("Sheet", false, undefined, names)
      await confirmLeaveUnsavedSheet("Sheet", true, undefined, names)
      expect(host.ask.mock.calls.map(([q]) => [q.title, q.description])).toEqual([
        [title, `It has changes that are not saved yet.${about}`],
        [title, `We couldn't confirm the save. It may still finish.${about.replace("unsaved changes", "changes")}`],
      ])
    } finally { host.mounted = false }
  })
})
