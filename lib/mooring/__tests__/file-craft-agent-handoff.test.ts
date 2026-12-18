import { describe, expect, it } from "vitest"
import { fileCraftAgentStep } from "../file-craft-agent-handoff"

describe("fileCraftAgentStep", () => {
  it("reloads a clean editor onto a newer agent version", () => {
    expect(fileCraftAgentStep("3", { shownVersion: "2", dirty: false, saving: false })).toBe("reload")
    expect(fileCraftAgentStep("3", { dirty: false, saving: false })).toBe("reload")
  })
  it("never replaces unsaved work or a save on its way", () => {
    expect(fileCraftAgentStep("3", { shownVersion: "2", dirty: true, saving: false })).toBe("defer")
    expect(fileCraftAgentStep("3", { shownVersion: "2", dirty: false, saving: true })).toBe("defer")
  })
  it("ignores a version it already shows, an older one and a malformed one", () => {
    expect(fileCraftAgentStep("2", { shownVersion: "2", dirty: false, saving: false })).toBe("ignore")
    expect(fileCraftAgentStep("1", { shownVersion: "2", dirty: false, saving: false })).toBe("ignore")
    expect(fileCraftAgentStep("0", { dirty: false, saving: false })).toBe("ignore")
    expect(fileCraftAgentStep("x", { dirty: false, saving: false })).toBe("ignore")
    expect(fileCraftAgentStep("12345678901234567890", { shownVersion: "2", dirty: false, saving: false })).toBe("ignore")
  })
})
