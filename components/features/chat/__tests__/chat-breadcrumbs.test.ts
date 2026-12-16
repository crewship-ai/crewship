import { describe, expect, it } from "vitest"

import { chatSubbarDescription } from "../chat-breadcrumbs"

describe("chatSubbarDescription", () => {
  it("names agents and sessions, no second count of conversations", () => {
    expect(chatSubbarDescription(9, 10)).toBe("9 agents · 10 sessions")
    expect(chatSubbarDescription(9, 10)).not.toMatch(/conversation/)
  })

  it("uses the singular for one", () => {
    expect(chatSubbarDescription(1, 1)).toBe("1 agent · 1 session")
    expect(chatSubbarDescription(0, 0)).toBe("0 agents · 0 sessions")
  })
})
