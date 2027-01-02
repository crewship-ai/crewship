import { act, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { ArtifactNativeEditor } from "../native-editor"
import { editorBrowserPreviewNotice } from "@/lib/mooring/editor-browser"

// Firefox and Safari: no frame the Word and Sheet editors may run in.
const m = vi.hoisted(() => ({ fetch: vi.fn(), early: vi.fn(), client: vi.fn() }))
vi.mock("@/hooks/use-realtime", () => ({ useRealtimeEventSafe: () => {} }))
vi.mock("@/components/features/pages/native-early-open", () => ({ startEarlyOpen: m.early }))
vi.mock("../content-preview", () => ({ ContentPreview: ({ pageRef }: { pageRef: string }) => <div data-testid="picture">{pageRef}</div> }))
vi.mock("../opening-surface", () => ({ OpeningSurface: () => null }))
vi.mock("@/hooks/use-auth", () => ({ useIsInstanceAdmin: () => false, useSessionSafe: () => ({ status: "authenticated", data: { user: { id: "human" } } }) }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: m.fetch }))
vi.mock("@/lib/mooring/native-read-loss", () => ({ verifyNativeReadLoss: async () => false }))
vi.mock("@/lib/mooring/native-document-client", async original => ({ ...await original<typeof import("@/lib/mooring/native-document-client")>(), createNativeDocumentClient: m.client }))
vi.mock("@/components/features/pages/native-craft-editor-host", () => ({ NativeCraftEditorHost: () => <div>host</div> }))
vi.mock("@/components/features/pages/file-craft-editor-host", () => ({ FileCraftEditorHost: () => <div>file host</div> }))
vi.mock("@/components/features/pages/native-craft-preview", () => ({ NativeCraftPreview: () => <div>preview</div> }))
vi.mock("@/components/features/pages/native-craft-reader-history", () => ({ NativeCraftReaderHistory: ({ mayRestore }: { mayRestore?: boolean }) => <div>{mayRestore ? "author history" : "reader history"}</div> }))

const SAYS = /open in Chrome or Edge on a computer/
const kept = Object.getOwnPropertyDescriptor(HTMLIFrameElement.prototype, "credentialless")!
const answer = (value: unknown) => m.fetch.mockImplementation(() => Promise.resolve(new Response(JSON.stringify({ enabled: true, preview_enabled: true, applications: { wordcraft: "open", gridcraft: "open" }, ...value as object }))))
beforeEach(() => { delete (HTMLIFrameElement.prototype as { credentialless?: unknown }).credentialless })
afterEach(() => { Object.defineProperty(HTMLIFrameElement.prototype, "credentialless", kept); vi.restoreAllMocks() })

it.each(["wordcraft", "gridcraft"])("says where %s opens, shows its picture and opens no session", async application => {
  answer({ can_edit: true, application })
  const onStatus = vi.fn()
  render(<ArtifactNativeEditor workspaceId="w" pageId="p" fallback={null} onStatus={onStatus} />)
  expect((await screen.findByRole("alert")).textContent).toMatch(SAYS)
  expect(screen.getByTestId("picture").textContent).toBe("@p")
  expect(screen.getByText("author history")).toBeTruthy()
  expect(screen.queryByText("host")).toBeNull()
  expect(m.early).not.toHaveBeenCalled()
  expect(m.client).not.toHaveBeenCalled()
  await waitFor(() => expect(onStatus).toHaveBeenLastCalledWith(expect.objectContaining({ ready: false, dirty: false })))
  expect(screen.getAllByRole("button").map(button => button.textContent)).toEqual([application === "gridcraft" ? "Download as Excel file" : "Download as Word file"])
})

it("does not wait for an editor that is being prepared, and offers the Sheet's file once the server is ready", async () => {
  vi.useFakeTimers()
  try {
    answer({ can_edit: true, application: "gridcraft", editor_state: "preparing" })
    render(<ArtifactNativeEditor workspaceId="w" pageId="p" fallback={null} />)
    await act(async () => { await vi.advanceTimersByTimeAsync(0) })
    expect(screen.getByRole("alert").textContent).toMatch(SAYS)
    expect(screen.queryByText(/is getting ready/)).toBeNull()
    expect(screen.queryByRole("button")).toBeNull()
    answer({ can_edit: true, application: "gridcraft" })
    await act(async () => { await vi.advanceTimersByTimeAsync(30_000) })
    expect(screen.getByRole("button", { name: "Download as Excel file" })).toBeTruthy()
  } finally { vi.useRealTimers() }
})

it("keeps saying that an administrator turned the editor off, which another browser does not change", async () => {
  answer({ can_edit: true, application: "wordcraft", editor_state: "off" })
  render(<ArtifactNativeEditor workspaceId="w" pageId="p" fallback={null} />)
  expect(await screen.findByText("Word is turned off on this server")).toBeTruthy()
  expect(screen.queryByText(SAYS)).toBeNull()
})

it("over plain http names https first, which every browser needs", async () => {
  vi.stubGlobal("crypto", { getRandomValues: crypto.getRandomValues.bind(crypto) })
  try {
    answer({ can_edit: true, application: "wordcraft" })
    render(<ArtifactNativeEditor workspaceId="w" pageId="p" fallback={null} />)
    expect((await screen.findByRole("alert")).textContent).toMatch(/need a secure address \(https\)/)
    expect(editorBrowserPreviewNotice("Word")).toMatch(/^Word needs a secure address \(https\)/)
  } finally { vi.unstubAllGlobals() }
})

