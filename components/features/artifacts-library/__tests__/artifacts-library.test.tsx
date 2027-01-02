import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { useEffect, useImperativeHandle, useState } from "react"
import { afterEach, beforeAll, beforeEach, expect, it, vi } from "vitest"
import { toPageView, type PageView, type WirePage } from "@/hooks/use-pages"

const state = vi.hoisted(() => ({ pages: [] as PageView[], loading: false, error: null as string | null, refresh: vi.fn(), projectsOn: true, item: null as string | null, select: vi.fn(), folders: [] as { id: string; slug: string; name: string; pageCount: number }[], reads: [] as { target: { pageId: string } | null; enabled: boolean; chatId: string }[], readStatus: "ready" as string, pagesArgs: [] as unknown[], mobile: false, caps: {} as Record<string, boolean | Record<string, boolean>>, access: "unknown" as string, accessRefs: [] as (string | null)[] }))
// Storage is a no-op in this suite's setup: the drafts this browser kept are listed here instead.
const drafts = vi.hoisted(() => new Set<string>())
const docsState = vi.hoisted(() => ({ enabled: true }))
vi.mock("@/hooks/use-workspace", async original => ({ ...await original<object>(), useWorkspace: () => ({ workspaceId: "ws1", role: "ADMIN", capabilities: null, loading: false }) }))
vi.mock("@/components/features/pages/new-document-dialog",()=>({NewDocumentDialog:({docsOnly,onCreated}:{docsOnly?:boolean;onCreated:(slug:string,id?:string)=>void})=><div role="dialog" aria-label="New Docs" data-docs-only={String(docsOnly)}><button onClick={()=>onCreated("fresh-docs","docs-page-id")}>Create Docs</button></div>}))
vi.mock("@/components/features/chat/artifact-context/craft/local-draft", async importOriginal => ({
  ...(await importOriginal<typeof import("@/components/features/chat/artifact-context/craft/local-draft")>()),
  readLocalDraft: (userId: string, workspaceId: string, slug: string) => drafts.has([userId, workspaceId, slug].join(":")) ? { content: "x", baseVersion: 1, savedAt: "2026-10-27T10:00:00Z" } : null,
}))
vi.mock("../use-artifact-access", () => ({ useArtifactAccess: (_ws: string, ref: string | null, enabled: boolean) => { if (enabled) state.accessRefs.push(ref); return enabled ? state.access : "ok" } }))
vi.mock("@/hooks/use-pages", async importOriginal => ({
  ...(await importOriginal<typeof import("@/hooks/use-pages")>()),
  usePages: (...args: unknown[]) => { state.pagesArgs = args; return { pages: state.pages, loading: state.loading, error: state.error, refresh: state.refresh } },
  usePageCatalogWindow: (_ws: string, params: URLSearchParams | null, offset: number, limit: number) => {
    windowState.calls.push({ params: params?.toString() ?? null, offset, limit })
    return { pages: params ? windowState.pages : [], total: params ? windowState.total : 0, loading: false, error: null }
  },
}))
const windowState = vi.hoisted(() => ({ calls: [] as { params: string | null; offset: number; limit: number }[], pages: [] as PageView[], total: 0 }))
vi.mock("@/components/features/chat/artifact-context/projects/use-artifact-project-data", () => ({ useArtifactProjectsAvailable: () => state.projectsOn, useArtifactProjectSnapshot: () => ({ data: undefined, error: null }) }))
vi.mock("@/components/features/chat/artifact-context/projects/artifact-viewer-context", () => ({
  ArtifactViewerProvider: ({ children, target }: { children: React.ReactNode; target: { slug: string; tab?: string } }) =>
    <div data-testid="viewer-provider" data-slug={target?.slug} data-tab={target?.tab}>{children}</div>,
}))
vi.mock("@/components/features/chat/artifact-context/viewer/artifact-viewer-panel", () => ({
  // Only the Edit source test draws the App view, from the smallest snapshot it reads.
  ArtifactViewerPanel: ({ render }: { render?: (parts: unknown) => React.ReactNode }) => <div data-testid="viewer-panel">{hosted.canWrite && render?.({
    data: { page_id: "page-site", manifest: { version: 1, files: [] }, versions: [], comments: [] }, previewKind: "static", canWrite: true, canComment: false, maySend: false,
    version: { latest: 1, shared: 0, shown: 1, viewingOld: false, pick: () => {} }, screens: ["index.html"], screen: "index.html", labelOf: (path: string) => path, setScreen: () => {},
    select: { on: false, available: false, toggle: () => {}, hint: null }, canvasRef: { current: null }, waiting: 0,
  })}</div>,
}))
vi.mock("@/hooks/use-layout-breakpoint", async original => ({ ...await original<object>(), useLayoutBreakpoint: () => state.mobile ? "phone" : "desktop" }))
vi.mock("@/hooks/use-mobile", () => ({ useIsMobile: () => state.mobile }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "u1" } } }) }))
vi.mock("@/hooks/use-document-viewer-read", () => ({
  useDocumentViewerRead: (input: { target: { pageId: string } | null; enabled: boolean; chatId: string }) => {
    state.reads.push(input)
    return { scopeKey: "k", refresh: vi.fn(), read: input.enabled && state.readStatus !== "ready" ? { status: state.readStatus } : input.enabled ? { status: "ready", title: "Partner brief", content: { schema: 3, rev: 2, content: { type: "doc" } } } : { status: "unavailable" } }
  },
}))
vi.mock("@/components/features/pages/document-readonly/document-readonly", () => ({
  DocumentReadonly: ({ accessibleLabel }: { accessibleLabel: string }) => <div role="region" aria-label={accessibleLabel}>document body</div>,
}))
// Per-user preferences as plain state; the hook's server sync is its own test.
vi.mock("@/hooks/use-user-preference", async () => {
  const { useState } = await import("react")
  return { useUserPreference: <T,>(_key: string, initial: T) => { const [value, set] = useState<T>(initial); return [value, set, { ready: true }] as const } }
})
vi.mock("@/hooks/use-page-folders", () => ({ usePageFolders: () => ({ folders: state.folders, loading: false, error: null, supported: true, refresh: vi.fn(), reread: vi.fn() }) }))
vi.mock("@/components/features/chat/artifact-context/new-artifact/use-artifact-capabilities", () => ({
  useArtifactCapabilities: () => ({ projects: true, dashboards: false, slides: false, documents: true, docs:docsState.enabled, sheets: false, pages: true, ...state.caps }),
}))
vi.mock("../new-artifact-dialog", () => ({
  NewArtifactDialog: ({ defaultKind, defaultFolderSlug, onCreated }: { defaultKind?: string; defaultFolderSlug?: string; onCreated: (slug: string, id?: string) => void }) =>
    <div role="dialog" aria-label="New artifact" data-kind={defaultKind ?? ""} data-folder={defaultFolderSlug ?? ""}>
      <button type="button" onClick={() => onCreated("fresh-design")}>Create</button>
      <button type="button" onClick={() => onCreated("fresh-sheet", "page-id-1")}>Create with ID</button>
    </div>,
}))
vi.mock("@/components/layout/secondary-panel", async importOriginal => ({ ...(await importOriginal<typeof import("@/components/layout/secondary-panel")>()), SecondaryPanel: ({ label, children }: { label: string; children: React.ReactNode }) => <aside aria-label={label}>{children}</aside> }))
// The document service is off in this suite: a Docs page shows its saved version.
vi.mock("@/hooks/use-documents-availability", () => ({ useDocumentsAvailability: () => ({ data: false, isPending: false }) }))
vi.mock("@/components/features/chat/artifact-context/craft/craft-lock-bar", () => ({
  CraftLockBar: ({ slug }: { slug: string }) => <div data-testid="lock-bar" data-slug={slug} />,
  craftEditorHref: (ws: string, slug: string) => `/editor?${ws}&${slug}`,
}))

const pageContent = vi.hoisted(() => ({ canWrite: true }))
vi.mock("../page-content", async () => {
  const { useEffect } = await import("react")
  return { ArtifactPageContent: ({ pageId, onReport }: { pageId: string; onReport?: (report: { status: null; canEdit: boolean; canWrite: boolean } | null) => void }) => {
    useEffect(() => { onReport?.({ status: null, canEdit: false, canWrite: pageContent.canWrite }); return () => onReport?.(null) }, [onReport])
    return <div data-testid="page-content" data-page={pageId} />
  } }
})
// The bodies Pages used to draw, now hosted in the frame (owner, 8 Nov 2026): stand-ins that show what they were given.
const hosted = vi.hoisted(() => ({ canWrite: false }))
vi.mock("@/components/features/pages/artifact-project", async () => {
  const { useEffect } = await import("react")
  return { ArtifactProject: ({ slug, initialVersion, hosted: host }: { slug: string; initialVersion?: number; hosted?: { readOnly: boolean; versionHref: (v: number) => string; onCanWrite?: (w: boolean) => void } }) => {
    useEffect(() => { host?.onCanWrite?.(hosted.canWrite) }, [host])
    return <div data-testid="project-view" data-slug={slug} data-version={initialVersion ?? ""} data-read-only={String(host?.readOnly)} data-shared-href={host?.versionHref(2)} />
  } }
})
const requestDone = vi.hoisted(() => vi.fn())
vi.mock("../edit/frame-page-editor", () => ({ FramePageEditor: ({ pageId, onLeave, doneRef }: { pageId: string; onLeave: (reason: "done" | "deleted") => void; doneRef: React.Ref<() => void> }) => {
  useImperativeHandle(doneRef, () => () => { if (requestDone() !== false) onLeave("done") })
  return <div data-testid="page-editor" data-page={pageId}><button type="button" onClick={() => onLeave("done")}>Back to view</button></div>
} }))
vi.mock("../kinds/legacy/legacy-views", () => ({
  LegacyDeckBody: ({ pageId }: { pageId: string }) => <div data-testid="legacy-deck" data-page={pageId} />,
  LegacyWorkbookBody: ({ pageId }: { pageId: string }) => <div data-testid="legacy-workbook" data-page={pageId} />,
}))
vi.mock("../sharing/share-dialog", () => ({ ShareDialog: ({ item }: { item: { name: string } }) => <div role="dialog" aria-label={`Share ${item.name}`} /> }))
vi.mock("../sharing/access-tab", () => ({ AccessTab: ({ item }: { item: { name: string } }) => <section aria-label={`Access to ${item.name}`} /> }))
vi.mock("../sharing/folder-settings-dialog", () => ({ FolderSettingsDialog: ({ folder }: { folder: { name: string } }) => <div role="dialog" aria-label={`Settings for ${folder.name}`} /> }))
vi.mock("../sharing/bulk-actions", () => ({
  // Like the real bar: always mounted, no toolbar without a selection. Its button finishes with the first item done and the rest refused.
  BulkBar: ({ selected, archivedView, onDone }: { selected: { slug: string }[]; archivedView?: boolean; onDone: (result: { items: { slug: string; ok: boolean }[] }) => void }) => selected.length === 0 ? null :
    <div role="toolbar" aria-label="Bulk actions" data-slugs={selected.map(item => item.slug).join(",")} data-archived={String(Boolean(archivedView))}>
      <button type="button" onClick={() => onDone({ items: selected.map((item, i) => ({ slug: item.slug, ok: i === 0 })) })}>Finish bulk</button>
    </div>,
  MoveToFolderDialog: ({ item }: { item: { name: string } }) => <div role="dialog" aria-label={`Move ${item.name}`} />,
}))

