import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"

const m = vi.hoisted(() => ({ send: vi.fn(), on: new Map<string, (event: { payload?: Record<string, unknown> }) => void>() }))
vi.mock("@/lib/api-fetch", async original => ({ ...await original<typeof import("@/lib/api-fetch")>(), apiFetch: m.send }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "u1" } } }) }))
vi.mock("@/hooks/use-realtime", () => ({ useRealtimeEventSafe: (type: string, fn: () => void) => { m.on.set(type, fn) } }))
vi.mock("../../chat-agent-context", () => ({ useChatAgent: () => ({ crewId: "crew", slug: "sales" }) }))

import { SheetPanelProvider, type SheetPanelValue } from "../../artifact-context/sheet/sheet-panel-context"
import { noteLiveRun, takeLiveRun } from "../thread/live-runs"
import { runFiles, V5RunFiles } from "../thread/v5-run-files"

const row = (name: string, extra: object = {}) => ({ path: `crew/sales/runs/run1/${name}`, name: name.split("/").at(-1), size: 7200, is_dir: false, mod_time: "2026-12-23T09:00:00Z", ...extra })
const list = (...names: string[]) => Response.json(names.map(name => row(name)))
const stored = () => Response.json({ id: "att1", filename: "overview.xlsx", size_bytes: 7200, content_type: "application/x", path: "attachments/overview.xlsx" }, { status: 201 })
const mount = (props: Partial<React.ComponentProps<typeof V5RunFiles>> = {}) => {
  const onOpenDocument = vi.fn(), onPreview = vi.fn()
  render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retryDelay: 1 } } })}>
    <V5RunFiles agentId="a1" workspaceId="w1" chatId="c1" runId="run1" onOpenDocument={onOpenDocument} onPreview={onPreview} fallback={<p>fallback</p>} {...props} />
  </QueryClientProvider>)
  return { onOpenDocument, onPreview }
}

beforeEach(() => { vi.stubGlobal("IntersectionObserver", undefined) })
afterEach(() => { cleanup(); vi.resetAllMocks(); vi.unstubAllGlobals(); m.on.clear() })

it("opens a workbook the agent made with one click, as the chat's own copy", async () => {
  m.send.mockResolvedValueOnce(list("overview.xlsx")).mockResolvedValueOnce(new Response("PK")).mockResolvedValueOnce(stored())
  const { onOpenDocument, onPreview } = mount()
  const button = await screen.findByRole("button", { name: "Open overview.xlsx" })
  expect(button).toHaveTextContent("Sheet · 7 KB")
  fireEvent.click(button); fireEvent.click(button)
  await waitFor(() => expect(onOpenDocument).toHaveBeenCalledOnce())
  expect(onOpenDocument).toHaveBeenCalledWith(expect.objectContaining({ id: "att1", chatId: "c1", filename: "overview.xlsx" }))
  expect(onPreview).not.toHaveBeenCalled()
  expect(m.send.mock.calls.map(([url]) => url)).toEqual([
    "/api/v1/agents/a1/files?workspace_id=w1&recursive=true&subdir=runs%2Frun1",
    "/api/v1/agents/a1/files/download?workspace_id=w1&path=crew%2Fsales%2Fruns%2Frun1%2Foverview.xlsx",
    "/api/v1/agents/a1/chats/c1/attachments?workspace_id=w1",
  ])
  const form = m.send.mock.calls[2][1].body as FormData
  expect(form.get("share")).toBe("chat")
  expect((form.get("file") as File).name).toBe("overview.xlsx")
})

it.each(["offer.docx", "plan.dxf", "logo.figcraft", "deck.pptx", "quote.pdf"])("opens %s in its application", async name => {
  m.send.mockResolvedValueOnce(list(name)).mockResolvedValueOnce(new Response("x")).mockResolvedValueOnce(stored())
  const { onOpenDocument } = mount()
  fireEvent.click(await screen.findByRole("button", { name: `Open ${name}` }))
  await waitFor(() => expect(onOpenDocument).toHaveBeenCalledOnce())
})

it("previews a web page and only downloads what nothing here opens", async () => {
  m.send.mockResolvedValueOnce(list("report.html", "build.py"))
  const { onPreview, onOpenDocument } = mount()
  fireEvent.click(await screen.findByRole("button", { name: "Open report.html" }))
  expect(onPreview).toHaveBeenCalledWith("crew/sales/runs/run1/report.html")
  expect(onOpenDocument).not.toHaveBeenCalled()
  expect(screen.queryByRole("button", { name: "Open build.py" })).toBeNull()
  expect(screen.getByRole("link", { name: "Download build.py" })).toBeInTheDocument()
})

it("says why a file did not open and lets the person try again", async () => {
  m.send.mockResolvedValueOnce(list("overview.xlsx")).mockResolvedValueOnce(new Response("PK"))
    .mockResolvedValueOnce(Response.json({ error: "The file is too large." }, { status: 413 }))
    .mockResolvedValueOnce(new Response("PK")).mockResolvedValueOnce(stored())
  const { onOpenDocument } = mount()
  fireEvent.click(await screen.findByRole("button", { name: "Open overview.xlsx" }))
  expect(await screen.findByRole("alert")).toHaveTextContent("It couldn’t be opened: The file is too large.")
  fireEvent.click(screen.getByRole("button", { name: "Open overview.xlsx" }))
  await waitFor(() => expect(onOpenDocument).toHaveBeenCalledOnce())
  expect(screen.queryByRole("alert")).toBeNull()
})

