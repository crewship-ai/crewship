import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { toPageView, type PageView, type WirePage } from "@/hooks/use-pages"
import type { PageFolderView } from "@/hooks/use-page-folders"
import { artifactKind, type ArtifactCapabilities } from "@/components/features/chat/artifact-context/new-artifact/artifact-kinds"

const m = vi.hoisted(() => ({
  fetch: vi.fn(), push: vi.fn(), addPage: vi.fn(), wordCreate: vi.fn(), upload: vi.fn(), createWorkbook: vi.fn(), discard: vi.fn(), emptyPage: null as { id: string; slug: string } | null,
  caps: {} as ArtifactCapabilities, gridcraft: true, docData: true, commands: false, wordFormat: "native" as string, pages: [] as PageView[], folders: [] as PageFolderView[],
}))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: m.fetch, broadcastSessionExpired: vi.fn() }))
vi.mock("next/navigation", () => ({ useRouter: () => ({ push: m.push }) }))
vi.mock("@/components/features/chat/artifact-context/new-artifact/use-artifact-capabilities", () => ({ useArtifactCapabilities: () => m.caps }))
vi.mock("@/hooks/use-pages", async importOriginal => ({ ...(await importOriginal<typeof import("@/hooks/use-pages")>()), usePages: () => ({ pages: m.pages, loading: false, error: null, refresh: vi.fn() }) }))
vi.mock("@/hooks/use-page-folders", async importOriginal => ({
  ...(await importOriginal<typeof import("@/hooks/use-page-folders")>()),
  usePageFolders: () => ({ folders: m.folders, loading: false, error: null, supported: true, refresh: vi.fn(), reread: vi.fn() }),
  usePageFolderMutations: () => ({ addPage: { mutateAsync: m.addPage } }),
}))
vi.mock("@/components/features/pages/use-word-document-creation", () => ({
  useWordDocumentCreation: () => ({ allowed: true, formatAvailable: true, wordFormat: m.wordFormat, wordFormatAvailable: true, availability: { gridcraftNative: m.gridcraft, data: m.docData, wordcraftCommands: m.commands }, frozen: false, retrying: false, emptyPage: m.emptyPage, discardEmptyPage: m.discard, create: { mutateAsync: m.wordCreate, isPending: false } }),
}))
vi.mock("@/lib/workbooks/create", () => ({ createWorkbook: m.createWorkbook }))
vi.mock("@/lib/mooring/native-document-client", async () => ({ ...await vi.importActual("@/lib/mooring/native-document-client"), initializeNativeWorkbook: m.upload }))

import { NewArtifactDialog } from "../new-artifact-dialog"

const ALL: ArtifactCapabilities = { projects: true, dashboards: true, slides: true, documents: true, sheets: true, pages: true, craftFiles: { pdfcraft: true, cadcraft: true, figcraft: true, deckcraft: true } }
const folder = (slug: string, name: string, over: Partial<PageFolderView> = {}): PageFolderView => ({
  id: slug, slug, name, icon: null, color: null, ownerRef: "crew/sales", ownerLabel: "Sales", pageCount: 0, aclVersion: 3, shared: "crews", createdAt: null, updatedAt: null, ...over,
})
const page = (over: Partial<WirePage>) => toPageView({ id: over.slug, owner: "user/u1", reach: ["owner"], ...over } as WirePage)
const response = (value: unknown, status = 200) => Promise.resolve({ ok: status < 400, status, json: async () => value })

beforeEach(() => {
  m.caps = { ...ALL }
  m.gridcraft = true
  m.docData = true
  m.commands = false
  m.wordFormat = "native"
  m.pages = []
  m.folders = [folder("sales", "Sales"), folder("board", "Board", { canAcceptPages: false })]
  m.emptyPage = null
  for (const f of [m.fetch, m.push, m.addPage, m.wordCreate, m.createWorkbook, m.discard]) f.mockReset()
})
afterEach(() => { cleanup(); vi.restoreAllMocks() })

/** Docs and Design are parked: nothing offers them. Their creation code stays, so it stays tested. */
const unpark = (key: "docs" | "design", live: (c: ArtifactCapabilities) => boolean) => vi.spyOn(artifactKind(key), "live").mockImplementation(live)

