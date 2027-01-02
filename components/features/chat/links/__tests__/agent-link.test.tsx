import { act, fireEvent, render, screen, waitFor } from "@testing-library/react"
import type { ReactNode } from "react"
import { beforeEach, describe, expect, it, vi } from "vitest"

const h = vi.hoisted(() => ({ push: vi.fn(), apiFetch: vi.fn(), viewer: vi.fn(), projects: true }))
vi.mock("next/navigation", async original => ({ ...await original<object>(), useRouter: () => ({ push: h.push }) }))
vi.mock("@/lib/api-fetch", async original => ({ ...await original<object>(), apiFetch: h.apiFetch }))
vi.mock("@/components/features/chat/artifact-context/projects/artifact-viewer-context", async original => ({ ...await original<object>(),
  useArtifactViewer: () => ({ workspaceId: "w1", target: null, open: h.viewer, close() {} }), useArtifactToolCardsEnabled: () => h.projects }))

import { V5Prose } from "../../v5/thread/v5-turn"
import { SheetPanelProvider, type SheetPanelValue } from "../../artifact-context/sheet/sheet-panel-context"

const open = vi.fn(), openDocument = vi.fn()
const PANEL = { open, openDocument, noteChanged() {}, activePageId: null } as SheetPanelValue
const inChat = (node: ReactNode, panel: SheetPanelValue | null = PANEL) => <SheetPanelProvider value={panel} workspaceId="w1">{node}</SheetPanelProvider>
const show = (markdown: string, panel?: SheetPanelValue | null) => render(inChat(<V5Prose content={markdown} streaming={false} />, panel))
const answer = (body: object, status = 200) => h.apiFetch.mockResolvedValue(new Response(JSON.stringify(body), { status }))
const WARNING = /Open external link/

describe("links in an agent's reply", () => {
  const leave = vi.fn()
  beforeEach(() => { vi.clearAllMocks(); h.projects = true; vi.stubGlobal("open", leave) })

  it.each([
    ["Sheet", { id: "cm5k2v9x40001abcdefghijkl", slug: "s", artifact_kind: "sheet", native_craft_application: "gridcraft" }, () => expect(open).toHaveBeenCalledWith("cm5k2v9x40001abcdefghijkl")],
    ["Word", { id: "cm5k2v9x40001abcdefghijkl", slug: "s", artifact_kind: "word", native_craft_application: "wordcraft" }, () => expect(openDocument).toHaveBeenCalledWith("cm5k2v9x40001abcdefghijkl")],
    ["App", { id: "cm5k2v9x40001abcdefghijkl", slug: "s", artifact_kind: "project", has_artifact_project: true }, () => expect(h.viewer).toHaveBeenCalledWith({ slug: "s" })],
  ])("opens an own %s beside the chat without a warning", async (_, body, opened) => {
    answer(body)
    show("See [the plan](/artifacts/cm5k2v9x40001abcdefghijkl).")
    fireEvent.click(screen.getByRole("link", { name: "the plan" }))
    await waitFor(opened)
    expect(h.push).not.toHaveBeenCalled()
    expect(screen.queryByText(WARNING)).toBeNull()
  })

  it.each([403, 404, 410])("says beside the chat that it is not available (%i)", async status => {
    answer({ error: "Not found" }, status)
    show("[plan](/artifacts/cm5k2v9x40001abcdefghijkl)")
    fireEvent.click(screen.getByRole("link", { name: "plan" }))
    await waitFor(() => expect(openDocument).toHaveBeenCalledWith("cm5k2v9x40001abcdefghijkl"))
    expect(h.push).not.toHaveBeenCalled()
  })

  it.each([["has no panel for documents here", 404, { ...PANEL, openDocument: undefined }], ["cannot be read now", 503, PANEL]] as const)("goes to the artifact's page when it %s", async (_, status, panel) => {
    answer({ error: "Not found" }, status)
    show("[plan](/artifacts/cm5k2v9x40001abcdefghijkl)", panel)
    fireEvent.click(screen.getByRole("link", { name: "plan" }))
    await waitFor(() => expect(h.push).toHaveBeenCalledWith("/artifacts/cm5k2v9x40001abcdefghijkl"))
    expect(open).not.toHaveBeenCalled()
  })

  it("does not open anything after the chat was left", async () => {
    let reply!: (value: Response) => void
    h.apiFetch.mockReturnValue(new Promise<Response>(done => { reply = done }))
    const view = show("[plan](/artifacts/cm5k2v9x40001abcdefghijkl)")
    fireEvent.click(screen.getByRole("link", { name: "plan" }))
    view.unmount()
    await act(async () => reply(new Response(JSON.stringify({ id: "cm5k2v9x40001abcdefghijkl", slug: "s", artifact_kind: "sheet" }))))
    expect(open).not.toHaveBeenCalled()
    expect(h.push).not.toHaveBeenCalled()
  })

  it("opens by @ID too", async () => {
    answer({ id: "cm5k2v9x40001abcdefghijkl", slug: "s", artifact_kind: "sheet" })
    show("[plan](/artifacts/@cm5k2v9x40001abcdefghijkl)")
    fireEvent.click(screen.getByRole("link", { name: "plan" }))
    await waitFor(() => expect(open).toHaveBeenCalledWith("cm5k2v9x40001abcdefghijkl"))
  })

  it("leaves a click for a new tab to the browser", () => {
    show("[plan](/artifacts/cm5k2v9x40001abcdefghijkl)")
    fireEvent.click(screen.getByRole("link", { name: "plan" }), { metaKey: true })
    expect(h.apiFetch).not.toHaveBeenCalled()
  })

  it.each([
    ["another web", "[plan](https://cizi.cz/x)"], ["another port", "[plan](http://localhost:9/artifacts/cm5k2v9x40001abcdefghijkl)"],
    ["our address as the text", "[/artifacts/cm5k2v9x40001abcdefghijkl](https://cizi.cz/artifacts/cm5k2v9x40001abcdefghijkl)"], ["sign in", "[plan](/login)"], ["API", "[plan](/api/auth/signout)"],
  ])("still asks before %s", async (_, markdown) => {
    show(markdown)
    expect(screen.queryByRole("link")).toBeNull()
    fireEvent.click(document.querySelector("[data-streamdown=link]")!)
    expect(await screen.findByText(WARNING)).toBeInTheDocument()
    expect(h.push).not.toHaveBeenCalled()
    expect(h.apiFetch).not.toHaveBeenCalled()
    expect(leave).not.toHaveBeenCalled()
  })

  it.each(["[plan](//cizi.cz)", "[plan](javascript:alert(1))", "[plan](data:text/html,x)", "[plan](/\\cizi.cz)"])("never opens %s by itself", markdown => {
    show(markdown)
    expect(screen.queryByRole("link")).toBeNull()
    const button = document.querySelector("[data-streamdown=link]")
    if (button) fireEvent.click(button)
    expect(h.push).not.toHaveBeenCalled()
    expect(leave).not.toHaveBeenCalled()
  })
})
