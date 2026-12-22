import { act, cleanup, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, describe, expect, it, vi } from "vitest"

vi.mock("next/navigation", () => ({ usePathname: () => "/artifacts" }))
vi.mock("@/hooks/use-mobile", () => ({ useIsMobile: () => false }))

import { ArtifactDrawerSection, ArtifactFrame, ArtifactHeader, NO_FRAME_CAPABILITIES } from "../frame"
import { headerRoomFor } from "../frame/artifact-frame"

/** The frame reads its own width; happy-dom has no layout, so the width is stated. */
function open(width: number, touch: boolean) {
  vi.spyOn(HTMLElement.prototype, "clientWidth", "get").mockReturnValue(width)
  vi.spyOn(window, "matchMedia").mockImplementation(query => ({ matches: touch && query === "(pointer: coarse)", media: query, onchange: null, addEventListener: () => {}, removeEventListener: () => {}, addListener: () => {}, removeListener: () => {}, dispatchEvent: () => false }))
  render(<ArtifactFrame name="Quarterly plan" kind={{ kind: "word" }} layout="tablet" onHome={vi.fn()} onShare={vi.fn()}
    caps={{ ...NO_FRAME_CAPABILITIES, access: "ok", status: { key: "free" }, agent: { ask: { chatHref: () => "/chat" } } }}>
    <ArtifactHeader place="tools"><button type="button">Edit</button></ArtifactHeader>
    <ArtifactDrawerSection tab="comments" label="Comments"><p>Nothing yet</p></ArtifactDrawerSection>
  </ArtifactFrame>)
}
const button = (name: string | RegExp) => screen.queryByRole("button", { name })
const menu = async () => {
  const trigger = screen.getByRole("button", { name: "Quarterly plan, artifact menu" })
  await act(async () => { trigger.focus(); fireEvent.keyDown(trigger, { key: "Enter" }) })
  return screen.getAllByRole("menuitem").map(item => item.textContent)
}

afterEach(() => { cleanup(); vi.restoreAllMocks() })

describe("the header's room", () => {
  it.each([
    [720, false, "full"], [719, false, "short"], [519, false, "least"],
    [1024, true, "full"], [740, true, "short"], [600, true, "short"], [599, true, "least"],
  ] as const)("%i px, touch %s: %s", (width, touch, room) => {
    expect(headerRoomFor(width, touch)).toBe(room)
  })

  it("shows every control where they fit", () => {
    open(919, false)
    for (const name of ["Comments", "Edit"]) expect(button(name)).toBeInTheDocument()
    expect(button("Share")).toHaveTextContent("Share")
  })

  it("leaves the row to the name on a touch tablet and moves the rest into the menu", async () => {
    open(740, true)
    expect(document.querySelector("[data-slot=frame-title]")).toHaveTextContent("Quarterly plan")
    expect(button("Edit")).toBeInTheDocument()
    expect(button("Comments")).toBeNull()
    expect(button("Share")).toHaveTextContent("")
    // The status keeps its name for assistive technology and its popover.
    expect(button(/^Status: /)).toBeInTheDocument()
    expect(await menu()).toEqual(expect.arrayContaining(["Comments"]))
  })

  it("keeps the name, the status, the menu and Share where even Edit has no room", async () => {
    open(500, true)
    expect(button("Edit")).toBeNull()
    expect(button("Share")).toBeInTheDocument()
    expect(button(/^Status: /)).toBeInTheDocument()
    expect(await menu()).toEqual(expect.arrayContaining(["Comments"]))
  })
})