function mount(props: Partial<React.ComponentProps<typeof NewArtifactDialog>> = {}) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } })
  const onCreated = vi.fn(), onOpenChange = vi.fn()
  render(<QueryClientProvider client={client}><NewArtifactDialog workspaceId="ws1" open onOpenChange={onOpenChange} onCreated={onCreated} {...props} /></QueryClientProvider>)
  return { onCreated, onOpenChange }
}
const kinds = () => within(screen.getByRole("group", { name: "Kind" })).getAllByRole("button")
const name = (value: string) => fireEvent.change(screen.getByLabelText(/^Name/), { target: { value } })
/** An App of panels starts empty; it is one of the ways to start an App. */
const emptyApp = () => fireEvent.click(screen.getByRole("radio", { name: "Empty, with panels" }))
const create = () => screen.getByRole("button", { name: /^Create/ })

it("shows a thumbnail for every creatable kind, a Coming line for the rest, and no search under twelve kinds", () => {
  mount()
  expect(kinds().map(b => b.getAttribute("data-kind"))).toEqual(["project", "word", "sheet", "pdf", "cad", "fig", "presentation"])
  expect(screen.queryByText(/Coming:/)).toBeNull()
  expect(screen.queryByRole("searchbox")).toBeNull()
  expect(kinds()[0]).toHaveAttribute("aria-pressed", "true")
})

it("leaves out kinds the workspace cannot create", () => {
  m.caps = { ...ALL, projects: false, sheets: false, slides: false, craftFiles: { pdfcraft: true } }
  mount()
  expect(kinds().map(b => b.getAttribute("data-kind"))).toEqual(["page", "word", "pdf"])
  expect(screen.getByText(/Coming:/)).toHaveTextContent("Coming: Sheet")
})

it("defaults to the requested kind and folder, and says who can open it", () => {
  mount({ defaultKind: "word", defaultFolderSlug: "sales" })
  expect(screen.getByRole("button", { name: /Word document/ })).toHaveAttribute("aria-pressed", "true")
  expect(screen.getByLabelText("Folder")).toHaveValue("sales")
  expect(screen.getByText(/Who can open/)).toHaveTextContent("People with access to Sales")
  fireEvent.change(screen.getByLabelText("Folder"), { target: { value: "" } })
  expect(screen.getByText(/Who can open/)).toHaveTextContent("You, and workspace owners and admins. Others only after you share it.")
})

it("disables folders the caller cannot file into", () => {
  mount({ defaultKind: "page", defaultFolderSlug: "board" })
  expect(screen.getByRole("option", { name: /Board · view only/ })).toBeDisabled()
  expect(screen.getByLabelText("Folder")).toHaveValue("")
})

it("creates a blank Word document through the shared document creation, then files it", async () => {
  m.wordCreate.mockResolvedValue({ slug: "partner-brief", pagesVersion: 0 })
  m.addPage.mockResolvedValue(null)
  const { onCreated } = mount({ defaultKind: "word", defaultFolderSlug: "sales" })
  expect(screen.getByRole("radio", { name: "Blank" })).toHaveAttribute("aria-checked", "true")
  expect(create()).toBeDisabled()
  name("Partner brief")
  fireEvent.click(create())
  await waitFor(() => expect(onCreated).toHaveBeenCalledWith("partner-brief"))
  expect(m.wordCreate).toHaveBeenCalledWith({ name: "Partner brief", slug: "partner-brief", format: "native" })
  expect(m.addPage).toHaveBeenCalledWith({ folder: "sales", page: "partner-brief", pagesVersion: 0, aclVersion: 3 })
  expect(m.fetch).not.toHaveBeenCalled()
})

