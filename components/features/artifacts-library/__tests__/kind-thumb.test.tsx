// Catalog cards draw an illustration of the kind when there is no picture of the content; it is never the content (#5154).
import { cleanup, render, screen } from "@testing-library/react"
import { afterEach, describe, expect, it } from "vitest"
import { kindAccent, KIND_ORDER } from "../kinds"
import { KindThumb } from "../kind-thumb"

afterEach(cleanup)

describe("KindThumb is the kind's drawing, not a preview", () => {
  it.each(KIND_ORDER)("%s has a drawing in its own colour, hidden from assistive technology", kind => {
    const { container } = render(<KindThumb kind={kind} />)
    const thumb = container.querySelector(`[data-thumb="${kind}"]`)!
    expect(thumb).toHaveAttribute("data-thumb-fallback", "kind")
    expect(thumb).toHaveAttribute("aria-hidden", "true")
    expect(thumb).toHaveTextContent("")
    const art = thumb.querySelector<HTMLElement>(`[data-kind-art="${kind}"]`)!
    expect(art.style.getPropertyValue("--kind")).toBe(kindAccent(kind).tint)
    expect(art.querySelectorAll("svg > *").length).toBeGreaterThan(1)
  })

  it("draws every kind differently and shares no clip id between two cards", () => {
    const { container } = render(<>{KIND_ORDER.map(kind => <KindThumb key={kind} kind={kind} />)}<KindThumb kind="app" /></>)
    const ids = [...container.querySelectorAll("clipPath")].map(node => node.id)
    expect(new Set(ids).size).toBe(ids.length)
    const drawings = KIND_ORDER.map(kind => container.querySelector(`[data-kind-art="${kind}"] svg`)!.innerHTML)
    expect(new Set(drawings).size).toBe(KIND_ORDER.length)
  })

  it("draws nothing from the artifact: no image, frame, script or remote resource", () => {
    const { container } = render(<>{KIND_ORDER.map(kind => <KindThumb key={kind} kind={kind} />)}</>)
    expect(container.querySelectorAll("img,iframe,script,object,embed,video,[src],[srcdoc]")).toHaveLength(0)
  })

  it("an empty item says so", () => {
    render(<KindThumb kind="docs" empty />)
    expect(screen.getByText("Nothing here yet")).toBeInTheDocument()
  })
})