it.each(["wordcraft", "gridcraft"])("says it to a person who may only look at %s, without a download the server would refuse", async application => {
  answer({ can_edit: false, enabled: false, application })
  render(<ArtifactNativeEditor workspaceId="w" pageId="p" fallback={null} />)
  expect((await screen.findByRole("alert")).textContent).toMatch(SAYS)
  expect(screen.queryByText("preview")).toBeNull()
  expect(screen.getByText("reader history")).toBeTruthy()
  expect(screen.queryByRole("button")).toBeNull()
})

it("gives the Sheet as a file over a connection of its own, and says when the server refuses", async () => {
  answer({ can_edit: true, application: "gridcraft" })
  const { NativeExportError } = await import("@/lib/mooring/native-document-client")
  const client = { open: vi.fn().mockResolvedValue({}), close: vi.fn(), exportXlsx: vi.fn().mockResolvedValueOnce({ blob: new Blob(["PK"]), filename: "Plan.xlsx", version: "4" }).mockRejectedValueOnce(new NativeExportError("too_large")) }
  m.client.mockReturnValue(client)
  vi.spyOn(URL, "createObjectURL").mockReturnValue("blob:plan")
  const click = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {})
  render(<ArtifactNativeEditor workspaceId="w" pageId="p" fallback={null} />)
  const button = await screen.findByRole("button", { name: "Download as Excel file" })
  fireEvent.click(button)
  expect(await screen.findByText("Downloaded version 4.")).toBeTruthy()
  expect(click).toHaveBeenCalledOnce()
  await waitFor(() => expect((button as HTMLButtonElement).disabled).toBe(false))
  fireEvent.click(button)
  expect(await screen.findByText("This workbook is too large to download as .xlsx.")).toBeTruthy()
  expect(client.close).toHaveBeenCalledTimes(2)
})

it("gives Word as a file, says what it lacks, and says when the server refuses", async () => {
  const session = "b".repeat(64)
  const files = [
    () => new Response("PK", { headers: { "X-Craft-Version": "4", "Content-Disposition": 'attachment; filename="Plan.docx"', "X-Craft-Import-Loss": "table-changes" } }),
    () => new Response("{}", { status: 403 }),
  ]
  m.fetch.mockImplementation((url: string) => Promise.resolve(
    url.includes("/craft/sessions") ? new Response(JSON.stringify({ session_token: session }), { status: 201 })
      : url.includes("/export.docx") ? files.shift()!()
        : new Response(JSON.stringify({ enabled: true, preview_enabled: true, applications: { wordcraft: "open", gridcraft: "open" }, can_edit: true, application: "wordcraft" }))))
  vi.spyOn(URL, "createObjectURL").mockReturnValue("blob:plan")
  const saved: string[] = []
  vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(function (this: HTMLAnchorElement) { saved.push(this.download) })
  render(<ArtifactNativeEditor workspaceId="w" pageId="p" fallback={null} />)
  const button = await screen.findByRole("button", { name: "Download as Word file" })
  fireEvent.click(button)
  expect((await screen.findByText(/^Downloaded version 4 as \.docx\./)).textContent).toMatch(/Tracked changes that insert, delete or merge table rows/)
  expect(saved).toEqual(["Plan.docx"])
  await waitFor(() => expect((button as HTMLButtonElement).disabled).toBe(false))
  fireEvent.click(button)
  expect(await screen.findByText("You can no longer read this document, so it cannot be downloaded.")).toBeTruthy()
  expect(saved).toHaveLength(1)
})

it.each([["wordcraft", "Download as Word file", /^Preparing the \.docx/], ["gridcraft", "Download as Excel file", /^Preparing the \.xlsx/]])("takes a press on the %s download the moment its button is there", async (application, name, preparing) => {
  const never = () => new Promise<never>(() => {})
  m.client.mockReturnValue({ open: never, exportXlsx: never, close: vi.fn() })
  m.fetch.mockImplementation((url: string) => url.includes("/craft/sessions") ? never() : Promise.resolve(new Response(JSON.stringify({ enabled: true, preview_enabled: true, applications: { wordcraft: "open", gridcraft: "open" }, can_edit: true, application }))))
  // Right after the button is drawn, before anything else gets to run.
  const pressed = vi.fn()
  const watch = new MutationObserver(() => {
    const button = screen.queryByRole("button", { name })
    if (!button || pressed.mock.calls.length) return
    pressed()
    button.click()
  })
  watch.observe(document.body, { childList: true, subtree: true })
  try {
    render(<ArtifactNativeEditor workspaceId="w" pageId="p" fallback={null} />)
    await waitFor(() => expect(pressed).toHaveBeenCalledOnce())
    expect(await screen.findByText(preparing)).toBeTruthy()
  } finally { watch.disconnect() }
})

it("leaves a PDF to its own host", async () => {
  answer({ can_edit: true, application: "pdfcraft" })
  render(<ArtifactNativeEditor workspaceId="w" pageId="p" fallback={null} />)
  expect(await screen.findByText("file host")).toBeTruthy()
})
