import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import type { ArtifactViewerParts } from "@/components/features/chat/artifact-context/viewer/artifact-viewer-panel"
import type { ArtifactProjectSnapshot } from "@/components/features/chat/artifact-context/projects/types"
import { ArtifactFrame, NO_FRAME_CAPABILITIES, type FrameLayout } from "../../frame"
import { AppProjectView } from "../app/app-view"
import type { KindReport } from "../project-parts"

const read = vi.hoisted(() => ({ value: { pending: false, error: false as unknown, limitExceeded: false, collections: undefined as unknown, manifest: undefined as unknown } }))
vi.mock("@/components/features/chat/artifact-context/projects/use-artifact-dashboard-data", () => ({ useArtifactDashboardData: () => read.value }))
const runs = vi.hoisted(() => ({ value: null as unknown }))
vi.mock("@/components/features/chat/artifact-context/projects/use-artifact-dashboard-runs", () => ({ useArtifactDashboardRuns: () => runs.value }))

afterEach(cleanup)
beforeEach(() => { read.value = { pending: false, error: false, limitExceeded: false, collections: undefined, manifest: undefined }; runs.value = null })

const snapshot = (over: Partial<ArtifactProjectSnapshot> = {}): ArtifactProjectSnapshot => ({
  page_id: "page-1", name: "Pricing site", can_write: true, latest_version: 4, shared_version: 3,
  manifest: { version: 4, entrypoint: "index.html", files: [] }, versions: [{ version: 4 }, { version: 3 }], comments: [], ...over,
})

function parts(over: Partial<ArtifactViewerParts> = {}): ArtifactViewerParts {
  return {
    data: snapshot(), previewKind: "static", canWrite: true, canComment: true, maySend: false,
    version: { latest: 4, shared: 3, shown: 4, kept: null, viewingOld: false, pick: vi.fn() },
    screens: ["index.html", "pricing.html"], screen: "pricing.html", labelOf: path => path, setScreen: vi.fn(),
    select: { on: false, available: true, toggle: vi.fn(), hint: null },
    preview: <iframe title="Preview of pricing.html" />, staticPreview: <div data-testid="static-preview" />, pinCard: null, canvasRef: { current: null },
    banners: null, notice: "", history: <div role="region" aria-label="Version history">versions</div>, queue: <div role="region" aria-label="Comment queue">queue</div>,
    sendBar: null, waiting: 0, share: null, editSourceHref: null, ...over,
  }
}

/** The same App whose version declares data collections, whatever else its files are. */
const declaration = { path: "dashboard.json", media_type: "application/json", content: '{"schema_version":1,"collections":["deals"]}' }
function DataApp({ parts: own, ...props }: React.ComponentProps<typeof AppProjectView>) {
  const { manifest } = own.data
  const files = manifest.files.some(file => file.path === "dashboard.json") ? manifest.files : [...manifest.files, declaration]
  return <AppProjectView {...props} parts={{ ...own, data: { ...own.data, manifest: { ...manifest, files } } }} />
}

function inFrame(body: React.ReactNode, layout: FrameLayout = "desktop", canEdit = false) {
  return render(<ArtifactFrame name="Pricing site" kind={{ kind: "app" }} caps={{ ...NO_FRAME_CAPABILITIES, canEdit, agent: { ask: { chatHref: () => "/chat" } } }} onHome={vi.fn()} layout={layout}>{body}</ArtifactFrame>)
}

/** Opens the header's one menu and returns the entry with this name. */
async function menuItem(name: string | RegExp) {
  const menu = screen.getByRole("button", { name: /, artifact menu$/ })
  await act(async () => { menu.focus(); fireEvent.keyDown(menu, { key: "Enter" }) })
  return screen.findByRole("menuitem", { name })
}
async function submenu(parent: string | RegExp, name: string) {
  const trigger = await menuItem(parent)
  await act(async () => { trigger.focus(); fireEvent.keyDown(trigger, { key: "ArrowRight" }) })
  return screen.findByRole("menuitemradio", { name })
}

