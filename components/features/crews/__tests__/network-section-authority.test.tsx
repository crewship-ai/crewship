import { describe, expect, it, vi } from "vitest"
import { render, screen } from "@testing-library/react"
import { NetworkSection } from "../create-crew/step-container"

type SectionState = Parameters<typeof NetworkSection>[0]["state"]

function state(overrides: Partial<SectionState> = {}): SectionState {
  return { networkMode: "restricted", allowedDomains: ["docs.stripe.com"], ...overrides } as SectionState
}

describe("crew network choices follow who may widen it", () => {
  it("lets owners and admins open the whole network", () => {
    render(<NetworkSection state={state()} setState={vi.fn()} authority="open" />)
    expect((screen.getByRole("radio", { name: /Open network/ }) as HTMLInputElement).disabled).toBe(false)
  })

  it("keeps Open network out of a manager's reach", () => {
    render(<NetworkSection state={state()} setState={vi.fn()} authority="hosts" />)
    expect((screen.getByRole("radio", { name: /Open network/ }) as HTMLInputElement).disabled).toBe(true)
    expect(screen.getByText("Only workspace owners and admins can open the whole network.")).toBeTruthy()
    expect(screen.getByRole("button", { name: /Allow package registries/ })).toBeTruthy()
  })

  it("lets a crew that is already open be narrowed by someone who could not open it", () => {
    render(<NetworkSection state={state({ networkMode: "free" })} setState={vi.fn()} authority="narrow" />)
    expect((screen.getByRole("radio", { name: /Open network/ }) as HTMLInputElement).disabled).toBe(false)
    expect((screen.getByRole("radio", { name: /Provider APIs only/ }) as HTMLInputElement).disabled).toBe(false)
  })

  it("tells a member they can remove hosts but not add them", () => {
    render(<NetworkSection state={state()} setState={vi.fn()} authority="narrow" />)
    expect(screen.queryByRole("button", { name: /Allow package registries/ })).toBeNull()
    expect(screen.getByText(/You can remove hosts. Adding one needs a manager of this crew or an admin/)).toBeTruthy()
  })
})