it("creates an empty Page with allow_empty and puts it in the chosen folder", async () => {
  m.fetch.mockImplementation(() => response({ id: "p1", slug: "overdue-invoices", pages_version: 0 }, 201))
  m.addPage.mockResolvedValue(null)
  const { onCreated } = mount({ defaultKind: "project" })
  emptyApp()
  fireEvent.change(screen.getByLabelText("Folder"), { target: { value: "sales" } })
  name("Overdue invoices")
  fireEvent.click(create())
  await waitFor(() => expect(onCreated).toHaveBeenCalledWith("overdue-invoices", "p1"))
  const [url, init] = m.fetch.mock.calls[0]
  expect(url).toBe("/api/v1/pages?workspace_id=ws1")
  expect(JSON.parse(init.body)).toEqual({ name: "Overdue invoices", slug: "overdue-invoices", panels: [], allow_empty: true })
  expect(m.addPage).toHaveBeenCalledWith({ folder: "sales", page: "overdue-invoices", pagesVersion: 0, aclVersion: 3 })
})

it("does not file an unfiled Page and shows the server's refusal inline", async () => {
  m.fetch.mockImplementation(() => response({ error: "slug already taken" }, 409))
  const { onCreated } = mount({ defaultKind: "project" })
  emptyApp()
  name("Overdue invoices")
  fireEvent.click(create())
  expect(await screen.findByRole("alert")).toHaveTextContent("slug already taken")
  expect(onCreated).not.toHaveBeenCalled()
  expect(m.addPage).not.toHaveBeenCalled()
})

it("shows the page limit sentence, with the limit, when a Design or Page is refused at the cap", async () => {
  const sentence = "This workspace has reached its page limit: it holds 100 pages and the limit is 100. Nothing was created."
  for (const kind of ["design", "project"] as const) {
    cleanup()
    m.caps = { ...ALL, designs: true }; unpark("design", c => c.designs === true)
    m.fetch.mockReset()
    m.fetch.mockImplementation(() => response({ error: sentence, message: sentence, code: "pages_limit", kind: "cap", rejected: true, detail: { pages_existing: 100, pages_limit: 100 } }, 422))
    const { onCreated } = mount({ defaultKind: kind })
    if (kind === "project") emptyApp()
    name("Checkout")
    fireEvent.click(create())
    const alert = await screen.findByRole("alert")
    expect(alert).toHaveTextContent("reached its page limit")
    expect(alert).toHaveTextContent("the limit is 100")
    expect(alert).not.toHaveTextContent(/capacity|quota|history/i)
    expect(onCreated).not.toHaveBeenCalled()
  }
})

it("shows unfiled access when the folder refuses the new Page with 403", async () => {
  m.fetch.mockImplementation(() => response({ id: "p1", slug: "monitor", pages_version: 0 }, 201))
  m.addPage.mockRejectedValueOnce(Object.assign(new Error("Forbidden"), { status: 403 }))
  mount({ defaultKind: "project", defaultFolderSlug: "sales" })
  emptyApp()
  name("Monitor")
  expect(screen.getByText("in Sales")).toBeInTheDocument()
  expect(screen.getByText(/Who can open/)).toHaveTextContent("People with access to Sales")
  fireEvent.click(create())
  expect(await screen.findByRole("alert")).toHaveTextContent("not put in Sales: Forbidden")
  expect(screen.queryByText("in Sales")).toBeNull()
  expect(screen.getByText(/Who can open/)).toHaveTextContent("You, and workspace owners and admins. Others only after you share it.")
})

it("keeps a created Page when filing fails and offers to open it", async () => {
  m.fetch.mockImplementation(() => response({ id: "p1", slug: "monitor", pages_version: 0 }, 201))
  m.addPage.mockRejectedValue(new Error("folder changed"))
  const { onCreated } = mount({ defaultKind: "project", defaultFolderSlug: "sales" })
  emptyApp()
  name("Monitor")
  fireEvent.click(create())
  expect(await screen.findByRole("alert")).toHaveTextContent("Monitor was created but not put in Sales: folder changed")
  expect(onCreated).not.toHaveBeenCalled()
  fireEvent.click(screen.getByRole("button", { name: "Open it" }))
  expect(onCreated).toHaveBeenCalledWith("monitor", "p1")
  expect(m.fetch).toHaveBeenCalledTimes(1)
})