describe("full screen", () => {
  it.each([["App", AppProjectView], ["App with data", DataApp]] as const)("shows only the page of an %s, without the control band or a banner", async (_name, View) => {
    const request = vi.fn(async function (this: HTMLElement) {})
    Object.defineProperty(document, "fullscreenEnabled", { configurable: true, value: true })
    Object.defineProperty(HTMLElement.prototype, "requestFullscreen", { configurable: true, value: request })
    try {
      inFrame(<View workspaceId="w1" parts={parts({ banners: <p>Changed meanwhile</p>, notice: "Shared v6" })} />)
      fireEvent.click(await screen.findByRole("button", { name: "Open full screen" }))
      const shown = request.mock.contexts[0] as HTMLElement
      expect(shown).toContainElement(screen.getByTitle("Preview of pricing.html"))
      expect(shown).not.toContainElement(screen.getByText("Shared v6"))
      expect(shown).not.toContainElement(screen.getByText("Changed meanwhile"))
    } finally {
      Reflect.deleteProperty(document, "fullscreenEnabled")
      Reflect.deleteProperty(HTMLElement.prototype, "requestFullscreen")
    }
  })
})

describe("App view", () => {
  it.each([["App", AppProjectView], ["App with data", DataApp]] as const)("starts the page of an %s right under the header: no band, no floating bar, no notice above it", async (_name, View) => {
    const { container } = inFrame(<View workspaceId="w" parts={parts({ notice: "Comment saved" })} />)
    await screen.findByRole("button", { name: "Version: v4 · Latest" })
    expect(container.querySelector("[data-artifact-slot]")).toBeNull()
    const page = container.querySelector("[data-app-frame]")!
    expect(page).toContainElement(screen.getByTitle("Preview of pricing.html"))
    // Everything before the page in the stage is empty, so it takes no room.
    expect(page.parentElement!.previousElementSibling).toBeEmptyDOMElement()
    expect(screen.getByRole("status")).toHaveTextContent("Comment saved")
    expect(page).not.toContainElement(screen.getByRole("status"))
  })

  it("puts version, Comment and the menu in the header, and no Source, Compare or Export", async () => {
    const setScreen = vi.fn()
    inFrame(<AppProjectView workspaceId="w" parts={parts({ setScreen })} />)
    expect(await screen.findByRole("button", { name: "Version: v4 · Latest" })).toBeInTheDocument()
    expect(screen.getByRole("button", { name: "Add a comment" })).toBeInTheDocument()
    for (const name of ["Source", "Compare", "Export"]) expect(screen.queryByRole("button", { name })).toBeNull()
    fireEvent.click(await submenu("Page: pricing.html", "index.html"))
    expect(setScreen).toHaveBeenCalledWith("index.html")
    expect(await menuItem("Reload page")).toBeInTheDocument()
  })

  it("calls a reader's version the shared one, never the latest", async () => {
    inFrame(<AppProjectView workspaceId="w" parts={parts({ canWrite: false, version: { latest: 4, shared: 4, shown: 4, kept: null, viewingOld: false, pick: vi.fn() } })} />)
    expect(await screen.findByRole("button", { name: "Version: v4 · Shared version" })).toBeInTheDocument()
    expect(screen.queryByText(/latest/i)).toBeNull()
  })

  it("says Was shared in the menu while the artifact is private, also to an administrator who only reads", async () => {
    inFrame(<AppProjectView workspaceId="w" parts={parts({ canWrite: false, version: { latest: 4, shared: 4, wasShared: true, shown: 4, kept: null, viewingOld: false, pick: vi.fn() } })} />)
    expect(await screen.findByRole("button", { name: "Version: v4 · Latest" })).toBeInTheDocument()
    cleanup()
    inFrame(<AppProjectView workspaceId="w" parts={parts({ version: { latest: 4, shared: 3, wasShared: true, shown: 3, kept: null, viewingOld: true, pick: vi.fn() } })} />)
    const trigger = await screen.findByRole("button", { name: "Version: v3 · Was shared" })
    await act(async () => { trigger.focus(); fireEvent.keyDown(trigger, { key: "Enter" }) })
    expect(await screen.findByRole("menuitem", { name: /Was shared · v3.*Private now/ })).toBeInTheDocument()
    expect(screen.queryByText("What readers see")).toBeNull()
  })

  it("never calls a version shared for an administrator who only reads: they see every version", async () => {
    inFrame(<AppProjectView workspaceId="w" parts={parts({ canWrite: false, version: { latest: 7, shared: 3, shown: 7, kept: null, viewingOld: false, pick: vi.fn() } })} />)
    const trigger = await screen.findByRole("button", { name: "Version: v7 · Latest" })
    await act(async () => { trigger.focus(); fireEvent.keyDown(trigger, { key: "Enter" }) })
    expect(await screen.findByRole("menuitem", { name: /Shared · v3/ })).toBeInTheDocument()
  })

  it("says why an older version's own code does not run", async () => {
    const reports: (KindReport | null)[] = []
    const data = snapshot({ interactive: { runtime_url: "", development_same_origin: false, collections: ["quotes"] } })
    inFrame(<AppProjectView workspaceId="w" parts={parts({ data, previewKind: "interactive", version: { latest: 4, shared: 2, shown: 2, kept: null, viewingOld: true, pick: vi.fn() } })} onReport={report => reports.push(report)} />)
    await waitFor(() => expect(reports.at(-1)?.status).toMatchObject({ label: "Viewing v2", detail: expect.stringMatching(/older version.*own code can't run here/) }))
  })

  it("shows the static view with one plain sentence when an interactive app has no runtime origin", async () => {
    const data = snapshot({ interactive: { runtime_url: "", development_same_origin: false, collections: ["quotes"] } })
    const reports: (KindReport | null)[] = []
    inFrame(<AppProjectView workspaceId="w" parts={parts({ data, previewKind: "interactive" })} onReport={report => reports.push(report)} />)
    // Said above the page, not only behind the status chip, and not part of what full screen shows.
    const note = screen.getByText(/This is a static view: the app's own code can't run here, so its buttons don't work/)
    expect(note.closest("[data-app-frame]")).toBeNull()
    expect(screen.getByTestId("static-preview")).toBeInTheDocument()
    expect(screen.queryByTitle("Preview of pricing.html")).toBeNull()
    await waitFor(() => expect(reports.at(-1)?.status).toMatchObject({ key: "readonly", label: "Static view", detail: expect.stringContaining("the app's own code can't run here") }))
  })

  it("says what a running app may use in its status, and nothing of it for a static view", async () => {
    const browser = vi.spyOn(navigator, "userAgent", "get").mockReturnValue("Chrome/130.0")
    const reports: (KindReport | null)[] = []
    const running = snapshot({ interactive: { runtime_url: "https://apps.example.net/api/v1/pages/runtime/bootstrap", development_same_origin: false, collections: ["quotes"] } })
    inFrame(<AppProjectView workspaceId="w" parts={parts({ data: running, previewKind: "interactive" })} onReport={report => reports.push(report)} />)
    try { await waitFor(() => expect(reports.at(-1)?.status).toMatchObject({ key: "live", label: "Running", detail: expect.stringMatching(/isolated.*It uses: Shows your name.*quotes/) })) } finally { browser.mockRestore() }
  })

  it("applies device width and zoom to the preview frame on a wide stage", async () => {
    const { container } = inFrame(<AppProjectView workspaceId="w" parts={parts()} />)
    const pick = async (item: string) => fireEvent.click(await submenu(/^Preview size:/, item))
    await screen.findByRole("button", { name: /^Version/ })
    const frame = container.querySelector<HTMLElement>("[data-app-frame]")!
    expect(frame.getAttribute("style") ?? "").toBe("")
    await pick("Phone · 390")
    expect(frame.style.width).toBe("390px")
    // Each choice says whether it is the chosen one.
    expect(await submenu(/^Preview size:/, "Phone · 390")).toHaveAttribute("aria-checked", "true")
    expect(screen.getByRole("menuitemradio", { name: "Fit" })).toHaveAttribute("aria-checked", "true")
    expect(screen.getByRole("menuitemradio", { name: "125 %" })).toHaveAttribute("aria-checked", "false")
    fireEvent.click(screen.getByRole("menuitemradio", { name: "Phone · 390" }))
    await pick("125 %")
    expect(frame.style.zoom).toBe("1.25")
    await pick("Fit")
    expect(frame.style.zoom).toBe("")
  })

  it("fills the width on a phone, with no size control", async () => {
    const { container } = inFrame(<AppProjectView workspaceId="w" parts={parts()} />, "phone")
    expect(await menuItem("Reload page")).toBeInTheDocument()
    expect(container.querySelector<HTMLElement>("[data-app-frame]")!.getAttribute("style") ?? "").toBe("")
    expect(screen.queryByRole("menuitem", { name: /^Preview size:/ })).toBeNull()
    // What the row has no room for is here.
    for (const name of ["Add a comment", "Comments", "Version: v4 · Latest", "Version history"]) expect(screen.getByRole("menuitem", { name })).toBeInTheDocument()
  })

  it("moves the queue and history into the drawer and registers Propose only with the agent path", async () => {
    const { unmount } = inFrame(<AppProjectView workspaceId="w" parts={parts()} />, "desktop", true)
    // One Comment button starts a comment and opens the queue beside the page.
    fireEvent.click(await screen.findByRole("button", { name: "Add a comment" }))
    expect(screen.getByRole("region", { name: "Comment queue" })).toBeVisible()
    fireEvent.click(await menuItem("Version history"))
    expect(screen.getByRole("region", { name: "Version history" })).toBeVisible()
    fireEvent.click(screen.getByRole("button", { name: "Agent" }))
    expect(screen.queryByRole("radiogroup", { name: "Agent mode" })).toBeNull()
    unmount()

    inFrame(<AppProjectView workspaceId="w" parts={parts({ maySend: true, sendBar: <button type="button">Send 1 to agent</button>, waiting: 1 })} />, "desktop", true)
    fireEvent.click(await screen.findByRole("button", { name: "Agent" }))
    const propose = screen.getByRole("radio", { name: "Propose" })
    expect(propose).not.toBeDisabled()
    fireEvent.click(propose)
    expect(screen.getAllByRole("button", { name: "Send 1 to agent" }).length).toBeGreaterThan(0)
  })

  it("hides Comment when this person cannot comment", async () => {
    inFrame(<AppProjectView workspaceId="w" parts={parts({ canWrite: false, canComment: false, select: { on: false, available: false, toggle: vi.fn(), hint: null } })} />)
    // They still read the comments there are.
    expect(await screen.findByRole("button", { name: "Comments" })).toBeInTheDocument()
    expect(screen.queryByRole("button", { name: "Add a comment" })).toBeNull()
  })
})

describe("App with data", () => {
  it("shows its bound static view with one plain sentence when its own code cannot run", async () => {
    const data = snapshot({ interactive: { runtime_url: "", development_same_origin: false, collections: ["deals"] } })
    const reports: (KindReport | null)[] = []
    inFrame(<DataApp workspaceId="w" parts={parts({ data, previewKind: "interactive" })} onReport={report => reports.push(report)} />)
    await waitFor(() => expect(reports.at(-1)?.status).toMatchObject({ label: "Static view", detail: expect.stringContaining("the app's own code can't run here") }))
    expect(screen.getByText(/This is a static view: the app's own code can't run here/)).toBeInTheDocument()
    expect(screen.getByTestId("static-preview")).toBeInTheDocument()
    expect(screen.queryByTitle("Preview of pricing.html")).toBeNull()
  })

  const collections = [{ collection: "deals", code_version: 4, documents: [{ id: "d1", version: 1, value: {}, updated_at: new Date().toISOString(), source_label: "HubSpot", source_kind: "agent" }] }]

  it("reports Live with freshness from the data read and lists sources in the drawer", async () => {
    read.value = { pending: false, error: false, limitExceeded: false, collections, manifest: undefined }
    const reports: (KindReport | null)[] = []
    inFrame(<DataApp workspaceId="w" parts={parts({ screens: ["index.html"], screen: "index.html" })} onReport={report => reports.push(report)} />)
    await waitFor(() => expect(reports.at(-1)?.status).toMatchObject({ key: "live", label: expect.stringMatching(/^Updated \d\d:\d\d · HubSpot$/) }))
    fireEvent.click(screen.getByRole("button", { name: "Sources" }))
    expect(screen.getAllByText("deals").length).toBeGreaterThan(0)
    expect(screen.queryByRole("button", { name: /Refresh/ })).toBeNull()
    expect(screen.queryByRole("button", { name: /Export/ })).toBeNull()
  })

  it("says nothing about the data in the chip while its static view shows none of it", async () => {
    read.value = { pending: false, error: false, limitExceeded: false, collections, manifest: { schema_version: 1, collections: ["deals"] } }
    const data = snapshot({ interactive: { runtime_url: "", development_same_origin: false, collections: ["deals"] },
      manifest: { version: 4, entrypoint: "index.html", files: [...files('{"schema_version":1,"datasets":{"deals":{"mode":"fixed","sample":true}}}'), { path: "interactive.json", media_type: "application/json", content: '{"schema_version":1}' }] } })
    const reports: (KindReport | null)[] = []
    inFrame(<DataApp workspaceId="w" parts={parts({ data, previewKind: "interactive" })} onReport={report => reports.push(report)} />)
    await waitFor(() => expect(reports.at(-1)?.status).toMatchObject({ key: "readonly", label: "Static view" }))
    expect(reports.some(report => report?.status?.key === "sample")).toBe(false)
    // The data itself is still there to read about.
    fireEvent.click(await screen.findByRole("button", { name: "Sources" }))
    expect(screen.getByText(/This static view does not show the app's data/)).toBeInTheDocument()
    expect(screen.queryByText(/hover or focus a number/)).toBeNull()
  })

  const files = (datasets?: string) => [
    { path: "dashboard.json", media_type: "application/json", content: '{"schema_version":1,"collections":["deals"]}' },
    ...(datasets ? [{ path: "datasets.json", media_type: "application/json", content: datasets }] : []),
  ]
  const declared = { schema_version: 1, collections: ["deals"] }

  it("shows the stated title, description, mode and max age with the lineage, and offers per-value citations for bound pages", async () => {
    read.value = { pending: false, error: false, limitExceeded: false, collections, manifest: declared }
    const data = snapshot({ manifest: { version: 4, entrypoint: "index.html", files: files('{"schema_version":1,"datasets":{"deals":{"title":"Open deals","description":"Pipeline from the CRM.","mode":"planned","max_age_seconds":7200}}}') } })
    inFrame(<DataApp workspaceId="w" parts={parts({ data, previewKind: "dashboard" })} />)
    fireEvent.click(await screen.findByRole("button", { name: "Sources" }))
    const row = document.querySelector('[data-dataset="deals"]') as HTMLElement
    expect(row).toHaveTextContent("Open deals")
    expect(row).toHaveTextContent("Pipeline from the CRM.")
    expect(row).toHaveTextContent("Planned refresh · declared· Max age 2 h")
    expect(row).toHaveTextContent(/Last write \d\d:\d\d · HubSpot/)
    expect(row).toHaveTextContent("Collection deals · declared by v4")
    expect(screen.getByText(/Each bound value carries its source; hover or focus a number/)).toBeInTheDocument()
  })

  it("does not promise hover citations on an interactive dashboard and says when dataset details are invalid", async () => {
    const browser = vi.spyOn(navigator, "userAgent", "get").mockReturnValue("Chrome/130.0")
    read.value = { pending: false, error: false, limitExceeded: false, collections, manifest: declared }
    const data = snapshot({ interactive: { runtime_url: "https://apps.example.net/api/v1/pages/runtime/bootstrap", development_same_origin: false, collections: ["deals"] }, manifest: { version: 4, entrypoint: "index.html", files: files('{"schema_version":1,"datasets":{"sales":{"mode":"fixed"}}}') } })
    inFrame(<DataApp workspaceId="w" parts={parts({ data, previewKind: "interactive" })} />)
    fireEvent.click(await screen.findByRole("button", { name: "Sources" }))
    expect(screen.queryByText(/hover/)).toBeNull()
    expect(screen.getByText(/values carry no per-number citation/)).toBeInTheDocument()
    expect(screen.getByText(/shows declared datasets and their stored values/)).toBeInTheDocument()
    expect(screen.getAllByRole("alert").some(node => /datasets\.json are invalid/.test(node.textContent ?? ""))).toBe(true)
    browser.mockRestore()
  })

  it("turns Stale while the dashboard stays open and the data does not change", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true, now: new Date("2026-11-08T10:00:00Z") })
    try {
      read.value = { pending: false, error: false, limitExceeded: false, manifest: declared,
        collections: [{ ...collections[0], documents: [{ ...collections[0].documents[0], updated_at: "2026-11-08T09:59:00Z" }] }] }
      const data = snapshot({ manifest: { version: 4, entrypoint: "index.html", files: files('{"schema_version":1,"datasets":{"deals":{"mode":"live","max_age_seconds":120}}}') } })
      const reports: (KindReport | null)[] = []
      inFrame(<DataApp workspaceId="w" parts={parts({ data, previewKind: "dashboard" })} onReport={report => reports.push(report)} />)
      await waitFor(() => expect(reports.at(-1)?.status).toMatchObject({ key: "live" }))
      await vi.advanceTimersByTimeAsync(90_000)
      await waitFor(() => expect(reports.at(-1)?.status).toMatchObject({ key: "stale" }))
    } finally { vi.useRealTimers() }
  })

  it("shows a failed producer run with its reason and last success, and keeps the values", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true, now: new Date(2026, 10, 8, 12, 0, 0) })
    try {
      read.value = { pending: false, error: false, limitExceeded: false, collections, manifest: declared }
      runs.value = [{ collection: "deals", state: "failed", startedAt: new Date(Date.now() - 60_000), finishedAt: new Date(), lastAttemptAt: new Date(Date.now() - 60_000), lastSuccessAt: new Date(Date.now() - 3_600_000), reason: "CRM returned 502", startedBy: "Agent", partial: false, stalledAfterMs: 1_800_000 }]
      const data = snapshot({ manifest: { version: 4, entrypoint: "index.html", files: files('{"schema_version":1,"datasets":{"deals":{"title":"Open deals","mode":"planned","max_age_seconds":7200}}}') } })
      const reports: (KindReport | null)[] = []
      inFrame(<DataApp workspaceId="w" parts={parts({ data, previewKind: "dashboard" })} onReport={report => reports.push(report)} />)
      await waitFor(() => expect(reports.at(-1)?.status).toMatchObject({ key: "stale", label: "Refresh failed", detail: expect.stringContaining("CRM returned 502") }))
      fireEvent.click(await screen.findByRole("button", { name: "Sources" }))
      const row = document.querySelector('[data-dataset="deals"]') as HTMLElement
      expect(row).toHaveTextContent("1 value")
      expect(row.querySelector('[data-run-state="failed"]')).toHaveTextContent(/Refresh failed \d\d:\d\d: CRM returned 502 · Last success \d\d:\d\d/)
    } finally { vi.useRealTimers() }
  })

  it("reports Refreshing while a producer run is in progress", async () => {
    read.value = { pending: false, error: false, limitExceeded: false, collections, manifest: declared }
    runs.value = [{ collection: "deals", state: "running", startedAt: new Date(), finishedAt: null, lastAttemptAt: new Date(), lastSuccessAt: null, reason: null, startedBy: "Agent", partial: false, stalledAfterMs: 1_800_000 }]
    const reports: (KindReport | null)[] = []
    inFrame(<DataApp workspaceId="w" parts={parts({ data: snapshot({ manifest: { version: 4, entrypoint: "index.html", files: files() } }), previewKind: "dashboard" })} onReport={report => reports.push(report)} />)
    await waitFor(() => expect(reports.at(-1)?.status).toMatchObject({ key: "refreshing" }))
    fireEvent.click(await screen.findByRole("button", { name: "Sources" }))
    expect(document.querySelector('[data-run-state="running"]')).toHaveTextContent(/Refreshing since \d\d:\d\d · No successful refresh yet/)
  })

  it("reports Sample data from datasets.json", async () => {
    read.value = { pending: false, error: false, limitExceeded: false, collections, manifest: declared }
    const data = snapshot({ manifest: { version: 4, entrypoint: "index.html", files: files('{"schema_version":1,"datasets":{"deals":{"mode":"fixed","sample":true}}}') } })
    const reports: (KindReport | null)[] = []
    inFrame(<DataApp workspaceId="w" parts={parts({ data, previewKind: "dashboard" })} onReport={report => reports.push(report)} />)
    await waitFor(() => expect(reports.at(-1)?.status).toMatchObject({ key: "sample" }))
  })

  it("reports an error and no Sources tab when the data cannot be read", async () => {
    read.value = { pending: false, error: true, limitExceeded: false, collections: undefined, manifest: undefined }
    const reports: (KindReport | null)[] = []
    inFrame(<DataApp workspaceId="w" parts={parts()} onReport={report => reports.push(report)} />)
    await waitFor(() => expect(reports.at(-1)?.status).toMatchObject({ key: "error", label: "Data unavailable" }))
    expect(screen.queryByRole("button", { name: "Sources" })).toBeNull()
  })

  it("offers its own pages in the menu and fills the width on a phone", async () => {
    read.value = { pending: true, error: false, limitExceeded: false, collections: undefined, manifest: undefined }
    const setScreen = vi.fn()
    const { container } = inFrame(<DataApp workspaceId="w" parts={parts({ setScreen })} />, "phone")
    fireEvent.click(await submenu("Page: pricing.html", "index.html"))
    expect(setScreen).toHaveBeenCalledWith("index.html")
    expect(container.querySelector("[data-app-frame]")!.getAttribute("style") ?? "").toBe("")
  })

  it("keeps what an App has: preview size, reload and what its running code may use", async () => {
    const browser = vi.spyOn(navigator, "userAgent", "get").mockReturnValue("Chrome/130.0")
    read.value = { pending: false, error: false, limitExceeded: false, collections, manifest: declared }
    const data = snapshot({ interactive: { runtime_url: "https://apps.example.net/api/v1/pages/runtime/bootstrap", development_same_origin: false, collections: ["deals"] } })
    const reports: (KindReport | null)[] = []
    inFrame(<DataApp workspaceId="w" parts={parts({ data, previewKind: "interactive" })} onReport={report => reports.push(report)} />)
    await waitFor(() => expect(reports.at(-1)?.status).toMatchObject({ key: "live", label: expect.stringMatching(/^Updated /), detail: expect.stringMatching(/Last write .*runs isolated on its own origin.*It uses: /) }))
    expect(await menuItem(/^Preview size/)).toBeInTheDocument()
    expect(screen.getByRole("menuitem", { name: "Reload page" })).toBeInTheDocument()
    browser.mockRestore()
  })

  it("adds nothing about data to an App without collections", async () => {
    read.value = { pending: false, error: false, limitExceeded: false, collections, manifest: declared }
    const reports: (KindReport | null)[] = []
    inFrame(<AppProjectView workspaceId="w" parts={parts()} onReport={report => reports.push(report)} />)
    await waitFor(() => expect(reports.at(-1)).toMatchObject({ status: null }))
    expect(screen.queryByRole("button", { name: "Sources" })).toBeNull()
  })
})
