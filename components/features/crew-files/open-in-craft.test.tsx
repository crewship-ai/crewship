import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { act, cleanup, fireEvent, render, renderHook, screen, waitFor } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"
import { observeUploadLimit } from "@/lib/upload-limit"
import { useWorkbookImporter } from "@/components/features/chat/artifact-context/sheet/use-workbook-importer"
import OpenInGridCraft, { ChatDocumentOpener, WorkbookOpener } from "./open-in-craft"

const m = vi.hoisted(() => ({ send: vi.fn(), push: vi.fn(), fail: vi.fn(), allowed: true, native: true, workbook: true }))
vi.mock("next/navigation", () => ({ useRouter: () => ({ push: m.push }) }))
vi.mock("@/hooks/use-documents-availability", () => ({ useDocumentsAvailability: () => ({ gridcraftNative: m.native, gridcraftWorkbook: m.workbook, wordcraftNative: m.native, craftFiles: {} }) }))
vi.mock("@/hooks/use-page-creation-access", () => ({ usePageCreationAccess: () => m.allowed }))
vi.mock("@/lib/api-fetch", async original => ({ ...await original<typeof import("@/lib/api-fetch")>(), apiFetch: m.send }))

const limit = (mib: number) => observeUploadLimit(new Response(null, { headers: { "X-Crewship-Upload-Limit-MiB": String(mib) } }))
const token = "b".repeat(64)
const created = () => Response.json({ id: "page" }, { status: 201 })
const initialized = () => Response.json({ page_id: "page", application_id: "gridcraft", version: "1", session_token: token, generation: "7" }, { status: 201 })
const download = () => new Response(new Uint8Array([80, 75, 3, 4, 0, 255]))
const wrapper = ({ children }: { children: React.ReactNode }) => <QueryClientProvider client={new QueryClient()}>{children}</QueryClientProvider>
const mount = (chatId?: string) => render(<OpenInGridCraft workspaceId="ws" chatId={chatId} download="/download" name="Budget.xlsm" className="" fail={m.fail} />, { wrapper })
const click = () => fireEvent.click(screen.getByRole("button", { name: "Open in GridCraft" }))

afterEach(() => {
  cleanup()
  limit(80)
  m.allowed = m.native = m.workbook = true
  vi.resetAllMocks()
})

it.each(["allowed", "native", "workbook"] as const)("requires %s before offering an import", key => {
  m[key] = false
  mount()
  expect(screen.queryByRole("button")).toBeNull()
  expect(m.send).not.toHaveBeenCalled()
})

it("creates one empty Page, initializes the original XLSM and releases only its issued lease before navigation", async () => {
  m.send.mockResolvedValueOnce(download()).mockResolvedValueOnce(created()).mockResolvedValueOnce(initialized()).mockResolvedValueOnce(Response.json({}))
  mount()
  click()
  click()
  await waitFor(() => expect(m.push).toHaveBeenCalledWith("/pages/craft/editor?page_id=page&workspace_id=ws"))
  expect(m.send.mock.calls.map(([url]) => url)).toEqual([
    "/download", "/api/v1/pages?workspace_id=ws",
    "/api/v1/pages/%40page/craft/initialize?workspace_id=ws", "/api/v1/pages/%40page/craft/lease/release?workspace_id=ws",
  ])
  const [, [, create], [, init], [, release]] = m.send.mock.calls
  expect(create.method).toBe("POST")
  expect(JSON.parse(create.body)).toEqual({ name: "Budget", slug: expect.stringMatching(/^budget-/), panels: [], allow_empty: true })
  expect(init.body).toBeInstanceOf(File)
  expect(init.body.name).toBe("Budget.xlsm")
  expect(new Uint8Array(await init.body.arrayBuffer())).toEqual(new Uint8Array([80, 75, 3, 4, 0, 255]))
  expect(init).toMatchObject({ method: "POST", redirect: "error", skipRefresh: true, headers: { "Content-Type": "application/octet-stream" } })
  expect(init.headers["X-Craft-Chat"]).toBeUndefined()
  expect(release.headers["X-Craft-Session"]).toBe(token)
  expect(JSON.parse(release.body)).toEqual({ generation: "7" })
  expect(m.fail).not.toHaveBeenCalled()
})

it("checks the live limit before creating a Page and passes the File and chat binding directly", async () => {
  const { result } = renderHook(() => useWorkbookImporter("ws"), { wrapper })
  const file = new File(["PK"], "Budget.xlsm")
  Object.defineProperty(file, "size", { value: 81 * 1024 * 1024 })
  limit(80)
  await expect(result.current!("chat", file)).rejects.toThrow("80 MiB")
  expect(m.send).not.toHaveBeenCalled()
  limit(128)
  m.send.mockResolvedValueOnce(created()).mockResolvedValueOnce(initialized()).mockResolvedValueOnce(Response.json({}))
  await act(async () => { await expect(result.current!("chat", file)).resolves.toBe("page") })
  const [, init] = m.send.mock.calls[1]
  expect(init.body).toBe(file)
  expect(init.headers["X-Craft-Chat"]).toBe("chat")
})