// A test may put a part whose code has not arrived in place of the real one.
const parts = vi.hoisted(() => ({ detail: null as React.ComponentType<object> | null, dialog: null as React.ComponentType<object> | null, share: null as React.ComponentType<object> | null, folder: null as React.ComponentType<object> | null }))
vi.mock("../later", async importOriginal => {
  const real = await importOriginal<typeof import("../later")>()
  const either = (name: keyof typeof parts, Real: React.ComponentType<object>) => (props: object) => { const Part = parts[name] ?? Real; return <Part {...props} /> }
  return { ...real, LaterArtifactDetail: either("detail", real.LaterArtifactDetail as unknown as React.ComponentType<object>), LaterNewArtifactDialog: either("dialog", real.LaterNewArtifactDialog as unknown as React.ComponentType<object>),
    LaterShareDialog: either("share", real.LaterShareDialog as unknown as React.ComponentType<object>), LaterFolderSettingsDialog: either("folder", real.LaterFolderSettingsDialog as unknown as React.ComponentType<object>) }
})

import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { ArtifactsLibrary } from "../artifacts-library"
import { filtersFromParams, filtersToParams, type LibraryFilters } from "../library-filter"
import { fetchLater, later } from "../later"
import { toast } from "@/lib/toast"

// Here already, as after a moment on the library; later.test.tsx covers the wait.
beforeAll(async () => { await fetchLater() })
let client = new QueryClient()
beforeEach(() => { client = new QueryClient({ defaultOptions: { queries: { retry: false } } }) })
const withQuery = (ui: React.ReactElement) => <QueryClientProvider client={client}>{ui}</QueryClientProvider>

const wire = (over: Partial<WirePage>): PageView => toPageView({ id: over.slug, owner: "user/u1", updated_at: "2026-10-27T10:00:00Z", reach: ["owner"], ...over } as WirePage)
beforeEach(() => {
  docsState.enabled = true
  state.pages = [
    wire({ slug: "site", id: "page-site", name: "Pricing site", artifact_kind: "project", artifact_shared_version: 2, updated_at: "2026-10-27T12:00:00Z" }),
    wire({ slug: "brief", id: "page-brief", name: "Partner brief", artifact_kind: "word", has_document: true }),
    wire({ slug: "model", id: "page-model", name: "Price model", has_workbook: true }),
    wire({ slug: "weekly", id: "page-weekly", name: "Weekly report", panel_count: 2 } as Partial<WirePage>),
    wire({ slug: "calc", id: "page-calc", name: "Calculator", has_application: true } as Partial<WirePage>),
  ]
  windowState.calls = []; windowState.pages = []; windowState.total = 0
  state.folders = []; state.reads = []; state.pagesArgs = []; state.mobile = false; state.readStatus = "ready"; state.loading = false; state.error = null; state.projectsOn = true; state.item = null; state.caps = {}; state.access = "unknown"; state.accessRefs = []; state.select.mockReset(); state.refresh.mockReset()
})
afterEach(() => { cleanup(); vi.unstubAllEnvs() })

const renderLibrary = () => render(withQuery(<ArtifactsLibrary workspaceId="ws1" item={state.item} onSelect={state.select} />))
/** The library opens on previews; rows with a checkbox and a detail are one press away. */
const asList = () => fireEvent.click(screen.getByRole("radio", { name: "List" }))
/** Sort and Group share one menu next to the layout. */
const pickOrder = (menu: "Sort by" | "Group by", name: string) => {
  fireEvent.keyDown(screen.getByRole("button", { name: "Sort and group" }), { key: "Enter" })
  fireEvent.click(within(screen.getByRole("group", { name: menu })).getByRole("menuitemradio", { name }))
}
/** Every card on both shelves, in reading order. */
const shelfCards = () => screen.getAllByRole("list", { name: "Artifacts" }).flatMap(list => within(list).getAllByRole("listitem"))

/** The bar's chevron opens the New artifact menu (pinned kinds first); each entry opens the existing dialog on its flow. */
const openNewMenu = () => { fireEvent.click(screen.getByRole("button", { name: "All ways to make an artifact" })); return screen.getByRole("dialog", { name: "New artifact menu" }) }
const newFrom = (name: string) => fireEvent.click(within(openNewMenu()).getByRole("button", { name }))
const openAll = () => fireEvent.click(screen.getByRole("tab", { name: /All artifacts/ }))

it("says who can open a private item, and claims nothing about a Word shared with a crew", () => {
  state.pages = [
    wire({ slug: "back", name: "Returned", artifact_kind: "project", artifact_shared_version: 3, private_audience: true }),
    wire({ slug: "own", name: "Own notes", artifact_kind: "word", private_audience: true }),
    wire({ slug: "crew", name: "Crew plan", artifact_kind: "word", private_audience: false }),
  ]
  renderLibrary()
  openAll()
  fireEvent.click(screen.getByRole("radio", { name: "Gallery" }))
  const card = (name: string) => shelfCards().find(entry => within(entry).queryByRole("heading", { name }))!
  const onlyThey = "Private: only the owner and workspace administrators can open it"
  expect(within(card("Returned")).getByText("Was shared v3")).toHaveAttribute("title", onlyThey)
  expect(within(card("Own notes")).getByText("Not shared")).toHaveAttribute("title", onlyThey)
  expect(within(card("Crew plan")).queryByText(/shared/i)).toBeNull()
  expect(card("Crew plan").querySelector("[title*='shared']")).toBeNull()
})

it("lists every kind with something in it, a panel Page as an App, and keeps empty items in their own view", () => {
  renderLibrary()
  openAll()
  fireEvent.click(screen.getByRole("radio", { name: "Gallery" }))
  const cards = shelfCards()
  expect(cards.map(card => within(card).getByRole("heading").textContent)).toEqual(["Pricing site", "Partner brief", "Price model", "Weekly report"])
  // One list: pages and files are not split into two shelves.
  expect(screen.getAllByRole("list", { name: "Artifacts" })).toHaveLength(1)
  expect(within(cards[0]).getByText("App")).toBeTruthy()
  expect(within(cards[0]).getByText("Shared v2")).toBeTruthy()
  // People may open it through a crew or a folder without any shared version, so nothing is claimed.
  expect(within(cards[1]).queryByText(/shared/i)).toBeNull()
  expect(within(cards[2]).queryByText(/shared/i)).toBeNull()
  // A Page of data panels is an App in the UI's words: neither "Page" nor "Dashboard" is a label.
  expect(within(cards[3]).getByText("App")).toBeTruthy()
  expect(screen.queryByText("Dashboard")).toBeNull()
  expect(screen.queryByText("Page")).toBeNull()
  expect(screen.queryByText("Calculator")).toBeNull()
  fireEvent.click(screen.getByRole("button", { name: /Empty/ }))
  expect(within(screen.getByRole("list", { name: "Artifacts" })).getAllByRole("listitem").map(item => item.textContent)).toEqual([expect.stringContaining("Calculator")])
})

it("without the server catalog flag, All filters the full list in the browser and never asks for a window", () => {
  renderLibrary()
  openAll()
  expect(screen.getAllByText("Pricing site").length).toBeGreaterThan(0)
  expect(windowState.calls.length).toBeGreaterThan(0)
  expect(windowState.calls.every(call => call.params === null)).toBe(true)
  expect(screen.queryByRole("navigation", { name: "Artifact pages" })).toBeNull()
})

it("with the server catalog flag, All shows the server's window, its total and pages through it", () => {
  vi.stubEnv("NEXT_PUBLIC_ARTIFACTS_SERVER_CATALOG", "true")
  windowState.pages = [wire({ slug: "server-only", id: "page-server-only", name: "Server window row", artifact_kind: "project" })]
  windowState.total = 120
  renderLibrary()
  openAll()
  expect(screen.getAllByText("Server window row").length).toBeGreaterThan(0)
  expect(screen.queryByText("Partner brief")).toBeNull()
  const last = () => windowState.calls[windowState.calls.length - 1]
  expect(new URLSearchParams(last().params!).get("empty")).toBe("exclude")
  expect(last()).toMatchObject({ offset: 0, limit: 50 })
  const pager = screen.getByRole("navigation", { name: "Artifact pages" })
  expect(within(pager).getByText("1–1 of 120")).toBeTruthy()
  fireEvent.click(within(pager).getByRole("button", { name: "Next" }))
  expect(last()).toMatchObject({ offset: 50, limit: 50 })
})

const serverOn = () => { vi.stubEnv("NEXT_PUBLIC_ARTIFACTS_SERVER_CATALOG", "true") }
const listedNames = () => shelfCards().map(row => within(row).getByRole("heading").textContent)

