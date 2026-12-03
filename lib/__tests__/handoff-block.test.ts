import { describe, expect, it } from "vitest"
import { stripHandoffBlock } from "../handoff-block"

describe("stripHandoffBlock", () => {
  it("removes a trailing multi-line block", () => {
    expect(stripHandoffBlock("Here is the answer.\n\n---HANDOFF---\nsummary: answered\nconfidence: medium\nartifacts: none\noutcome: NO_CHANGE\n---END HANDOFF---\n")).toBe("Here is the answer.")
  })
  it("removes a block written on one line, as the owner saw it", () => {
    expect(stripHandoffBlock("Done. ---HANDOFF--- summary: x confidence: medium artifacts: none outcome: NO_CHANGE ---END HANDOFF---")).toBe("Done.")
  })
  it("drops a markdown rule left before the block and an unterminated block", () => {
    expect(stripHandoffBlock("Answer\n\n---\n\n---HANDOFF---\nsummary: s\n---END HANDOFF---")).toBe("Answer")
    expect(stripHandoffBlock("Answer\n---HANDOFF---\nsummary: s")).toBe("Answer")
  })
  it("leaves ordinary text alone", () => {
    expect(stripHandoffBlock("Plain reply --- with a rule\n\n---\nmore")).toBe("Plain reply --- with a rule\n\n---\nmore")
  })
})
