import { describe, it, expect, vi, beforeEach, afterEach } from "vitest"
import { render, screen, cleanup, waitFor, fireEvent } from "@testing-library/react"

// Creating a crew or an agent is a DIALOG on /crews and has no route of its
// own. ?new=crew | ?new=agent is the deep link the command palette and the
// onboarding nudge use; these pin it, and the C / A keys of the New menu.

const h = vi.hoisted(() => ({ search: "", replace: vi.fn() }))

vi.mock("next/navigation", () => ({
  useRouter: () => ({ replace: h.replace, push: vi.fn(), prefetch: vi.fn(), back: vi.fn(), forward: vi.fn(), refresh: vi.fn() }),
  useSearchParams: () => new URLSearchParams(h.search),
  usePathname: () => "/crews",
}))

vi.mock("../create-crew-dialog", () => ({
  CreateCrewDialog: ({ open, initialStart }: { open: boolean; initialStart?: string }) =>
    open ? <div data-testid="create-crew-dialog" data-start={initialStart} /> : null,
}))
vi.mock("../create-agent", () => ({
  CreateAgentDialog: ({ open, defaultCrewSlug }: { open: boolean; defaultCrewSlug: string | null }) =>
    open ? <div data-testid="create-agent-dialog" data-crew={defaultCrewSlug ?? ""} /> : null,
}))

const toastError = vi.hoisted(() => vi.fn())
vi.mock("@/lib/toast", () => ({ toast: { error: toastError } }))

import { CrewsCreateProvider, CrewsNewMenu } from "../crews-create"

const ALL = { canCreateCrew: true, canCreateAgent: true, loading: false }
const NONE = { canCreateCrew: false, canCreateAgent: false, loading: false }
const CREW_MANAGER = { canCreateCrew: false, canCreateAgent: true, loading: false }

function provider(currentCrewSlug: string | null, access = ALL, children?: React.ReactNode) {
  return (
    <CrewsCreateProvider
      workspaceId="ws-1"
      crews={[{ id: "c1", name: "Ops", slug: "ops" }]}
      currentCrewSlug={currentCrewSlug}
      access={access}
      onCrewCreated={vi.fn()}
      onAgentCreated={vi.fn()}
    >{children}</CrewsCreateProvider>
  )
}
function renderProvider(currentCrewSlug: string | null = null, access = ALL, children?: React.ReactNode) {
  return render(provider(currentCrewSlug, access, children))
}

beforeEach(() => {
  h.search = ""
  h.replace.mockClear()
  toastError.mockClear()
  window.history.replaceState(null, "", "/crews")
})
afterEach(cleanup)

describe("Crews create — ?new=", () => {
  it("opens the crew dialog for ?new=crew", async () => {
    h.search = "new=crew"
    window.history.replaceState(null, "", "/crews?new=crew")
    renderProvider()
    expect(await screen.findByTestId("create-crew-dialog")).toBeInTheDocument()
    expect(screen.queryByTestId("create-agent-dialog")).not.toBeInTheDocument()
  })

  it("opens the agent dialog for ?new=agent", async () => {
    h.search = "new=agent"
    window.history.replaceState(null, "", "/crews?new=agent")
    renderProvider()
    expect(await screen.findByTestId("create-agent-dialog")).toBeInTheDocument()
    expect(screen.queryByTestId("create-crew-dialog")).not.toBeInTheDocument()
  })

  it("Z31 ?new=agent&crew=ops opens New agent in Ops", async () => {
    h.search = "new=agent&crew=ops"
    window.history.replaceState(null, "", "/crews?new=agent&crew=ops")
    renderProvider()
    expect(await screen.findByTestId("create-agent-dialog")).toHaveAttribute("data-crew", "ops")
  })

  it("consumes the param, so a reload does not reopen the dialog", async () => {
    h.search = "new=crew"
    window.history.replaceState(null, "", "/crews?new=crew")
    renderProvider()
    await screen.findByTestId("create-crew-dialog")
    await waitFor(() => expect(h.replace).toHaveBeenCalledWith("/crews", { scroll: false }))
  })

  it("opens nothing without the param, and nothing for a value it does not know", async () => {
    renderProvider()
    expect(screen.queryByTestId("create-crew-dialog")).not.toBeInTheDocument()
    expect(screen.queryByTestId("create-agent-dialog")).not.toBeInTheDocument()
    expect(h.replace).not.toHaveBeenCalled()

    cleanup()
    h.search = "new=banana"
    window.history.replaceState(null, "", "/crews?new=banana")
    renderProvider()
    expect(screen.queryByTestId("create-crew-dialog")).not.toBeInTheDocument()
    expect(screen.queryByTestId("create-agent-dialog")).not.toBeInTheDocument()
    expect(h.replace).not.toHaveBeenCalled()
  })
})