it.each([
  ["name", [wire({ slug: "alpha", id: "page-alpha", name: "Alpha", artifact_kind: "word", updated_at: "2026-10-20T10:00:00Z" }), wire({ slug: "zulu", id: "page-zulu", name: "Zulu", artifact_kind: "word", updated_at: "2026-10-30T10:00:00Z" })], ["Alpha", "Zulu"]],
] as const)("a server window keeps the server's %s order, never re-sorted by update time", (sort, pages, want) => {
  serverOn()
  windowState.pages = [...pages]
  windowState.total = 2
  renderLibrary()
  openAll()
  pickOrder("Sort by", sort === "name" ? "Name" : "Last edited")
  fireEvent.click(screen.getByRole("radio", { name: "Gallery" }))
  expect(new URLSearchParams(windowState.calls[windowState.calls.length - 1].params!).get("sort")).toBe(sort)
  expect(listedNames()).toEqual(want)
})

// #5152: the server sorts by storage kind; the UI kind (an interactive app is an App) is derived in the browser.
it("sorts by kind in the browser, in the UI kinds' order, even with the server catalog on", () => {
  serverOn()
  state.pages = [
    wire({ slug: "memo", id: "page-memo", name: "Newer word", artifact_kind: "word", updated_at: "2026-10-30T10:00:00Z" }),
    wire({ slug: "showcase", id: "page-showcase", name: "Showcase", artifact_kind: "project", artifact_profile: "interactive", updated_at: "2026-10-25T10:00:00Z" } as Partial<WirePage>),
    wire({ slug: "sales", id: "page-sales", name: "Sales", artifact_kind: "dashboard", updated_at: "2026-10-20T10:00:00Z" }),
  ]
  renderLibrary()
  openAll()
  pickOrder("Sort by", "Kind")
  fireEvent.click(screen.getByRole("radio", { name: "Gallery" }))
  expect(windowState.calls[windowState.calls.length - 1].params).toBeNull()
  expect(listedNames()).toEqual(["Showcase", "Sales", "Newer word"])
})

// #5152 review: a design system is a Design, and both open read-only
// while Design is off, so the browser and the server catalog list them.
it.each([["browser", false], ["server catalog", true]] as const)("lists Designs and design systems while Design is off (%s)", (_mode, server) => {
  if (server) serverOn()
  const rows = [
    wire({ slug: "tokens", id: "page-tokens", name: "Tokens", artifact_kind: "project", artifact_profile: "design_system" } as Partial<WirePage>),
    wire({ slug: "canvas", id: "page-canvas", name: "Checkout canvas", artifact_kind: "design" }),
    wire({ slug: "site", id: "page-site", name: "Pricing site", artifact_kind: "project" }),
  ]
  state.pages = rows
  windowState.pages = rows
  windowState.total = windowState.pages.length
  renderLibrary()
  openAll()
  fireEvent.click(screen.getByRole("radio", { name: "Gallery" }))
  expect([...listedNames()].sort()).toEqual(["Checkout canvas", "Pricing site", "Tokens"])
  if (server) expect(new URLSearchParams(windowState.calls[windowState.calls.length - 1].params!).get("kind")).toBeNull()
})

it("moves to the last page when the total shrinks under the current offset, so nothing becomes unreachable", () => {
  serverOn()
  windowState.pages = [wire({ slug: "last", id: "page-last", name: "Last one", artifact_kind: "project" })]
  windowState.total = 51
  const view = renderLibrary()
  openAll()
  fireEvent.click(within(screen.getByRole("navigation", { name: "Artifact pages" })).getByRole("button", { name: "Next" }))
  expect(windowState.calls[windowState.calls.length - 1]).toMatchObject({ offset: 50 })
  // The last item was archived: the same offset now reads nothing, and only 50 remain.
  windowState.pages = []
  windowState.total = 50
  view.rerender(withQuery(<ArtifactsLibrary workspaceId="ws1" item={state.item} onSelect={state.select} />))
  expect(windowState.calls[windowState.calls.length - 1]).toMatchObject({ offset: 0 })
})

it("asks the server for archived and test-made items, which it leaves out by default", () => {
  renderLibrary()
  // Without them the Archive and Test items views stay empty against the real API (#4444).
  expect(state.pagesArgs).toEqual(["ws1", undefined, { archived: "include", testItems: "include" }])
})

/** A quiet row in the list: its disclosure button, named by the artifact first. */
const rowButton = (name: string) => screen.getByRole("button", { name: new RegExp(`^${name}\\b`), expanded: false })
const openRowDetail = (name: string) => { fireEvent.click(rowButton(name)); return screen.getByRole("region", { name }) }

it("opens on All artifacts (no Home): each artifact once, the row of kinds filters it, and New offers what can be made", () => {
  renderLibrary()
  expect(screen.getByRole("heading", { level: 1, name: "All artifacts" })).toBeTruthy()
  expect(screen.getByRole("tab", { name: /All artifacts/ }).getAttribute("aria-selected")).toBe("true")
  expect(screen.getAllByRole("button", { name: "Open Partner brief" })).toHaveLength(1)
  // A fresh library with nothing failed, stale or recovered has nothing that needs attention: unshared is not a reason.
  expect(screen.queryByRole("region", { name: "Needs attention" })).toBeNull()
  // One row of kinds over the list; the panel does not repeat it.
  expect(screen.getAllByRole("button", { name: /^Sheets/ })).toHaveLength(1)
  fireEvent.click(within(screen.getByRole("group", { name: "Show kind" })).getByRole("button", { name: "Sheets" }))
  expect(within(screen.getByRole("list", { name: "Artifacts" })).getAllByRole("listitem").map(item => item.textContent)).toEqual([expect.stringContaining("Price model")])
  fireEvent.click(screen.getByRole("radio", { name: "Table" }))
  expect(screen.getByRole("table")).toBeTruthy()
  const menu = openNewMenu()
  fireEvent.click(within(menu).getByRole("button", { name: /All kinds/ }))
  expect(within(screen.getByRole("region", { name: "All kinds" })).getByRole("button", { name: "New App" })).toBeTruthy()
  expect(within(screen.getByRole("region", { name: "All kinds" })).getByRole("button", { name: "New Word" })).toBeTruthy()
  // What this workspace cannot make stays visible with the reason, never as a working entry.
  expect(within(menu).getByRole("button", { name: "New Sheet" })).toHaveAttribute("aria-disabled", "true")
  fireEvent.click(within(menu).getByRole("button", { name: "New Sheet" }))
  expect(screen.queryByRole("dialog", { name: "New artifact" })).toBeNull()
  fireEvent.click(within(menu).getByRole("button", { name: "New Word" }))
  expect(screen.getByRole("dialog", { name: "New artifact" }).dataset.kind).toBe("word")
})

it("the path names the view, the folder and the kind, and every crumb but the last opens its level", () => {
  state.folders = [{ id: "f1", slug: "lab", name: "Lab", pageCount: 1 }]
  const change = vi.fn()
  render(withQuery(<ArtifactsLibrary workspaceId="ws1" item={null} onSelect={state.select} onFiltersChange={change}
    filters={{ view: "mine", q: "", kinds: ["word"], access: [], version: [], owners: [], folder: "lab" }} />))
  expect(screen.getByRole("heading", { level: 1, name: "Mine › Lab › Word" })).toBeTruthy()
})

it("never offers a parked kind, even when the server could create it", () => {
  state.caps = { projects: true, dashboards: true, slides: true, docs: true, designs: true, documents: true, pages: true }
  renderLibrary(); const menu = openNewMenu()
  fireEvent.click(within(menu).getByRole("button", { name: /All kinds/ }))
  for (const name of ["New Docs", "New Slides", "New Design"]) expect(within(menu).queryByRole("button", { name })).toBeNull()
  expect(within(menu).getByRole("button", { name: "New Word" })).toBeTruthy()
})
it("does not offer New artifact to a caller without Page creation access",()=>{
  state.caps={pages:false};renderLibrary();expect(screen.queryByRole("button",{name:"New artifact"})).toBeNull()
})

it("Needs attention is a short list in the panel: a failed refresh and a recovered draft, never an unshared item", () => {
  state.pages = [
    ...state.pages,
    wire({ slug: "ops", id: "page-ops", name: "Ops board", panel_count: 3, has_application: true, failed_panels: 1 } as Partial<WirePage>),
    wire({ slug: "memo", id: "page-memo", name: "Memo", artifact_kind: "word", has_document: true, native_craft_application: "wordcraft" } as Partial<WirePage>),
  ]
  // A draft this person's browser kept for the native Word (u1, ws1, by Page reference).
  drafts.add("u1:ws1:@page-memo")
  try {
    renderLibrary()
  asList()
    const section = screen.getByRole("region", { name: "Needs attention" })
    const rows = within(section).getAllByRole("button").filter(button => button.dataset.attention)
    expect(rows.map(button => button.textContent)).toEqual(["Your recovered draftMemo", "Refresh failedOps board"])
    // The list says it once, by the row's dot, not with a second block of cards.
    expect(screen.getByRole("button", { name: /^Needs attention: Ops board/, expanded: false }).textContent).toContain("Refresh failed")
    fireEvent.click(rows[0])
    expect(state.select).toHaveBeenCalledWith("page-memo")
    fireEvent.click(within(section).getByRole("button", { name: /All/ }))
    expect(screen.getByRole("tab", { name: /Needs attention/ }).getAttribute("aria-selected")).toBe("true")
  } finally { drafts.clear() }
})

it("New artifact in the bar opens the dialog in the folder being looked at", () => {
  state.folders = [{ id: "f1", slug: "sales", name: "Sales", pageCount: 1 }]
  state.pages = [wire({ slug: "site", name: "Pricing site", artifact_kind: "project", folder: { slug: "sales", name: "Sales" } } as Partial<WirePage>)]
  renderLibrary()
  fireEvent.click(screen.getByRole("button", { name: /^Sales/ }))
  newFrom("New App")
  const dialog = screen.getByRole("dialog", { name: "New artifact" })
  expect([dialog.dataset.kind, dialog.dataset.folder]).toEqual(["project", "sales"])
})

it("does not offer New artifact to a member who cannot create Pages, whatever the server serves (#4534)", () => {
  // A Viewer: projects are available to read, Dashboards and Slides are built in, but no role or page.create.
  state.caps = { projects: true, dashboards: true, slides: true, documents: true, designs: true, pages: false }
  const view = renderLibrary()
  expect(screen.queryByRole("button", { name: "New artifact" })).toBeNull()
  expect(screen.queryByRole("button", { name: /^New / })).toBeNull()
  view.unmount()
  state.pages = []
  renderLibrary()
  expect(screen.getByText("No artifacts yet")).toBeTruthy()
  expect(screen.queryByRole("button", { name: "New artifact" })).toBeNull()
  expect(screen.getByText("Ask an agent in Chat to make an app or a document.")).toBeTruthy()
})