it("creates a native Sheet through the shared creation with the sheet format", async () => {
  m.wordCreate.mockResolvedValue({ slug: "price-model", pagesVersion: 0, nativePageId: "w1" })
  const { onCreated } = mount({ defaultKind: "sheet" })
  name("Price model")
  fireEvent.click(create())
  // With its ID it opens at /artifacts/<id> at once, never first by slug (#4902).
  await waitFor(() => expect(onCreated).toHaveBeenCalledWith("price-model", "w1"))
  expect(m.wordCreate).toHaveBeenCalledWith({ name: "Price model", slug: "price-model", format: "sheet" })
  expect(m.createWorkbook).not.toHaveBeenCalled()
})

it("keeps Sheet disabled while the profile is not confirmed", () => {
  m.gridcraft = false
  mount({ defaultKind: "sheet" })
  name("Price model")
  expect(create()).toBeDisabled()
})

it("warns about the same name and kind in the folder and opens the existing one", () => {
  m.pages = [
    { ...page({ slug: "brief", name: "Partner Brief", artifact_kind: "word", has_document: true, folder: { slug: "sales", name: "Sales" } }), immutablePageId: "page-real-brief" },
    page({ slug: "brief-sheet", name: "Partner brief", has_workbook: true, folder: { slug: "sales", name: "Sales" } }),
  ]
  expect(m.pages[0]).toMatchObject({ id: "brief", immutablePageId: "page-real-brief" })
  const { onCreated, onOpenChange } = mount({ defaultKind: "word", defaultFolderSlug: "sales" })
  name("partner brief")
  expect(screen.getByText(/already exists here/)).toHaveTextContent("Partner Brief already exists here")
  fireEvent.click(screen.getByRole("button", { name: "Open it" }))
  expect(onCreated).toHaveBeenCalledWith("brief", "page-real-brief")
  expect(onOpenChange).toHaveBeenCalledWith(false)
  cleanup()
  mount({ defaultKind: "word" })
  name("partner brief")
  expect(screen.queryByText(/already exists here/)).toBeNull()
})

it("hands agent kinds to chat as an unsent draft with Describe it", () => {
  const { onOpenChange } = mount({ defaultKind: "project" })
  expect(screen.getByRole("radiogroup", { name: "Start with" })).toBeInTheDocument()
  expect(screen.getByRole("radio", { name: "Describe it" })).toHaveAttribute("aria-checked", "true")
  expect(screen.queryByRole("radio", { name: "Blank" })).toBeNull()
  name("Pricing site")
  fireEvent.change(screen.getByLabelText(/What should it contain/), { target: { value: "plans, compare, FAQ" } })
  fireEvent.click(screen.getByRole("button", { name: "Continue in chat" }))
  expect(m.push).toHaveBeenCalledTimes(1)
  const url = new URL(m.push.mock.calls[0][0], "http://x")
  expect(url.pathname).toBe("/chat")
  expect(url.searchParams.get("draft")).toBe("1")
  expect(url.searchParams.get("prompt")).toBe('Create an app "Pricing site": plans, compare, FAQ')
  expect(onOpenChange).toHaveBeenCalledWith(false)
  expect(m.fetch).not.toHaveBeenCalled()
})

it("seeds the chat draft from an agent template", () => {
  mount({ defaultKind: "project" })
  fireEvent.click(screen.getByRole("radio", { name: "From template" }))
  fireEvent.click(screen.getByRole("button", { name: "Support SLA" }))
  fireEvent.click(screen.getByRole("button", { name: "Continue in chat" }))
  expect(new URL(m.push.mock.calls[0][0], "http://x").searchParams.get("prompt")).toBe("Create an app with live data from the Support SLA template")
  cleanup()
  // Without live data on the server, no template promises it.
  m.caps = { ...ALL, dashboards: false }
  mount({ defaultKind: "project" })
  fireEvent.click(screen.getByRole("radio", { name: "From template" }))
  expect(screen.getByRole("button", { name: "Pricing site" })).toBeInTheDocument()
  expect(screen.queryByRole("button", { name: "Support SLA" })).toBeNull()
})