describe("Crews create — keys", () => {
  it("C opens New crew on Suggest a team", () => {
    renderProvider()
    fireEvent.keyDown(document.body, { key: "c" })
    expect(screen.getByTestId("create-crew-dialog")).toHaveAttribute("data-start", "suggest")
  })

  it("A opens New agent in the open crew", () => {
    renderProvider("ops")
    fireEvent.keyDown(document.body, { key: "a" })
    expect(screen.getByTestId("create-agent-dialog")).toHaveAttribute("data-crew", "ops")
  })

  it("keys typed into a field do nothing", () => {
    renderProvider()
    const input = document.createElement("input")
    document.body.appendChild(input)
    fireEvent.keyDown(input, { key: "c" })
    expect(screen.queryByTestId("create-crew-dialog")).not.toBeInTheDocument()
    input.remove()
  })
})

// The server refuses POST /crews below MANAGER, and POST /agents unless the
// workspace role or the role in that crew is MANAGER.
describe("Crews create — only what the server accepts", () => {
  const openMenu = () => fireEvent.pointerDown(screen.getByRole("button", { name: "New" }), { button: 0, ctrlKey: false })
  const items = () => screen.getAllByRole("menuitem").map((i) => i.querySelector("b")?.textContent)

  it("a Member gets no New menu and no keys", () => {
    renderProvider("ops", NONE, <CrewsNewMenu crewName="Ops" crewSlug="ops" />)
    expect(screen.queryByRole("button", { name: "New" })).toBeNull()
    fireEvent.keyDown(document.body, { key: "c" })
    fireEvent.keyDown(document.body, { key: "a" })
    expect(screen.queryByTestId("create-crew-dialog")).toBeNull()
    expect(screen.queryByTestId("create-agent-dialog")).toBeNull()
  })

  it("a Member who manages the open crew gets New agent only", () => {
    renderProvider("ops", CREW_MANAGER, <CrewsNewMenu crewName="Ops" crewSlug="ops" />)
    fireEvent.keyDown(document.body, { key: "c" })
    expect(screen.queryByTestId("create-crew-dialog")).toBeNull()
    openMenu()
    expect(items()).toEqual(["New agent"])
    fireEvent.click(screen.getByRole("menuitem", { name: /New agent/ }))
    expect(screen.getByTestId("create-agent-dialog")).toHaveAttribute("data-crew", "ops")
  })

  it("a manager gets the whole menu", () => {
    renderProvider("ops", ALL, <CrewsNewMenu crewName="Ops" crewSlug="ops" onHire={vi.fn()} />)
    openMenu()
    expect(items()).toEqual(["New crew", "Crew from a template", "Import crewship.yaml", "New agent", "Hire a temporary agent"])
  })

  it.each([["crew", "a crew"], ["agent", "an agent"]])("?new=%s says why nothing opens and is consumed", async (what, named) => {
    h.search = `new=${what}`
    window.history.replaceState(null, "", `/crews?new=${what}`)
    renderProvider(null, NONE)
    await waitFor(() => expect(h.replace).toHaveBeenCalledWith("/crews", { scroll: false }))
    expect(toastError).toHaveBeenCalledWith(`You can’t create ${named} here`, { description: "Ask a workspace owner, admin or manager." })
    expect(screen.queryByTestId(`create-${what}-dialog`)).toBeNull()
  })

  it("?new=agent waits until the access is known, then opens", async () => {
    h.search = "new=agent&crew=ops"
    window.history.replaceState(null, "", "/crews?new=agent&crew=ops")
    const view = renderProvider("ops", { ...NONE, loading: true })
    expect(h.replace).not.toHaveBeenCalled()
    expect(toastError).not.toHaveBeenCalled()
    view.rerender(provider("ops", CREW_MANAGER))
    expect(await screen.findByTestId("create-agent-dialog")).toHaveAttribute("data-crew", "ops")
    expect(toastError).not.toHaveBeenCalled()
  })
})