it("offers New artifact in the bar, on Home and in the empty state to a member who can create", () => {
  state.caps = { projects: true, dashboards: true, slides: true, documents: true, docs: false, designs: true, pages: true }
  const view = renderLibrary()
  expect(screen.getAllByRole("button", { name: "New artifact" })).toHaveLength(1)
  const menu = openNewMenu()
  expect(within(menu).getByRole("button", { name: "New App" })).toBeTruthy()
  expect(within(menu).queryByRole("button", { name: "New Dashboard" })).toBeNull()
  expect(within(menu).queryByRole("button", { name: "New Docs" })).toBeNull()
  view.unmount()
  state.pages = []
  renderLibrary()
  expect(screen.getAllByRole("button", { name: "New artifact" })).toHaveLength(2)
})

it("a just-created artifact opens by its slug, never as an ID, so it does not land on not available", () => {
  renderLibrary()
  newFrom("New App")
  fireEvent.click(screen.getByRole("button", { name: "Create" }))
  // The new item is not in the list yet; the route opens it by slug and moves to its ID once it resolves.
  expect(state.select).toHaveBeenCalledWith(null, "fresh-design")
  expect(state.select).not.toHaveBeenCalledWith("fresh-design")
})

it("opens a just-created artifact with a confirmed ID at its own address, never by slug first (#4902)", () => {
  // By slug, the library mounted the native editor (whose admission refreshes
  // the session) and the exported build then reloaded the page as
  // /artifacts/<id> mid-refresh, which signed the person out.
  renderLibrary()
  newFrom("New App")
  fireEvent.click(screen.getByRole("button", { name: "Create with ID" }))
  expect(state.select).toHaveBeenCalledWith("page-id-1")
  expect(state.select).not.toHaveBeenCalledWith(null, "fresh-sheet")
})

it("searches with operators, filters by kind with counts and switches to a table", () => {
  renderLibrary()
  fireEvent.change(screen.getByRole("textbox", { name: "Search artifacts" }), { target: { value: "kind:project" } })
  expect(within(screen.getByRole("list", { name: "Artifacts" })).getAllByRole("listitem")).toHaveLength(2)
  fireEvent.change(screen.getByRole("textbox", { name: "Search artifacts" }), { target: { value: "kind:dashboard" } })
  expect(within(screen.getByRole("list", { name: "Artifacts" })).getAllByRole("listitem").map(item => item.textContent)).toEqual([expect.stringContaining("Weekly report")])
  fireEvent.change(screen.getByRole("textbox", { name: "Search artifacts" }), { target: { value: "" } })
  fireEvent.click(screen.getByRole("button", { name: /^Sheets/ }))
  expect(within(screen.getByRole("list", { name: "Artifacts" })).getAllByRole("listitem").map(item => item.textContent)).toEqual([expect.stringContaining("Price model")])
  fireEvent.click(screen.getByRole("button", { name: /^Sheets/ }))
  fireEvent.click(screen.getByRole("radio", { name: "Table" }))
  const rows = within(screen.getByRole("table")).getAllByRole("row")
  expect(rows).toHaveLength(5)
  expect(within(rows[1]).getByText("v2")).toBeTruthy()
})

it("a click opens the detail under the row; the list stays with its filter and Open opens the artifact", () => {
  render(withQuery(<ArtifactsLibrary workspaceId="ws1" item={null} onSelect={state.select} filters={{ view: "all", q: "", kinds: ["word", "sheet"], access: [], version: [], owners: [], folder: null }} />))
  asList()
  const detail = openRowDetail("Partner brief")
  expect(state.select).not.toHaveBeenCalled()
  // No side peek (Harbor 4, rule 4).
  expect(screen.queryByRole("complementary", { name: "Preview" })).toBeNull()
  expect(within(detail).getAllByRole("term").map(term => term.textContent)).toEqual(["Version", "Folder", "Who can open", "Owner"])
  expect(within(screen.getByRole("list", { name: "Artifacts" })).getAllByRole("listitem").map(row => row.textContent)).toEqual([
    expect.stringContaining("Partner brief"), expect.stringContaining("Price model"),
  ])
  fireEvent.click(within(detail).getByRole("button", { name: /^Open$/ }))
  expect(state.select).toHaveBeenCalledWith("page-brief")
})

it("the row's detail shares and stars the item, and one row is open at a time", () => {
  renderLibrary()
  asList()
  const detail = openRowDetail("Price model")
  fireEvent.click(within(detail).getByRole("button", { name: "Share" }))
  expect(screen.getByRole("dialog", { name: "Share Price model" })).toBeTruthy()
  fireEvent.click(within(detail).getByRole("button", { name: "Star" }))
  expect(within(screen.getByRole("region", { name: "Price model" })).getByRole("button", { name: "Starred" }).getAttribute("aria-pressed")).toBe("true")
  openRowDetail("Partner brief")
  expect(screen.queryByRole("region", { name: "Price model" })).toBeNull()
})

it("J and K open each row's detail, Enter on it opens the artifact, Escape closes the row", () => {
  renderLibrary()
  asList()
  fireEvent.keyDown(window, { key: "j" })
  expect(screen.getByRole("region", { name: "Pricing site" })).toBeTruthy()
  fireEvent.keyDown(window, { key: "j" })
  expect(screen.getByRole("region", { name: "Partner brief" })).toBeTruthy()
  expect(document.activeElement?.textContent).toMatch(/^Partner brief/)
  fireEvent.keyDown(window, { key: "k" })
  expect(screen.getByRole("region", { name: "Pricing site" })).toBeTruthy()
  fireEvent.keyDown(document.body, { key: "Escape" })
  expect(screen.queryByRole("region", { name: "Pricing site" })).toBeNull()
  expect(state.select).not.toHaveBeenCalled()
  fireEvent.keyDown(window, { key: "j" })
  fireEvent.keyDown(document.activeElement as HTMLElement, { key: "Enter" })
  expect(state.select).toHaveBeenLastCalledWith("page-brief")
})

it("gallery cards open the artifact at once", () => {
  renderLibrary()
  fireEvent.click(screen.getByRole("radio", { name: "Gallery" }))
  fireEvent.click(screen.getByRole("button", { name: "Open Partner brief" }))
  expect(state.select).toHaveBeenCalledWith("page-brief")
})

it("rows keep their checkboxes without a Select toggle", () => {
  renderLibrary()
  asList()
  openAll()
  expect(screen.getByRole("checkbox", { name: "Select Partner brief" })).toBeTruthy()
  expect(screen.queryByRole("button", { name: /^Select$/ })).toBeNull()
})

it("a project detail opens the project preview", () => {
  state.item = "page-site"
  renderLibrary()
  // The frame names it once, in the header's title menu; the body is the viewer.
  expect(screen.queryByRole("heading", { level: 1, name: "Pricing site" })).toBeNull()
  expect(screen.getByRole("button", { name: "Pricing site, artifact menu" })).toBeTruthy()
  expect(document.querySelector("[data-artifact-frame]")?.getAttribute("data-artifact-frame")).toBe("app")
  expect(screen.getByTestId("viewer-provider").dataset).toMatchObject({ slug: "site", tab: "preview" })
  expect(screen.getByTestId("viewer-panel")).toBeTruthy()
  fireEvent.click(screen.getByRole("button", { name: "All artifacts" }))
  expect(state.select).toHaveBeenCalledWith(null)
})

it("opens a project in the frame whatever the availability read says, never in the old project view or on Pages", () => {
  state.projectsOn = false
  state.item = "page-site"
  const { container } = renderLibrary()
  expect(screen.getByTestId("viewer-panel")).toBeTruthy()
  expect(screen.queryByTestId("project-view")).toBeNull()
  expect(screen.queryByRole("link", { name: /Open full view|Open in Pages|Open page/ })).toBeNull()
  expect(container.querySelector('a[href^="/pages"]')).toBeNull()
})

it("offers Edit source on a project only to someone who may write, and opens the source editor in the frame", async () => {
  state.projectsOn = false
  state.item = "page-site"
  hosted.canWrite = true
  const onEdit = vi.fn()
  try {
    render(withQuery(<ArtifactsLibrary workspaceId="ws1" item={state.item} onSelect={state.select} onEditChange={onEdit} />))
    await openTitleMenu("Pricing site")
    fireEvent.click(await screen.findByRole("menuitem", { name: /Edit source/ }))
    expect(onEdit).toHaveBeenCalledWith(true)
    expect(screen.getByTestId("project-view").dataset.readOnly).toBe("false")
  } finally { hosted.canWrite = false }
  cleanup()
  renderLibrary()
  await openTitleMenu("Pricing site")
  await screen.findByRole("menuitem", { name: /Move to folder/ })
  expect(screen.queryByRole("menuitem", { name: /Edit source/ })).toBeNull()
})

it.each([true, false])("?edit=1 opens the App source editor inside the frame (project viewer %s)", projectsOn => {
  state.projectsOn = projectsOn
  render(withQuery(<ArtifactsLibrary workspaceId="ws1" item="page-site" version={3} onSelect={state.select} edit />))
  expect(screen.getByTestId("project-view").dataset).toMatchObject({ slug: "@page-site", readOnly: "false", version: "3" })
  expect(screen.queryByTestId("viewer-panel")).toBeNull()
})

it.each([false, true])("Done editing respects the Page editor's decision to stay (mobile %s)", async mobile => {
  state.mobile = mobile
  requestDone.mockReset().mockReturnValueOnce(false)
  const width = vi.spyOn(HTMLElement.prototype, "clientWidth", "get").mockReturnValue(mobile ? 390 : 1200)
  const onEdit = vi.fn()
  render(withQuery(<ArtifactsLibrary workspaceId="ws1" item="page-weekly" onSelect={state.select} edit onEditChange={onEdit} />))
  width.mockRestore()
  const frame = document.querySelector("[data-artifact-frame]")
  expect(frame).toHaveAttribute("data-layout", mobile ? "phone" : "desktop")
  expect(frame).toHaveAttribute("data-header-room", mobile ? "least" : "full")
  await openTitleMenu("Weekly report")
  fireEvent.click(await screen.findByRole("menuitem", { name: /Done editing/ }))
  expect(requestDone).toHaveBeenCalled()
  expect(onEdit).not.toHaveBeenCalled()
  expect(screen.getByTestId("page-editor")).toBeInTheDocument()
})

