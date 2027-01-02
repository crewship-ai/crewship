import { beforeEach, describe, expect, it, vi } from "vitest"
import { toast } from "sonner"
import { warnAboutDraft } from "../draft-warning"

vi.mock("sonner", () => ({ toast: { warning: vi.fn() } }))
beforeEach(() => vi.mocked(toast.warning).mockClear())

describe("warnAboutDraft", () => {
  it("says that the draft is saved and why it cannot be published", () => {
    warnAboutDraft({ warning: "Publishing this draft will be refused: it uses a GitHub token" })
    expect(toast.warning).toHaveBeenCalledWith("The draft is saved, but it cannot be published yet", {
      description: "Publishing this draft will be refused: it uses a GitHub token",
    })
  })
  it("says nothing about a draft without a warning", () => {
    warnAboutDraft({})
    expect(toast.warning).not.toHaveBeenCalled()
  })
})
