import { act, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { beforeEach, describe, expect, it, vi } from "vitest"
import type { TurnPart } from "@/hooks/use-chat"

const apiFetch = vi.hoisted(() => vi.fn())
const page = vi.hoisted(() => ({ value: {} as Record<string, unknown> }))
vi.mock("@/lib/api-fetch", async () => ({ ...await vi.importActual("@/lib/api-fetch"), apiFetch }))
vi.mock("@/hooks/use-pages", () => ({ usePage: () => page.value }))
vi.mock("@/components/features/artifacts-library/content-preview", () => ({ ContentPreview: () => null }))

import { agentAccessAdvice } from "../../sheet/use-sheet-agent-access"
import { SheetPanelProvider, type SheetPanelValue } from "../../sheet/sheet-panel-context"
import { CraftCreatedCard, craftCreatedOfTool } from "../craft-created-card"

const call = (name: string) => ({ id: "c", type: "tool_call", content: name, metadata: { tool_name: name } } as unknown as TurnPart)
const result = (content: string) => ({ id: "r", type: "tool_result", content } as unknown as TurnPart)

describe("craftCreatedOfTool", () => {
  const made = JSON.stringify({ status: "created", page_id: "page-1", name: "Costs" })
  it("finds the new document only on a craft_create that made one", () => {
    expect(craftCreatedOfTool(call("mcp__crewship-routines__craft_create"), result(made))).toBe("page-1")
    expect(craftCreatedOfTool(call("craft_create"), result(JSON.stringify([{ type: "text", text: made }])))).toBe("page-1")
    expect(craftCreatedOfTool(call("craft_call"), result(made))).toBeUndefined()
    expect(craftCreatedOfTool(call("craft_create"), result(JSON.stringify({ status: "refused" })))).toBeUndefined()
    expect(craftCreatedOfTool(call("craft_create"), result(JSON.stringify({ status: "created", page_id: "../x" })))).toBeUndefined()
    expect(craftCreatedOfTool(call("craft_create"))).toBeUndefined()
    const copied = JSON.stringify({ status: "copied", page_id: "page-1", copy: { page_id: "page-2" } })
    expect(craftCreatedOfTool(call("craft_call"), result(copied))).toBe("page-2")
    expect(craftCreatedOfTool(call("craft_create"), result(copied))).toBeUndefined()
  })
})

describe("the card of a document the agent created", () => {
  it("reserves the card without flashing a placeholder for a fast read", () => {
    page.value = { page: null, loading: true, notFound: false }
    show(false)
    const card = screen.getByTestId("craft-created-card")
    expect(card).toHaveAttribute("aria-busy", "true")
    expect(card).not.toHaveClass("invisible")
    expect(card.firstElementChild).toHaveClass("invisible")
  })

  let editsOn = true
  const noteChanged = vi.fn()
  const open = vi.fn(), noteDocument = vi.fn(), openDocument = vi.fn()
  const show = (live: boolean, client = new QueryClient()) => render(<QueryClientProvider client={client}>
    <SheetPanelProvider value={{ open, noteChanged, noteDocument, openDocument, activePageId: null } as SheetPanelValue} workspaceId="ws"><CraftCreatedCard pageId="page-1" workspaceId="ws" chatId="chat-1" live={live} /></SheetPanelProvider>
  </QueryClientProvider>)
  beforeEach(() => {
    editsOn = true
    noteChanged.mockReset(); open.mockReset(); noteDocument.mockReset(); openDocument.mockReset(); apiFetch.mockReset()
    page.value = { page: { id: "page-1", name: "Costs", nativeCraftApplication: "gridcraft", artifactKind: "sheet" }, loading: false, notFound: false }
    apiFetch.mockImplementation(async (_url: string, init?: RequestInit) => {
      if (init?.method === "PUT") editsOn = JSON.parse(String(init.body)).allowed
      return new Response(JSON.stringify({ allowed: editsOn, reason: editsOn ? undefined : "edits_off", created_by_agent: true, edits_on: editsOn, max_sheets: 1 }), { status: 200 })
    })
  })

  it("says that the Sheet is opening while it waits for one that is still closing", () => {
    render(<QueryClientProvider client={new QueryClient()}>
      <SheetPanelProvider value={{ open, noteChanged, activePageId: null, openingPageId: "page-1" } as SheetPanelValue} workspaceId="ws"><CraftCreatedCard pageId="page-1" workspaceId="ws" chatId="chat-1" live={false} /></SheetPanelProvider>
    </QueryClientProvider>)
    const button = screen.getByRole("button", { name: "Open Costs" })
    expect(button).toHaveTextContent("Opening…")
    expect(button).toHaveAttribute("aria-busy", "true")
  })

  it("opens a new Sheet beside the chat in the live turn only", () => {
    show(false)
    expect(noteChanged).not.toHaveBeenCalled()
    show(true)
    expect(noteChanged).toHaveBeenCalledWith("page-1")
  })

  it.each(["wordcraft", "pdfcraft", "cadcraft", "figcraft", "deckcraft"])("opens a new %s document beside the chat in the live turn only, and again on Open", app => {
    page.value = { page: { id: "page-1", name: "Offer", nativeCraftApplication: app }, loading: false, notFound: false }
    show(false)
    expect(noteDocument).not.toHaveBeenCalled()
    fireEvent.click(screen.getByRole("button", { name: "Open Offer" }))
    expect(openDocument).toHaveBeenCalledWith("page-1")
    show(true)
    expect(noteDocument).toHaveBeenCalledWith("page-1")
    expect(noteChanged).not.toHaveBeenCalled()
  })

  it("turns the agent's edits off on the server and shows it", async () => {
    show(false)
    const toggle = await screen.findByRole("switch", { name: "Allow agent edits" })
    expect(toggle).toBeChecked()
    fireEvent.click(toggle)
    await waitFor(() => expect(screen.getByRole("switch", { name: "Allow agent edits" })).not.toBeChecked())
    expect(apiFetch).toHaveBeenCalledWith("/api/v1/pages/%40page-1/craft/agent-access?workspace_id=ws", expect.objectContaining({ method: "PUT", body: JSON.stringify({ chat_id: "chat-1", allowed: false }) }))
  })

  it("retries a failed document read without presenting it as denied", () => {
    const refetch = vi.fn()
    page.value = { page: null, error: "internal detail", accessDenied: false, refetch }
    show(true)
    expect(screen.queryByText("Not available")).toBeNull()
    expect(screen.queryByText("internal detail")).toBeNull()
    fireEvent.click(screen.getByRole("button", { name: "Try again" }))
    expect(refetch).toHaveBeenCalledOnce()
    expect(noteChanged).not.toHaveBeenCalled()
  })

  it.each([403, 404])("keeps a %i response generic", status => {
    page.value = { page: null, error: "private", accessDenied: true, notFound: status === 404 }
    show(true)
    expect(screen.getByText("Not available")).toBeVisible()
    expect(screen.queryByRole("button")).toBeNull()
  })

  it.each([401, 403, 404])("hides the document and rechecks the page after agent access returns %i", async status => {
    const client = new QueryClient()
    const refetch = vi.fn()
    page.value.refetch = refetch
    show(false, client)
    await screen.findByRole("switch")
    apiFetch.mockResolvedValueOnce(new Response(null, { status }))
    await act(async () => { await client.refetchQueries() })
    expect(await screen.findByText("Not available")).toBeVisible()
    expect(screen.queryByText("Costs")).toBeNull()
    expect(screen.queryByRole("button")).toBeNull()
    expect(refetch).toHaveBeenCalledOnce()
    expect(apiFetch.mock.calls.some(([, init]) => init?.method === "PUT")).toBe(false)
  })

  it("retries a temporary service error without writing", async () => {
    apiFetch.mockResolvedValueOnce(new Response(null, { status: 503 }))
    show(false)
    fireEvent.click(await screen.findByRole("button", { name: "Check now" }))
    expect(await screen.findByRole("switch")).toBeChecked()
    expect(apiFetch.mock.calls.some(([, init]) => init?.method === "PUT")).toBe(false)
  })

  it("shows unknown edit access until a fresh check succeeds", async () => {
    apiFetch.mockRejectedValueOnce(new Error("network"))
    show(false)
    const retry = await screen.findByRole("button", { name: "Check now" })
    expect(screen.queryByRole("switch")).toBeNull()
    expect(screen.getByRole("button", { name: "Open Costs" })).toBeVisible()
    fireEvent.click(retry)
    expect(await screen.findByRole("switch")).toBeChecked()
    expect(apiFetch.mock.calls.some(([, init]) => init?.method === "PUT")).toBe(false)
  })

  it("names nothing to a reader without access", () => {
    page.value = { page: null, loading: false, notFound: true }
    show(true)
    expect(screen.getByText("Not available")).toBeInTheDocument()
    expect(screen.queryByText("Costs")).toBeNull()
    expect(noteChanged).not.toHaveBeenCalled()
    expect(noteDocument).not.toHaveBeenCalled()
  })
})

describe("the server's choice in its advice", () => {
  it("is no refusal when the person turned edits off", () => {
    expect(agentAccessAdvice({ allowed: false, reason: "edits_off", created_by_agent: true, edits_on: false }, false)).toEqual({ refusal: null, handOver: false, editsOn: false })
    expect(agentAccessAdvice({ allowed: true, created_by_agent: true, edits_on: true }, false)).toEqual({ refusal: null, handOver: false, editsOn: true })
    expect(agentAccessAdvice({ allowed: true, edits_on: true }, false).editsOn).toBeUndefined()
  })
})