it("?edit=1 opens the panel editor inside the frame, and Done editing returns to the view", async () => {
  const onEdit = vi.fn()
  render(withQuery(<ArtifactsLibrary workspaceId="ws1" item="page-weekly" onSelect={state.select} edit onEditChange={onEdit} />))
  expect(screen.getByTestId("page-editor").dataset.page).toBe("page-weekly")
  expect(screen.queryByTestId("page-content")).toBeNull()
  await openTitleMenu("Weekly report")
  fireEvent.click(await screen.findByRole("menuitem", { name: /Done editing/ }))
  expect(onEdit).toHaveBeenLastCalledWith(false)
  expect(screen.getByTestId("page-content").dataset.page).toBe("page-weekly")
})

it("a panel Page offers Edit, which opens its editor in place", async () => {
  state.item = "page-weekly"
  renderLibrary()
  await openTitleMenu("Weekly report")
  fireEvent.click(await screen.findByRole("menuitem", { name: /^Edit$/ }))
  expect(screen.getByTestId("page-editor").dataset.page).toBe("page-weekly")
  fireEvent.click(screen.getByRole("button", { name: "Back to view" }))
  expect(screen.getByTestId("page-content")).toBeTruthy()
})

it("a panel Page the person only reads offers no Edit", async () => {
  pageContent.canWrite = false
  try {
    state.item = "page-weekly"
    renderLibrary()
    await openTitleMenu("Weekly report")
    expect(await screen.findByRole("menuitem", { name: /Move to folder/ })).toBeTruthy()
    expect(screen.queryByRole("menuitem", { name: /^Edit$/ })).toBeNull()
  } finally { pageContent.canWrite = true }
})

it("a Word detail shows the saved document read-only, never an editor", () => {
  state.item = "page-brief"
  renderLibrary()
  expect(screen.getByRole("region", { name: "Partner brief, saved version" })).toBeTruthy()
  expect(state.reads.at(-1)).toMatchObject({ enabled: true, target: { pageId: "page-brief", type: "document", mode: "latest", workspaceId: "ws1" } })
})

it.each(["unavailable", "error"])("an old-editor Word that answers %s says so plainly, and the list still works", status => {
  state.pages.push(wire({ slug: "old", id: "page-old", name: "Old contract", has_document: true }))
  state.readStatus = status
  state.item = "page-old"
  renderLibrary()
  expect(screen.getByRole("status")).toHaveTextContent("This document is from an older version of the editor and does not open here.")
  expect(screen.getByRole("status").textContent).not.toMatch(/engine|503|service/i)
  // Nothing next to it sends the reader to an editor that cannot open it.
  expect(screen.queryByText(/Edit it in its editor/)).toBeNull()
  fireEvent.click(screen.getByRole("button", { name: "All artifacts" }))
  expect(state.select).toHaveBeenCalledWith(null)
})

it("a native Word whose service is down says the service is down", () => {
  state.readStatus = "unavailable"
  state.item = "page-brief"
  renderLibrary()
  expect(screen.getByRole("status")).toHaveTextContent("The document service is not answering right now")
})

it("other kinds do not read a document; an older workbook shows its own preview in the frame", () => {
  state.item = "page-model"
  renderLibrary()
  expect(screen.getByTestId("legacy-workbook").dataset.page).toBe("page-model")
  expect(screen.queryByRole("region", { name: /saved version/ })).toBeNull()
  expect(state.reads.every(read => !read.enabled)).toBe(true)
})

it("a panel Page shows its content in the detail, never a way out to Pages", () => {
  state.item = "page-weekly"
  renderLibrary()
  expect(screen.queryByTestId("lock-bar")).toBeNull()
  expect(screen.getByTestId("page-content").dataset.page).toBe("page-weekly")
  expect(screen.queryByRole("link", { name: /Open page|Open in Pages/ })).toBeNull()
})

it("an unknown or removed item falls back to the gallery", () => {
  state.item = "page-gone"
  renderLibrary()
  expect(screen.getByText("This artifact is not available.")).toBeTruthy()
  expect(state.accessRefs.at(-1)).toBe("@page-gone")
})

it("explains a chat's file opened by its address and leads back to the library", () => {
  state.access = "chatfile"
  render(withQuery(<ArtifactsLibrary workspaceId="ws1" item="page-gone" onSelect={state.select} />))
  expect(screen.getByText("This file belongs to a chat. Open it from that chat.")).toBeInTheDocument()
  expect(screen.queryByLabelText("Loading artifact")).toBeNull()
  fireEvent.click(screen.getByRole("button", { name: "All artifacts" }))
  expect(state.select).toHaveBeenCalledWith(null)
})

it.each([
  ["signedout", "Sign in to open this artifact"],
  ["denied", "You don’t have access"],
  ["missing", "This artifact doesn’t exist"],
])("an address the catalog lacks shows the %s gate the server answers", (access, heading) => {
  state.access = access
  state.item = "page-gone"
  renderLibrary()
  expect(screen.getByRole("heading", { name: heading })).toBeTruthy()
  fireEvent.click(screen.getAllByRole("button", { name: /Back to Artifacts|All artifacts/ })[0])
  expect(state.select).toHaveBeenCalledWith(null)
})

it.each([
  ["signedout", "Sign in to open this artifact"],
  ["denied", "You don’t have access"],
  ["missing", "This artifact doesn’t exist"],
])("an open artifact shows the %s gate also when the server refuses the whole catalog", (access, heading) => {
  state.item = "page-brief"
  const view = renderLibrary()
  // Taken out of the workspace while it is open: the next read of the catalog is refused.
  state.pages = []; state.error = "Not a member of this workspace"; state.access = "loading"
  view.rerender(withQuery(<ArtifactsLibrary workspaceId="ws1" item={state.item} onSelect={state.select} />))
  expect(screen.getByLabelText("Loading artifact")).toBeTruthy()
  expect(screen.queryByText("Artifacts could not be loaded")).toBeNull()
  state.access = access
  view.rerender(withQuery(<ArtifactsLibrary workspaceId="ws1" item={state.item} onSelect={state.select} />))
  expect(screen.getByRole("heading", { name: heading })).toBeTruthy()
  expect(screen.queryByText("Artifacts could not be loaded")).toBeNull()
  expect(screen.queryByRole("button", { name: "Try again" })).toBeNull()
})

it.each(["ok", "unknown"])("a catalog that failed offers Try again when the artifact's own answer is %s", access => {
  state.pages = []; state.error = "pages: 503"; state.access = access; state.item = "page-brief"
  const asked = ["artifact-access", "ws1", "@page-brief"]
  client.setQueryData(asked, { status: 200, chatFile: false })
  renderLibrary()
  fireEvent.click(screen.getByRole("button", { name: "Try again" }))
  expect(state.refresh).toHaveBeenCalled()
  expect(client.getQueryState(asked)?.isInvalidated).toBe(true)
})

it("an open artifact is a level of the panel: ‹ the list it came from, its name, and that list to move along", () => {
  state.item = "page-brief"
  renderLibrary()
  const level = document.querySelector<HTMLElement>("[data-slot=artifact-level]")!
  expect(within(level).getByRole("heading", { name: "Partner brief" })).toBeTruthy()
  // The list's own rows are not repeated: the level lists the siblings, marked where you are.
  const nav = within(level).getByRole("navigation", { name: "All artifacts" })
  expect(within(nav).getAllByRole("button").map(button => button.textContent?.replace(/\d.*$/, ""))).toEqual(["Pricing site", "Partner brief", "Price model", "Weekly report"])
  expect(within(nav).getByRole("button", { name: /^Partner brief/ }).getAttribute("aria-current")).toBe("page")
  fireEvent.click(within(nav).getByRole("button", { name: /^Price model/ }))
  expect(state.select).toHaveBeenLastCalledWith("page-model")
  fireEvent.click(within(level).getByRole("button", { name: "Back to All artifacts" }))
  expect(state.select).toHaveBeenLastCalledWith(null)
  // No pin any more: the panel's own collapse is the one control.
  expect(screen.queryByRole("button", { name: "Keep the panel open beside artifacts" })).toBeNull()
})

it("an open artifact's path leads to the list it was opened from, each crumb a link", () => {
  state.folders = [{ id: "f1", slug: "lab", name: "Lab", pageCount: 1 }]
  state.item = "page-brief"
  const list = vi.fn()
  render(withQuery(<ArtifactsLibrary workspaceId="ws1" item={state.item} onSelect={state.select} onList={list}
    filters={{ view: "mine", q: "", kinds: ["word"], access: [], version: [], owners: [], folder: "lab" }} />))
  const crumbs = [...document.querySelectorAll<HTMLElement>("[data-slot=frame-crumb]")]
  expect(crumbs.map(crumb => crumb.textContent)).toEqual(["Mine", "Lab", "Word"])
  // Where the bar is too narrow for the path, the top bar's Artifacts link leads back; a second arrow would only take the name's room.
  expect(document.querySelector("[data-slot=frame-back]")).toBeNull()
  fireEvent.click(crumbs[1])
  expect(list).toHaveBeenLastCalledWith({ view: "mine", q: "", kinds: [], access: [], version: [], owners: [], folder: "lab" })
  fireEvent.click(crumbs[2])
  expect(list).toHaveBeenLastCalledWith(expect.objectContaining({ view: "mine", kinds: ["word"], folder: "lab" }))
  // The name in the path is neutral; colour is only on previews.
  expect(document.querySelector("[data-slot=frame-title]")!.querySelector("[data-kind-tile]")?.getAttribute("data-neutral")).toBe("true")
})