it("shows a file saved after the reply was drawn, and only this run's", async () => {
  m.send.mockResolvedValueOnce(Response.json(null)).mockResolvedValueOnce(list("overview.xlsx"))
  mount()
  await waitFor(() => expect(m.send).toHaveBeenCalledOnce())
  expect(screen.getByText("fallback")).toBeInTheDocument()
  act(() => m.on.get("file.event")!({ payload: { agent: "sales", path: "sales/runs/other/overview.xlsx" } }))
  act(() => m.on.get("file.event")!({ payload: { agent: "sales", path: "sales/runs/run1/overview.xlsx" } }))
  expect(await screen.findByRole("button", { name: "Open overview.xlsx" }, { timeout: 3000 })).toBeInTheDocument()
  expect(m.send).toHaveBeenCalledTimes(2)
  expect(screen.queryByText("fallback")).toBeNull()
})

it("keeps the reply as it was when the files cannot be read", async () => {
  m.send.mockImplementation(async () => new Response(null, { status: 503 }))
  mount()
  await waitFor(() => expect(m.send).toHaveBeenCalledTimes(2))
  expect(screen.getByText("fallback")).toBeInTheDocument()
  expect(screen.queryByRole("alert")).toBeNull()
})

it("lists documents first, four at a time", async () => {
  m.send.mockResolvedValueOnce(list("a.py", "b.csv", "c.html", "d.md", "z.xlsx"))
  mount()
  await screen.findByRole("button", { name: "Open z.xlsx" })
  expect(screen.getAllByRole("link").map(link => link.getAttribute("aria-label"))).toEqual(["Download z.xlsx", "Download b.csv", "Download c.html", "Download a.py"])
  fireEvent.click(screen.getByRole("button", { name: "Show all 5 files" }))
  expect(screen.getAllByRole("link")).toHaveLength(5)
})

it("never lists prompts, hidden folders, other runs, folders or images", () => {
  const rows = [row("AGENTS.md"), row(".claude/skills/x.md"), row(".env"), row("chart.png"), row("sub", { is_dir: true }), row("../run2/x.xlsx"),
    { ...row("x.xlsx"), path: "crew/sales/runs/run2/x.xlsx" }, { ...row("x.xlsx"), path: "crew/sales/attachments/c1/x.xlsx" }, null, row("sub/ok.xlsx")]
  expect(runFiles(rows, "run1", "crew", "sales").map(file => file.name)).toEqual(["ok.xlsx"])
  expect(runFiles(rows, "../run1", "crew", "sales")).toEqual([])
  expect(runFiles(null, "run1", "crew", "sales")).toEqual([])
})

const beside = (mayOpenByItself: () => boolean) => {
  const onOpenDocument = vi.fn()
  render(<QueryClientProvider client={new QueryClient()}>
    <SheetPanelProvider value={{ mayOpenByItself } as unknown as SheetPanelValue}>
      <V5RunFiles agentId="a1" workspaceId="w1" chatId="c1" runId="run1" onOpenDocument={onOpenDocument} />
    </SheetPanelProvider>
  </QueryClientProvider>)
  return onOpenDocument
}

it("opens the first file of a reply written just now by itself, once", async () => {
  noteLiveRun("run1")
  m.send.mockResolvedValueOnce(list("offer.docx", "plan.dxf")).mockResolvedValueOnce(new Response("x")).mockResolvedValueOnce(stored())
  const opened = beside(() => true)
  await waitFor(() => expect(opened).toHaveBeenCalledOnce())
  expect(m.send.mock.calls[1][0]).toContain("offer.docx")
  expect(takeLiveRun("run1")).toBe(false)
})

it("opens nothing by itself from history or over unsaved work", async () => {
  m.send.mockImplementation(async () => list("offer.docx"))
  beside(() => true)
  await screen.findByRole("button", { name: "Open offer.docx" })
  cleanup()
  noteLiveRun("run1")
  beside(() => false)
  await screen.findByRole("button", { name: "Open offer.docx" })
  expect(m.send.mock.calls.every(([url]) => !String(url).includes("download"))).toBe(true)
})

it("rechecks the panel after the asynchronous copy before opening a result", async () => {
  noteLiveRun("run1")
  m.send.mockResolvedValueOnce(list("offer.docx")).mockResolvedValueOnce(new Response("x")).mockResolvedValueOnce(stored())
  const empty = vi.fn().mockReturnValueOnce(true).mockReturnValue(false)
  const opened = beside(empty)
  await waitFor(() => expect(m.send).toHaveBeenCalledTimes(3))
  await waitFor(() => expect(empty).toHaveBeenCalledTimes(2))
  expect(opened).not.toHaveBeenCalled()
  expect(screen.getByRole("button", { name: "Open offer.docx" })).toBeEnabled()
})
