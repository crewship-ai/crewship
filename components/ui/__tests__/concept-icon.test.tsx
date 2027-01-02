import { describe, it, expect, beforeEach } from "vitest"
import { render, cleanup } from "@testing-library/react"
import { KeyRound } from "lucide-react"

import { ConceptIcon } from "../concept-icon"
import { ACCENT, CONCEPT_ACCENT } from "@/lib/concept-accents"

describe("ConceptIcon", () => {
  beforeEach(() => cleanup())

  it("colours a concept from its own accent", () => {
    const { container } = render(<ConceptIcon concept="crews" />)
    const svg = container.querySelector("svg")
    expect(svg).not.toBeNull()
    expect(svg!.getAttribute("class")).toContain(ACCENT[CONCEPT_ACCENT.crews].fg)
  })

  it("draws no chip in the default variant", () => {
    // Most icons in the product sit inline next to text, where a chip would be
    // a box around every word.
    const { container } = render(<ConceptIcon concept="issues" />)
    expect(container.querySelector("span")).toBeNull()
  })

  it("draws the chip as a Harbor icon tile in the concept's tint", () => {
    const { container } = render(<ConceptIcon concept="issues" variant="chip" />)
    const chip = container.querySelector("span")
    expect(chip).not.toBeNull()
    expect(chip!.getAttribute("class")).toContain("icon-tile")
    expect(chip!.style.getPropertyValue("--ic")).toBe(ACCENT[CONCEPT_ACCENT.issues].tint)
  })

  it("lets an explicit accent win over the concept's own", () => {
    const { container } = render(<ConceptIcon concept="issues" accent="red" />)
    expect(container.querySelector("svg")!.getAttribute("class")).toContain(ACCENT.red.fg)
  })

  it("accepts a glyph that is not a product concept", () => {
    // Brand marks and one-off glyphs still need the colour and the sizing.
    const { container } = render(<ConceptIcon icon={KeyRound} accent="amber" />)
    const svg = container.querySelector("svg")
    expect(svg).not.toBeNull()
    expect(svg!.getAttribute("class")).toContain(ACCENT.amber.fg)
  })

  it("renders nothing when it has neither a concept nor a glyph", () => {
    // A caller that passes an unknown string should get a gap, not a crash in
    // a dialog header.
    const { container } = render(<ConceptIcon concept="not-a-concept" />)
    expect(container).toBeEmptyDOMElement()
  })

  it("scales the glyph with the chip", () => {
    const { container } = render(<ConceptIcon concept="skills" variant="chip" size="lg" />)
    expect(container.querySelector("span")!.getAttribute("class")).toContain("h-10")
    expect(container.querySelector("svg")!.getAttribute("class")).toContain("h-5")
  })

  it("draws a neutral chip with no concept tint (Harbor 4 rule 5)", () => {
    const { container } = render(<ConceptIcon concept="inbox" variant="chip" neutral />)
    const tile = container.querySelector('[data-slot="concept-tile"]') as HTMLElement
    expect(tile.dataset.neutral).toBe("true")
    expect(tile.getAttribute("class")).toContain("text-muted-foreground")
    expect(tile.getAttribute("class")).not.toContain("icon-tile")
    expect(tile.style.getPropertyValue("--ic")).toBe("")
  })
})