it("an explicitly typed Dashboard opens the versioned viewer without a Craft lease", () => {
  // The backend-owned Page projection adds this typed kind; legacy panel dashboards stay in Pages.
  state.pages = [{ ...wire({ slug: "sales", name: "Sales", artifact_shared_version: 2 }), artifactKind: "dashboard" } as unknown as PageView]
  state.item = "sales"
  renderLibrary()
  expect(screen.getByTestId("viewer-panel")).toBeTruthy()
  // The viewer's Latest / Shared switch says which version is shared; the stage does not repeat it (Info in the drawer may).
  expect(within(document.querySelector<HTMLElement>("[data-artifact-stage]")!).queryByText("Shared v2")).toBeNull()
  expect(screen.queryByTestId("lock-bar")).toBeNull()
})

// Availability is false while loading and after a denied capability probe. It
// must never turn a server-typed artifact into a legacy panels link.
it.each(["project", "dashboard", "slides"] as const)("keeps %s routed through its backend across gallery, table and detail", artifact_kind => {
  state.pages = [wire({ id: "owner-page", slug: "ordinary-owner-page", name: "Owner artifact", artifact_kind })]
  state.projectsOn = false
  const view = renderLibrary()
  asList()
  openAll()
  fireEvent.click(within(openRowDetail("Owner artifact")).getByRole("button", { name: /^Open$/ }))
  expect(state.select).toHaveBeenLastCalledWith("owner-page")
  state.select.mockReset()
  fireEvent.click(screen.getByRole("radio", { name: "Gallery" }))
  fireEvent.click(screen.getByRole("button", { name: "Open Owner artifact" }))
  expect(state.select).toHaveBeenLastCalledWith("owner-page")
  state.select.mockReset()
  fireEvent.click(screen.getByRole("radio", { name: "Table" }))
  fireEvent.click(screen.getByRole("button", { name: "Owner artifact" }))
  expect(state.select).toHaveBeenLastCalledWith("owner-page")
  state.item = "owner-page"
  view.rerender(withQuery(<ArtifactsLibrary workspaceId="ws1" item={state.item} onSelect={state.select} />))
  // Its own view inside the frame: never the old project view and never a link out.
  expect(screen.queryByTestId("project-view")).toBeNull()
  expect(Boolean(screen.queryByTestId("viewer-panel"))).toBe(artifact_kind !== "slides")
  expect(screen.queryByRole("link", { name: /Open full view/ })).toBeNull()
})

it.each(["word", "sheet"] as const)("never links a native %s out to Pages", artifact_kind => {
  state.pages = [wire({ id: "native-page", slug: "saved-native", name: "Native document", artifact_kind })]
  state.projectsOn = false; state.item = "native-page"
  const { container } = renderLibrary()
  expect(screen.queryByRole("link", { name: /Open full view/ })).toBeNull()
  expect(container.querySelector('a[href^="/pages"]')).toBeNull()
})

it("shows a legacy deck in the frame, never in its old Page reader", () => {
  state.pages = [wire({ id: "legacy-page", slug: "legacy-slides", name: "Legacy deck", has_slides: true })]
  state.item = "legacy-page"
  const { container } = renderLibrary()
  expect(screen.getByTestId("legacy-deck").dataset.page).toBe("legacy-page")
  expect(screen.queryByRole("link", { name: /Open full view/ })).toBeNull()
  expect(container.querySelector('a[href^="/pages"]')).toBeNull()
})

it("J and K move between items, a click on the open row closes it, Escape leaves the detail, never from a field", () => {
  const view = renderLibrary()
  asList()
  openAll()
  fireEvent.keyDown(window, { key: "j" })
  expect(document.activeElement?.textContent).toMatch(/^Pricing site/)
  fireEvent.keyDown(window, { key: "j" })
  fireEvent.keyDown(window, { key: "j" })
  fireEvent.keyDown(window, { key: "k" })
  expect(document.activeElement?.textContent).toMatch(/^Partner brief/)
  fireEvent.click(document.activeElement as HTMLElement)
  expect(screen.queryByRole("region", { name: "Partner brief" })).toBeNull()
  const search = screen.getByRole("textbox", { name: "Search artifacts" })
  search.focus()
  fireEvent.keyDown(search, { key: "j" })
  expect(document.activeElement).toBe(search)
  state.item = "page-brief"
  view.rerender(withQuery(<ArtifactsLibrary workspaceId="ws1" item={state.item} onSelect={state.select} />))
  fireEvent.keyDown(document.body, { key: "Escape" })
  expect(state.select).toHaveBeenLastCalledWith(null)
})

const openTitleMenu = (name: string) => act(async () => {
  fireEvent.pointerDown(screen.getByRole("button", { name: `${name}, artifact menu` }), { button: 0, ctrlKey: false })
})

it("remembers what was opened and starred, per person, in Recently opened and Favorites", async () => {
  state.item = "page-brief"
  const view = renderLibrary()
  await openTitleMenu("Partner brief")
  fireEvent.click(await screen.findByRole("menuitem", { name: /Add to favorites/ }))
  await openTitleMenu("Partner brief")
  expect(await screen.findByRole("menuitem", { name: /Remove from favorites/ })).toBeTruthy()
  fireEvent.keyDown(document.activeElement ?? document.body, { key: "Escape" })
  state.item = null
  view.rerender(withQuery(<ArtifactsLibrary workspaceId="ws1" item={state.item} onSelect={state.select} />))
  fireEvent.click(screen.getByRole("tab", { name: /Recently opened/ }))
  expect(within(screen.getByRole("list", { name: "Artifacts" })).getAllByRole("listitem").map(item => item.textContent)).toEqual([expect.stringContaining("Partner brief")])
  fireEvent.click(screen.getByRole("tab", { name: /^Favorites/ }))
  expect(within(screen.getByRole("list", { name: "Artifacts" })).getAllByRole("listitem").map(item => item.textContent)).toEqual([expect.stringContaining("Partner brief")])
})

it("each kind wears its colour and the gallery draws a thumbnail per kind", () => {
  renderLibrary()
  openAll()
  fireEvent.click(screen.getByRole("radio", { name: "Gallery" }))
  const thumbs = [...document.querySelectorAll("[data-thumb]")].map(node => node.getAttribute("data-thumb"))
  expect(thumbs).toEqual(["app", "word", "sheet", "app"])
})

it("selecting rows in the list opens the bulk bar with exactly those items", () => {
  state.item = null
  render(withQuery(<ArtifactsLibrary workspaceId="ws1" item={null} onSelect={state.select} filters={{ view: "all", q: "", kinds: [], access: [], version: [], owners: [], folder: null }} />))
  asList()
  expect(screen.queryByRole("toolbar", { name: "Bulk actions" })).toBeNull()
  fireEvent.click(screen.getByRole("checkbox", { name: "Select Partner brief" }))
  fireEvent.click(screen.getByRole("checkbox", { name: "Select Pricing site" }))
  expect(screen.getByRole("toolbar", { name: "Bulk actions" }).dataset.slugs).toBe("site,brief")
  fireEvent.click(screen.getByRole("checkbox", { name: "Select Pricing site" }))
  expect(screen.getByRole("toolbar", { name: "Bulk actions" }).dataset.slugs).toBe("brief")
})

it("after a bulk action only what failed stays selected", () => {
  state.item = null
  render(withQuery(<ArtifactsLibrary workspaceId="ws1" item={null} onSelect={state.select} filters={{ view: "all", q: "", kinds: [], access: [], version: [], owners: [], folder: null }} />))
  asList()
  fireEvent.click(screen.getByRole("checkbox", { name: "Select Partner brief" }))
  fireEvent.click(screen.getByRole("checkbox", { name: "Select Pricing site" }))
  fireEvent.click(screen.getByRole("button", { name: "Finish bulk" }))
  expect(screen.getByRole("toolbar", { name: "Bulk actions" }).dataset.slugs).toBe("brief")
  fireEvent.click(screen.getByRole("button", { name: "Finish bulk" }))
  expect(screen.queryByRole("toolbar", { name: "Bulk actions" })).toBeNull()
})

it("a new search is a new list: the selection made before it is dropped", () => {
  state.item = null
  const f = { view: "all" as const, q: "", kinds: [], access: [], version: [], owners: [], folder: null }
  const { rerender } = render(withQuery(<ArtifactsLibrary workspaceId="ws1" item={null} onSelect={state.select} filters={f} />))
  asList()
  fireEvent.click(screen.getByRole("checkbox", { name: "Select Partner brief" }))
  expect(screen.getByRole("toolbar", { name: "Bulk actions" })).toBeTruthy()
  rerender(withQuery(<ArtifactsLibrary workspaceId="ws1" item={null} onSelect={state.select} filters={{ ...f, q: "brief" }} />))
  expect(screen.queryByRole("toolbar", { name: "Bulk actions" })).toBeNull()
})

it("a detail offers Share, Move and access in its Info drawer", async () => {
  state.item = "page-model"
  renderLibrary()
  // Access is read only once Info opens: an open artifact never asks for its grants unasked.
  expect(screen.queryByRole("region", { name: "Access to Price model" })).toBeNull()
  await openTitleMenu("Price model")
  expect(await screen.findByRole("menuitem", { name: /Move to folder/ })).toBeTruthy()
  fireEvent.click(screen.getByRole("menuitem", { name: /^Info/ }))
  expect(within(screen.getByRole("complementary", { name: "Info" })).getByRole("region", { name: "Access to Price model" })).toBeTruthy()
  fireEvent.click(screen.getByRole("button", { name: "Share" }))
  expect(screen.getByRole("dialog", { name: "Share Price model" })).toBeTruthy()
})

it("a chosen folder has its settings", () => {
  state.folders = [{ id: "f1", slug: "sales", name: "Sales", pageCount: 1 }]
  render(withQuery(<ArtifactsLibrary workspaceId="ws1" item={null} onSelect={state.select} filters={{ view: "all", q: "", kinds: [], access: [], version: [], owners: [], folder: "sales" }} />))
  fireEvent.click(screen.getByRole("button", { name: "Folder settings" }))
  expect(screen.getByRole("dialog", { name: "Settings for Sales" })).toBeTruthy()
})