it("makes a garden page at once, in the language picked, and files it", async () => {
  m.fetch.mockReturnValue(response({ page_id: "p1", slug: "novakova-zahrada", version: 1, url: "/artifacts/p1" }, 201))
  m.addPage.mockResolvedValue(null)
  const { onCreated } = mount({ defaultKind: "project", defaultFolderSlug: "sales" })
  fireEvent.click(screen.getByRole("radio", { name: "From template" }))
  fireEvent.click(screen.getByRole("button", { name: "Garden project" }))
  expect(screen.getByRole("button", { name: "Create app" })).toBeDisabled()
  name("Novákova zahrada")
  fireEvent.change(screen.getByLabelText("Language of the page"), { target: { value: "cs" } })
  fireEvent.click(screen.getByRole("button", { name: "Create app" }))
  await waitFor(() => expect(onCreated).toHaveBeenCalledWith("novakova-zahrada", "p1"))
  expect(m.fetch).toHaveBeenCalledTimes(1)
  expect(m.fetch.mock.calls[0][0]).toBe("/api/v1/pages/artifacts?workspace_id=ws1")
  expect(JSON.parse(m.fetch.mock.calls[0][1].body)).toEqual({ name: "Novákova zahrada", slug: "novakova-zahrada", template: "garden", language: "cs", time_zone: Intl.DateTimeFormat().resolvedOptions().timeZone })
  expect(m.addPage).toHaveBeenCalledWith({ folder: "sales", page: "novakova-zahrada", pagesVersion: 0, aclVersion: 3 })
  expect(m.push).not.toHaveBeenCalled()
})

it("keeps a garden page that was not confirmed, and never repeats it or sends it to chat", async () => {
  m.fetch.mockRejectedValue(new Error("Connection lost"))
  mount({ defaultKind: "project" })
  fireEvent.click(screen.getByRole("radio", { name: "From template" }))
  fireEvent.click(screen.getByRole("button", { name: "Garden project" }))
  name("Novak garden")
  fireEvent.click(screen.getByRole("button", { name: "Create app" }))
  expect(await screen.findByText("Connection lost")).toBeInTheDocument()
  m.caps = { ...ALL, dashboards: false }
  fireEvent.click(screen.getByRole("button", { name: "Create app" }))
  expect(await screen.findByText(/Check the library before starting again/)).toBeInTheDocument()
  expect(m.fetch).toHaveBeenCalledTimes(1)
  expect(m.push).not.toHaveBeenCalled()
})

it("offers the garden page only with live data", () => {
  m.caps = { ...ALL, dashboards: false }
  mount({ defaultKind: "project" })
  fireEvent.click(screen.getByRole("radio", { name: "From template" }))
  expect(screen.queryByRole("button", { name: "Garden project" })).toBeNull()
})

it("offers .xlsx upload for a Sheet, asks for the file, and keeps the button off without one", () => {
  mount({ defaultKind: "sheet" })
  const upload = screen.getByRole("radio", { name: /Upload \.xlsx/ })
  expect(upload).toBeEnabled()
  fireEvent.click(upload)
  expect(screen.getByLabelText("Workbook")).toBeTruthy()
  expect(screen.getByRole("button", { name: "Upload and open" })).toBeDisabled()
})

it("after a refused import it offers to delete the empty Sheet, and only then", async () => {
  m.wordCreate.mockRejectedValue(new Error("This file is not a readable .xlsx workbook."))
  m.discard.mockRejectedValueOnce(new Error("Deletion not confirmed. Check the library.")).mockResolvedValue(undefined)
  mount({ defaultKind: "sheet" })
  fireEvent.click(screen.getByRole("radio", { name: /Upload \.xlsx/ }))
  // Nothing was created yet: no offer.
  expect(screen.queryByRole("button", { name: "Delete the empty Sheet" })).toBeNull()
  const file = new File([new Uint8Array([1, 2, 3])], "plan.xlsx")
  fireEvent.change(screen.getByLabelText("Workbook"), { target: { files: [file] } })
  expect(screen.getByLabelText(/^Name/)).toHaveValue("plan")
  m.emptyPage = { id: "pg_1", slug: "plan" }
  fireEvent.click(screen.getByRole("button", { name: "Upload and open" }))
  await waitFor(() => expect(screen.getByText(/not a readable \.xlsx/)).toBeTruthy())
  const remove = await screen.findByRole("button", { name: "Delete the empty Sheet" })
  fireEvent.click(remove)
  expect(await screen.findByText("Deletion not confirmed. Check the library.")).toBeVisible()
  expect(m.discard).toHaveBeenCalledTimes(1)
  fireEvent.click(remove)
  await waitFor(() => expect(m.discard).toHaveBeenCalledTimes(2))
  // A Sheet that was initialized is not empty: no offer.
  m.emptyPage = null
  cleanup()
  m.wordCreate.mockRejectedValue(new Error("boom"))
  mount({ defaultKind: "sheet" })
  fireEvent.click(screen.getByRole("radio", { name: /Upload \.xlsx/ }))
  fireEvent.change(screen.getByLabelText("Workbook"), { target: { files: [file] } })
  fireEvent.click(screen.getByRole("button", { name: "Upload and open" }))
  await waitFor(() => expect(screen.getByText("boom")).toBeTruthy())
  expect(screen.queryByRole("button", { name: "Delete the empty Sheet" })).toBeNull()
})