it("does not create another Page or repeat an unconfirmed initialization", async () => {
  m.send.mockResolvedValueOnce(download()).mockResolvedValueOnce(created()).mockRejectedValueOnce(new Error("lost answer")).mockResolvedValueOnce(download())
  mount()
  click()
  await waitFor(() => expect(m.fail).toHaveBeenCalledTimes(1))
  click()
  await waitFor(() => expect(m.fail).toHaveBeenCalledTimes(2))
  expect(m.send.mock.calls.map(([url]) => url)).toEqual(["/download", "/api/v1/pages?workspace_id=ws", "/api/v1/pages/%40page/craft/initialize?workspace_id=ws", "/download"])
  expect(m.push).not.toHaveBeenCalled()
})

it.each([new Response(null, { status: 403 }), new Response("wrong format"), new Response(null, { headers: { "Content-Length": String(81 << 20) } })])("does not leave an empty Page when a download is refused, invalid or oversized", async response => {
  m.send.mockResolvedValueOnce(response)
  mount()
  click()
  await waitFor(() => expect(m.fail).toHaveBeenCalledOnce())
  expect(m.send).toHaveBeenCalledOnce()
  expect(m.push).not.toHaveBeenCalled()
})

it("in the chat's file panel, opens the agent's workbook beside the chat instead of offering only a download", async () => {
  m.send.mockResolvedValueOnce(download()).mockResolvedValueOnce(created()).mockResolvedValueOnce(initialized()).mockResolvedValueOnce(Response.json({}))
  const onOpen = vi.fn()
  render(<WorkbookOpener workspaceId="ws" chatId="chat-1" download="/download" name="report.xlsx" onOpen={onOpen} fallback={<p>Download it</p>} />, { wrapper })
  expect(screen.queryByText("Download it")).toBeNull()
  fireEvent.click(screen.getByRole("button", { name: "Open as a Sheet" }))
  await waitFor(() => expect(onOpen).toHaveBeenCalledExactlyOnceWith("page"))
  expect(m.push).not.toHaveBeenCalled()
  expect(m.send.mock.calls[2][1].headers["X-Craft-Chat"]).toBe("chat-1")
})

it("says why the workbook did not open and lets the person try again", async () => {
  m.send.mockResolvedValueOnce(new Response(null, { status: 404 }))
  render(<WorkbookOpener workspaceId="ws" download="/download" name="report.xlsx" onOpen={vi.fn()} fallback={null} />, { wrapper })
  fireEvent.click(screen.getByRole("button", { name: "Open as a Sheet" }))
  expect((await screen.findByRole("alert")).textContent).toContain("could not be downloaded")
  expect(screen.getByRole("button", { name: "Open as a Sheet" })).toHaveProperty("disabled", false)
})

it("keeps the usual preview where no Sheet can be made", () => {
  m.native = false
  render(<WorkbookOpener workspaceId="ws" download="/download" name="report.xlsx" fallback={<p>Download it</p>} />, { wrapper })
  expect(screen.getByText("Download it")).toBeTruthy()
  expect(screen.queryByRole("button")).toBeNull()
})

const word = (onAttached = vi.fn(), name = "Offer.docx") => {
  render(<ChatDocumentOpener workspaceId="ws" agentId="alex" chatId="chat-1" download="/download" name={name} onAttached={onAttached} fallback={<p>Download it</p>} />, { wrapper })
  return onAttached
}

it("attaches a copy of the agent's Word file to this chat only and opens it there", async () => {
  m.send.mockResolvedValueOnce(download()).mockResolvedValueOnce(Response.json({ id: "att-1", filename: "Offer.docx", storage: "blob" }, { status: 201 }))
  const onAttached = word()
  fireEvent.click(screen.getByRole("button", { name: "Open in Word" }))
  await waitFor(() => expect(onAttached).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ id: "att-1", chatId: "chat-1", filename: "Offer.docx" })))
  const [url, init] = m.send.mock.calls[1]
  expect(url).toBe("/api/v1/agents/alex/chats/chat-1/attachments?workspace_id=ws")
  expect(init.body.get("share")).toBe("chat")
  expect(init.body.get("file").name).toBe("Offer.docx")
})

it("says the server's reason when the copy is refused", async () => {
  m.send.mockResolvedValueOnce(download()).mockResolvedValueOnce(Response.json({ error: "The file is too large." }, { status: 413 }))
  const onAttached = word()
  fireEvent.click(screen.getByRole("button", { name: "Open in Word" }))
  expect((await screen.findByRole("alert")).textContent).toContain("The file is too large.")
  expect(onAttached).not.toHaveBeenCalled()
})

it("keeps the usual preview for a drawing while CAD is not available", () => {
  word(vi.fn(), "plan.dxf")
  expect(screen.getByText("Download it")).toBeTruthy()
})