// #4898: New artifact → Page with panels makes a blank Page; it must not vanish
// from the library the person made it in, and hidden blanks are pointed to.
it("keeps a blank Page the person just created in the library and points to hidden blank items", () => {
  state.pages = [wire({ slug: "fresh-design", id: "page-fresh", name: "UX walkthrough page" })]
  renderLibrary()
  expect(screen.getByText("No artifacts yet")).toBeTruthy()
  expect(screen.getByText(/1 blank item is in Empty/)).toBeTruthy()
  fireEvent.click(screen.getByRole("button", { name: "Show empty (1)" }))
  expect(screen.getAllByText("UX walkthrough page").length).toBeGreaterThan(0)
  cleanup()

  renderLibrary()
  newFrom("New App")
  fireEvent.click(within(screen.getByRole("dialog", { name: "New artifact" })).getByRole("button", { name: "Create" }))
  expect(state.select).toHaveBeenCalledWith(null, "fresh-design")
  expect(screen.queryByText("No artifacts yet")).toBeNull()
  expect(screen.getAllByText("UX walkthrough page").length).toBeGreaterThan(0)
})

// #4471 review: the server's empty=exclude cannot see what this person made
// here, so with the server catalog on, All must still keep their blank Page.
it("with the server catalog flag, All keeps a blank Page the person just created", () => {
  serverOn()
  state.pages = [wire({ slug: "fresh-design", id: "page-fresh", name: "UX walkthrough page" })]
  windowState.pages = []
  windowState.total = 0
  renderLibrary()
  newFrom("New App")
  fireEvent.click(within(screen.getByRole("dialog", { name: "New artifact" })).getByRole("button", { name: "Create" }))
  openAll()
  expect(windowState.calls[windowState.calls.length - 1].params).toBeNull()
  expect(within(screen.getByRole("list", { name: "Artifacts" })).getAllByRole("listitem").map(row => row.textContent)).toEqual([expect.stringContaining("UX walkthrough page")])
})

// New artifact button (Harbor 2 round 72): split button, pinned kinds, recent, keys and the Home guide. Every toggle works.
it("the main button opens the dialog on the kind made last; the chevron menu starts any kind", () => {
  renderLibrary()
  fireEvent.click(screen.getByRole("button", { name: "New artifact" }))
  // Nothing made yet: the first kind this person can make, and the dialog may still switch it.
  expect(screen.getByRole("dialog", { name: "New artifact" }).dataset.kind).toBe("project")
  fireEvent.click(screen.getByRole("button", { name: "Create" }))
  newFrom("New Word")
  fireEvent.click(screen.getByRole("button", { name: "Create" }))
  fireEvent.click(screen.getByRole("button", { name: "New artifact" }))
  expect(screen.getByRole("dialog", { name: "New artifact" }).dataset.kind).toBe("word")
})

it("stars pin and unpin, five at most, in an order the person sets, and keys 1–5 start a pinned kind", () => {
  state.caps = { projects: true, dashboards: true, documents: true, sheets: true, pages: true, craftFiles: { pdfcraft: true, cadcraft: true, figcraft: true } }
  renderLibrary()
  let menu = openNewMenu()
  const pinned = () => within(within(menu).getByRole("region", { name: "Pinned" })).getAllByRole("button", { name: /^New / }).map(b => b.getAttribute("aria-label"))
  expect(pinned()).toEqual(["New App", "New Word", "New Sheet", "New PDF", "New CAD"])
  fireEvent.click(within(menu).getByRole("button", { name: "Unpin App" }))
  expect(pinned()).toEqual(["New Word", "New Sheet", "New PDF", "New CAD"])
  fireEvent.click(within(menu).getByRole("button", { name: /All kinds/ }))
  fireEvent.click(within(menu).getByRole("button", { name: "Pin App" }))
  fireEvent.click(within(menu).getByRole("button", { name: "Pin FigCraft" }))
  // The sixth is refused with the reason, and the editor opens to make room.
  expect(within(menu).getByRole("status").textContent).toMatch(/Pinned is full \(5\)/)
  expect(within(menu).getByRole("region", { name: "Edit pinned" })).toBeTruthy()
  fireEvent.click(within(menu).getByRole("button", { name: "Move Sheet up" }))
  fireEvent.click(within(menu).getByRole("button", { name: "Unpin CAD" }))
  fireEvent.click(within(menu).getByRole("button", { name: "Back" }))
  expect(pinned()).toEqual(["New Sheet", "New Word", "New PDF", "New App"])
  // Key 1 starts the first pinned kind.
  fireEvent.keyDown(within(menu).getByRole("textbox", { name: "Find a kind" }), { key: "1" })
  expect(screen.getByRole("dialog", { name: "New artifact" }).dataset.kind).toBe("sheet")
  fireEvent.click(screen.getByRole("button", { name: "Create" }))
  menu = openNewMenu()
  fireEvent.click(within(menu).getByRole("button", { name: "Edit" }))
  fireEvent.click(within(menu).getByRole("button", { name: "Reset to default" }))
  fireEvent.click(within(menu).getByRole("button", { name: "Back" }))
  expect(pinned()).toEqual(["New App", "New Word", "New Sheet", "New PDF", "New CAD"])
})

it("search finds a kind by its editor or file type, and Enter starts the first live one", () => {
  state.caps = { sheets: true }
  renderLibrary()
  const menu = openNewMenu()
  const box = within(menu).getByRole("textbox", { name: "Find a kind" })
  fireEvent.change(box, { target: { value: ".xlsx" } })
  expect(within(within(menu).getByRole("region", { name: "Results" })).getAllByRole("button", { name: /^New / }).map(b => b.getAttribute("aria-label"))).toEqual(["New Sheet"])
  fireEvent.change(box, { target: { value: "zzz" } })
  expect(within(menu).getByText(/Nothing called/)).toBeTruthy()
  fireEvent.change(box, { target: { value: "grid" } })
  fireEvent.keyDown(box, { key: "Enter" })
  expect(screen.getByRole("dialog", { name: "New artifact" }).dataset.kind).toBe("sheet")
})

it("N opens the dialog on the last kind and Shift+N opens every kind, never while typing", () => {
  renderLibrary()
  fireEvent.keyDown(window, { key: "N", shiftKey: true })
  expect(within(screen.getByRole("dialog", { name: "New artifact menu" })).getByRole("region", { name: "All kinds" })).toBeTruthy()
  fireEvent.keyDown(screen.getByRole("dialog", { name: "New artifact menu" }), { key: "Escape" })
  const search = screen.getAllByRole("textbox")[0]
  fireEvent.keyDown(search, { key: "n" })
  expect(screen.queryByRole("dialog", { name: "New artifact" })).toBeNull()
  fireEvent.keyDown(window, { key: "n" })
  expect(screen.getByRole("dialog", { name: "New artifact" }).dataset.kind).toBe("project")
})

it("the arrow toggles the menu, gives focus back on Escape, and Shift+N inside it shows every kind", async () => {
  renderLibrary()
  const arrow = screen.getByRole("button", { name: "All ways to make an artifact" })
  expect(arrow).toHaveAttribute("aria-haspopup", "dialog")
  arrow.focus()
  fireEvent.click(arrow)
  expect(arrow).toHaveAttribute("aria-expanded", "true")
  const menu = screen.getByRole("dialog", { name: "New artifact menu" })
  // Shift+N on a row (not the search box) switches the open menu to every kind.
  fireEvent.keyDown(within(menu).getByRole("button", { name: "New App" }), { key: "N", shiftKey: true })
  expect(within(menu).getByRole("region", { name: "All kinds" })).toBeTruthy()
  // Ctrl+1 is the browser's, not a pinned kind.
  fireEvent.click(within(menu).getByRole("button", { name: "Back" }))
  fireEvent.keyDown(within(menu).getByRole("button", { name: "New App" }), { key: "1", ctrlKey: true })
  expect(screen.queryByRole("dialog", { name: "New artifact" })).toBeNull()
  // A real pointer press on the arrow closes the menu instead of reopening it.
  fireEvent.pointerDown(arrow); fireEvent.mouseDown(arrow); fireEvent.pointerUp(arrow); fireEvent.mouseUp(arrow); fireEvent.click(arrow)
  expect(screen.queryByRole("dialog", { name: "New artifact menu" })).toBeNull()
  fireEvent.click(arrow)
  fireEvent.keyDown(screen.getByRole("dialog", { name: "New artifact menu" }), { key: "Escape" })
  await waitFor(() => expect(document.activeElement).toBe(arrow))
  // N is ignored while another dialog is open.
  fireEvent.keyDown(window, { key: "n" })
  fireEvent.keyDown(window, { key: "n" })
  expect(screen.getAllByRole("dialog", { name: "New artifact" })).toHaveLength(1)
})

it("a phone has one New artifact button, and it opens the menu with every kind", () => {
  state.mobile = true
  renderLibrary()
  expect(screen.queryByRole("button", { name: "All ways to make an artifact" })).toBeNull()
  fireEvent.click(screen.getByRole("button", { name: "New artifact" }))
  expect(within(screen.getByRole("dialog", { name: "New artifact menu" })).getByRole("button", { name: /^All kinds/ })).toBeTruthy()
})

it("the guide over All artifacts shows one kind, promises nothing it cannot give, hides on Got it and comes back from the menu", () => {
  renderLibrary()
  const name = "Everything your crew makes"
  const guide = screen.getByRole("region", { name })
  expect(within(guide).getAllByRole("button").map(button => button.getAttribute("aria-label") ?? button.textContent)).toEqual(expect.arrayContaining(["Got it", "Show Apps, 2", "Show Word, 1", "Show Sheets, 1"]))
  // Nobody has a deck and nobody can make one here.
  expect(within(guide).queryByRole("button", { name: /Slides/ })).toBeNull()
  fireEvent.click(within(guide).getByRole("button", { name: "Show Word, 1" }))
  expect(shelfCards().map(card => within(card).getByRole("heading").textContent)).toEqual(["Partner brief"])
  expect(screen.queryByRole("region", { name })).toBeNull()
  fireEvent.click(within(screen.getByRole("group", { name: "Show kind" })).getByRole("button", { name: "All" }))
  fireEvent.click(within(screen.getByRole("region", { name })).getByRole("button", { name: "Got it" }))
  expect(screen.queryByRole("region", { name })).toBeNull()
  fireEvent.click(within(openNewMenu()).getByRole("button", { name: "Show the guide on Home" }))
  expect(screen.getByRole("region", { name })).toBeTruthy()
})