it("uploads the workbook itself as the Sheet's first version, says so, and converts nothing", async () => {
  let release!: (r: Response) => void
  m.upload.mockImplementation(() => new Promise<Response>(resolve => { release = resolve }))
  m.wordCreate.mockImplementation(async (input: { prepareImport: (id: string) => Promise<() => Promise<Response>> }) => { await (await input.prepareImport("pg_1"))(); return { slug: "plan", nativePageId: "pg_1", pagesVersion: 0 } })
  mount({ defaultKind: "sheet" })
  fireEvent.click(screen.getByRole("radio", { name: /Upload \.xlsx/ }))
  expect(screen.getByText(/becomes the Sheet's first version as it is/)).toBeTruthy()
  const file = new File([new Uint8Array([0x50, 0x4b, 3, 4])], "Model.xlsm")
  fireEvent.change(screen.getByLabelText("Workbook"), { target: { files: [file] } })
  expect(screen.getByLabelText(/^Name/)).toHaveValue("Model")
  fireEvent.click(screen.getByRole("button", { name: "Upload and open" }))
  await waitFor(() => expect(screen.getByText("Uploading the workbook…")).toBeTruthy())
  expect(m.upload).toHaveBeenCalledWith(expect.objectContaining({ pageId: "pg_1", file, signal: expect.any(AbortSignal) }))
  expect(screen.queryByText(/Converting/)).toBeNull()
  release(new Response("{}"))
  await waitFor(() => expect(screen.queryByText("Uploading the workbook…")).toBeNull())
  expect(screen.queryByText(/Not everything came across/)).toBeNull()
})

it("marks templates and upload for Crafts as coming", () => {
  mount({ defaultKind: "word" })
  expect(screen.getByRole("radio", { name: /From template/ })).toBeDisabled()
  expect(screen.getByRole("radio", { name: /Upload/ })).toBeDisabled()
  expect(screen.getByRole("radio", { name: "Describe it" })).toBeEnabled()
})


it("creates a Design through its canvas endpoint while preserving the shared folder flow", async () => {
  m.caps = { ...ALL, designs: true }; unpark("design", c => c.designs === true)
  m.fetch.mockResolvedValue(new Response(JSON.stringify({ page_id: "canvas-id", slug: "checkout", version: 1 }), { status: 201 }))
  const { onCreated } = mount({ defaultKind: "design", defaultFolderSlug: "sales" })
  name("Checkout")
  fireEvent.click(create())
  await waitFor(() => expect(onCreated).toHaveBeenCalledWith("checkout", "canvas-id"))
  expect(m.fetch).toHaveBeenCalledWith("/api/v1/pages/design?workspace_id=ws1", expect.objectContaining({ method: "POST", body: JSON.stringify({ name: "Checkout", slug: "checkout" }) }))
  expect(m.addPage).toHaveBeenCalledWith(expect.objectContaining({ folder: "sales", page: "checkout", pagesVersion: 0 }))
  expect(m.wordCreate).not.toHaveBeenCalled()
})

it("returns focus to the New artifact button that opened it once the library unmounts the dialog", async () => {
  // The library mounts the dialog only while it is open and has no Radix trigger,
  // so without restoreOpenerFocus Escape left keyboard focus on <body>.
  const opener = document.createElement("button")
  opener.textContent = "New artifact"
  document.body.append(opener)
  opener.focus()
  const client = new QueryClient()
  const { unmount } = render(<QueryClientProvider client={client}><NewArtifactDialog workspaceId="ws1" open onOpenChange={vi.fn()} onCreated={vi.fn()} /></QueryClientProvider>)
  expect(document.activeElement).not.toBe(opener)
  unmount()
  await waitFor(() => expect(document.activeElement).toBe(opener))
  opener.remove()
})

// G03 (#5153): the parked Docs flow still creates the collaborative Doc format.
it("creates Docs in the Doc format and opens the confirmed Page identity", async () => {
  m.caps = { ...ALL, docs: true, words: false }; unpark("docs", c => c.docs === true)
  m.wordCreate.mockResolvedValue({ slug: "team-notes", pageId: "confirmed-doc-id", pagesVersion: 0 })
  const { onCreated } = mount({ defaultKind: "docs" })
  expect(kinds().map(b => b.getAttribute("data-kind"))).toEqual(["project", "docs", "sheet", "pdf", "cad", "fig", "presentation"])
  expect(screen.getByRole("button", { name: /^Docs/ })).toHaveAttribute("aria-pressed", "true")
  name("Team notes")
  fireEvent.click(create())
  await waitFor(() => expect(onCreated).toHaveBeenCalledWith("team-notes", "confirmed-doc-id"))
  expect(m.wordCreate).toHaveBeenCalledWith({ name: "Team notes", slug: "team-notes", format: "doc" })
})

it("does not create Docs until the server confirms the Doc format", () => {
  m.caps = { ...ALL, docs: true, words: false }; unpark("docs", c => c.docs === true)
  m.docData = false
  mount({ defaultKind: "docs" })
  name("Team notes")
  expect(create()).toBeDisabled()
})

it("never creates a Word document in the Doc format when commands are the Word editor (#5153 review)", async () => {
  m.caps = { ...ALL, docs: true, words: true }
  m.commands = true
  // The shared hook ranks the Doc format before commands.
  m.wordFormat = "doc"
  m.wordCreate.mockResolvedValue({ slug: "brief", pagesVersion: 0 })
  mount({ defaultKind: "word" })
  name("Brief")
  fireEvent.click(create())
  await waitFor(() => expect(m.wordCreate).toHaveBeenCalled())
  expect(m.wordCreate.mock.calls[0][0]).toMatchObject({ format: "commands" })
})

it("refuses a file that is not a presentation before anything is created", async () => {
  mount()
  fireEvent.click(kinds().find(b => b.getAttribute("data-kind") === "presentation")!)
  expect(screen.queryByRole("radio", { name: "Sample file" })).toBeNull()
  fireEvent.click(screen.getByRole("radio", { name: "Upload a file" }))
  name("Review")
  const file = new File(["PK\x03\x04 not a presentation"], "Review.pptx")
  Object.defineProperty(file, "arrayBuffer", { value: async () => new TextEncoder().encode("PK\x03\x04 not a presentation").buffer })
  fireEvent.change(screen.getByLabelText(/^File/), { target: { files: [file] } })
  fireEvent.click(screen.getByRole("button", { name: "Upload and open" }))
  expect(await screen.findByText("This is not a .pptx file Presentation can open.")).toBeInTheDocument()
  expect(m.fetch).not.toHaveBeenCalled()
})

it("starts a Presentation blank, without a file, and creates nothing when the blank file does not load", async () => {
  mount()
  fireEvent.click(kinds().find(b => b.getAttribute("data-kind") === "presentation")!)
  expect(screen.getByRole("radio", { name: "Blank" })).toBeChecked()
  const load = vi.fn(async () => ({ ok: false, status: 404 }))
  vi.stubGlobal("fetch", load)
  try {
    name("Review")
    expect(create()).toBeEnabled()
    fireEvent.click(create())
    expect(await screen.findByText("The blank file could not be loaded.")).toBeInTheDocument()
    expect(load).toHaveBeenCalledWith("/craft-samples/blank.pptx")
    expect(m.fetch).not.toHaveBeenCalled()
  } finally { vi.unstubAllGlobals() }
})