it("a row does not repeat the kind the path already names, and the chosen kind stays above the list to clear it", () => {
  const change = vi.fn()
  render(withQuery(<ArtifactsLibrary workspaceId="ws1" item={null} onSelect={state.select} onFiltersChange={change}
    filters={{ view: "all", q: "", kinds: ["sheet"], access: [], version: [], owners: [], folder: null }} />))
  asList()
  const row = screen.getByRole("button", { name: /^Price model/, expanded: false })
  expect(row.textContent).not.toMatch(/Sheet/)
  const kind = screen.getByRole("button", { name: /^Sheets/ })
  expect(kind.getAttribute("aria-pressed")).toBe("true")
  fireEvent.click(kind)
  expect(change).toHaveBeenLastCalledWith(expect.objectContaining({ kinds: [] }))
})

it("groups from the same menu as the order, and the layout names stay for a screen reader", () => {
  renderLibrary()
  expect(within(screen.getByRole("toolbar", { name: "Display" })).queryByRole("combobox")).toBeNull()
  expect(within(screen.getByRole("radiogroup", { name: "View" })).getAllByRole("radio").map(radio => radio.getAttribute("aria-label"))).toEqual(["Gallery", "List", "Table"])
  pickOrder("Group by", "Kind")
  expect(screen.getAllByRole("heading", { level: 2 }).map(node => node.textContent)).toEqual(expect.arrayContaining([expect.stringMatching(/^Apps/), expect.stringMatching(/^Word/)]))
})

it.each(["pdfcraft", "cadcraft", "figcraft", "deckcraft"])("a card asks for the preview of a %s file", app => {
  state.pages = [wire({ slug: "model", name: "Model", artifact_kind: "file", native_craft_application: app, reach: ["owner"] })]
  renderLibrary()
  expect(document.querySelectorAll("[data-content-preview]")).toHaveLength(1)
})

it.each(["sheet", "project", "dashboard"].flatMap(kind => [[kind, ["role"], 0], [kind, ["role", "crew:ops"], 1], [kind, ["grant"], 1], [kind, ["owner"], 1], [kind, undefined, 1]] as const))("a card asks for the preview of a %s unless only the administrator's role reaches it: %s", (kind, reach, asked) => {
  state.pages = [wire({ slug: "model", name: "Price model", artifact_kind: kind, reach: reach && [...reach] })]
  renderLibrary()
  expect(document.querySelectorAll("[data-content-preview]")).toHaveLength(asked)
})

it("offers the way back while an artifact's code is on its way and when it did not arrive, and keeps the focus on Try again", async () => {
  let settle: { ok: (code: React.ComponentType) => void; fail: (error: Error) => void } | undefined
  parts.detail = later(() => new Promise<React.ComponentType>((ok, fail) => { settle = { ok, fail } }))
  try {
    state.item = "page-site"
    renderLibrary()
    // One status only: a nested one is announced twice.
    expect(within(screen.getByLabelText("Loading artifact")).getAllByRole("status")).toHaveLength(1)
    expect(screen.getByLabelText("Loading artifact").closest('[role="status"]')).toBeNull()
    fireEvent.click(screen.getByRole("button", { name: "All artifacts" }))
    expect(state.select).toHaveBeenLastCalledWith(null)
    settle!.fail(new Error("offline"))
    const again = await screen.findByRole("button", { name: "Try again" })
    expect(screen.getByRole("button", { name: "All artifacts" })).toBeTruthy()
    again.focus()
    fireEvent.click(again)
    expect(screen.queryByRole("button", { name: "Try again" })).toBeNull()
    const focused = document.activeElement
    expect(focused).not.toBe(document.body)
    settle!.ok(() => <p>The artifact</p>)
    expect(focused!.contains(await screen.findByText("The artifact"))).toBe(true)
    expect(document.activeElement).toBe(focused)
  } finally { parts.detail = null }
})

it("says that a New dialog is loading while its code is on its way", () => {
  parts.dialog = later(() => new Promise<React.ComponentType>(() => {}))
  try {
    renderLibrary()
    newFrom("New App")
    expect(screen.getByText("Loading…").getAttribute("role")).toBe("status")
  } finally { parts.dialog = null }
})

it.each(["share", "folder"] as const)("says that the %s dialog is loading and when it did not arrive, keeps the focus on its button, and opens it the next time", async name => {
  let fail!: (error: Error) => void
  const Dialog = () => <div role="dialog" />
  const load = vi.fn<() => Promise<React.ComponentType>>().mockImplementationOnce(() => new Promise((_, no) => { fail = no })).mockResolvedValue(Dialog)
  parts[name] = later(load)
  const said = vi.spyOn(toast, "error").mockImplementation(() => "")
  try {
    if (name === "folder") {
      state.folders = [{ id: "f1", slug: "sales", name: "Sales", pageCount: 1 }]
      state.pages = [wire({ slug: "site", id: "page-site", name: "Pricing site", artifact_kind: "project", folder: "sales" } as Partial<WirePage>)]
    }
    renderLibrary()
    if (name === "folder") fireEvent.click(screen.getByRole("button", { name: /^Sales/ }))
    else { asList(); fireEvent.click(screen.getByRole("button", { name: /^Pricing site/ })) }
    const button = screen.getByRole("button", { name: name === "folder" ? "Folder settings" : "Share" })
    button.focus()
    fireEvent.click(button)
    expect(screen.getByText("Loading…").getAttribute("role")).toBe("status")
    await act(async () => fail(new Error("offline")))
    expect(screen.queryByText("Loading…")).toBeNull()
    expect(said).toHaveBeenCalledWith(`${name === "folder" ? "Folder settings" : "Share"} could not be opened. Reload the page and try again.`)
    expect(document.activeElement).toBe(button)
    fireEvent.click(button)
    expect(await screen.findByRole("dialog")).toBeTruthy()
  } finally { parts[name] = null; said.mockRestore() }
})

it("marks what an agent created, an App or a Craft file, and filters it in the panel", () => {
  state.pages = [
    wire({ slug: "site", id: "page-site", name: "Pricing site", artifact_kind: "project", created_by_agent: true }),
    wire({ slug: "brief", id: "page-brief", name: "Partner brief", artifact_kind: "word", has_document: true, created_by_agent: true }),
    wire({ slug: "calc", id: "page-calc", name: "Calculator", has_application: true } as Partial<WirePage>),
  ]
  renderLibrary()
  openAll()
  expect(screen.getAllByTitle("Created by an agent")).toHaveLength(2)
  fireEvent.click(screen.getByRole("button", { name: /^Filter/ }))
  fireEvent.click(screen.getByRole("button", { name: "Origin" }))
  fireEvent.click(within(screen.getByRole("group", { name: "Origin" })).getByText("Created by an agent"))
  expect(screen.queryByRole("button", { name: "Open Calculator" })).toBeNull()
  expect(screen.getByRole("button", { name: "Open Pricing site" })).toBeTruthy()
})

it("keeps the open artifact on the screen while its older address becomes the ID", () => {
  let mounted = 0
  parts.detail = function Detail() { useEffect(() => { mounted++ }, []); return <p>THE ARTIFACT</p> }
  try {
    const view = render(withQuery(<ArtifactsLibrary workspaceId="ws1" item="site" onSelect={state.select} onCanonical={() => {}} />))
    const shown = screen.getByText("THE ARTIFACT")
    view.rerender(withQuery(<ArtifactsLibrary workspaceId="ws1" item="page-site" onSelect={state.select} onCanonical={() => {}} />))
    expect(screen.getByText("THE ARTIFACT")).toBe(shown)
    expect(mounted).toBe(1)
  } finally { parts.detail = null }
})

it("does not draw an artifact from /artifacts?item=<slug> that the move to its ID would throw away", () => {
  parts.detail = () => <p>THE ARTIFACT</p>
  try {
    const canonical = vi.fn()
    render(withQuery(<ArtifactsLibrary workspaceId="ws1" item="site" bySlug onSelect={state.select} onCanonical={canonical} />))
    expect(canonical).toHaveBeenCalledWith("page-site")
    expect(screen.queryByText("THE ARTIFACT")).toBeNull()
    expect(screen.getByLabelText("Loading artifact")).toBeInTheDocument()
  } finally { parts.detail = null }
})

// The route keeps the filters in the address, which answers after the key press.
it("keeps what is typed in the search while the address answers late, and follows Back and Clear", () => {
  const answers: (() => void)[] = []
  let arrive = (_: string) => {}
  function Late() {
    const [address, setAddress] = useState("")
    arrive = setAddress
    return <ArtifactsLibrary workspaceId="ws1" item={null} onSelect={state.select} filters={filtersFromParams(new URLSearchParams(address))}
      onFiltersChange={(next: LibraryFilters) => { answers.push(() => setAddress(filtersToParams(next).toString())) }} />
  }
  render(withQuery(<Late />))
  const search = screen.getByLabelText("Search artifacts")
  act(() => search.focus())
  const type = (value: string) => fireEvent.change(search, { target: { value } })
  type("P")
  expect(search).toHaveValue("P")
  type("")
  type("Př")
  for (const answer of answers) {
    act(answer)
    expect(search).toHaveValue("Př")
  }
  act(() => { window.dispatchEvent(new PopStateEvent("popstate")) })
  act(() => arrive(""))
  expect(search).toHaveValue("")
  type("nothing has this name")
  act(answers[3])
  fireEvent.click(screen.getByRole("button", { name: "Clear filters" }))
  expect(search).toHaveValue("")
})

it("keeps the search typed a moment ago when a kind is chosen before the address answers", () => {
  const asked: LibraryFilters[] = []
  render(withQuery(<ArtifactsLibrary workspaceId="ws1" item={null} onSelect={state.select} filters={filtersFromParams(new URLSearchParams())} onFiltersChange={next => { asked.push(next) }} />))
  const search = screen.getByLabelText("Search artifacts")
  act(() => search.focus())
  fireEvent.change(search, { target: { value: "p" } })
  const kinds = screen.getByRole("group", { name: "Show kind" })
  fireEvent.click(within(kinds).getAllByRole("button")[1])
  expect(asked[1].kinds).toHaveLength(1)
  expect(asked[1].q).toBe("p")
  expect(search).toHaveValue("p")
})
