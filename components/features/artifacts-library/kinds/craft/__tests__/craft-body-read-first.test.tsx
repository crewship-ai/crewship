import { act, cleanup, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import type { LibraryItem } from "../../../library-items"

const m = vi.hoisted(() => ({ availability: {} as unknown, view: null as { onVersion: (v?: string) => void; onUnavailable: () => void; revision?: string } | null }))
// The parallel read and the surface over the opening have their own tests.
vi.mock("@/components/features/pages/native-early-open", () => ({ startEarlyOpen: () => undefined }))
vi.mock("@/hooks/use-content-preview", () => ({ useContentPreview: () => ({ state: "none" }) }))
vi.mock("@/components/features/pages/file-craft-editor-host", () => ({ FileCraftEditorHost: () => <div data-testid="file-editor" /> }))
vi.mock("@/components/features/pages/native-craft-editor-host", () => ({ NativeCraftEditorHost: () => null }))
vi.mock("@/components/features/pages/file-needs-edit", () => ({ FileNeedsEdit: () => <div data-testid="needs-edit" /> }))
vi.mock("@/components/features/crew-files/readable-document", async importOriginal => ({ ...await importOriginal<typeof import("@/components/features/crew-files/readable-document")>(),
  ReadableDocument: (p: NonNullable<typeof m.view>) => { m.view = p; return <div data-testid="reading" /> } }))
vi.mock("@/lib/mooring/native-read-loss", () => ({ verifyNativeReadLoss: () => Promise.resolve() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: () => Promise.resolve({ ok: true, json: () => Promise.resolve(m.availability) }), broadcastSessionExpired: vi.fn() }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ status: "authenticated", data: { user: { id: "u1" } } }) }))

import { ArtifactFrame, NO_FRAME_CAPABILITIES, type FrameLayout } from "../../../frame"
import { CraftBody } from "../craft-body"

const place = vi.fn(), ignore = vi.fn()
const tree = (layout: FrameLayout, craftApp: string, revision?: string) => <ArtifactFrame name="Plan" kind={{ kind: "file" }} caps={NO_FRAME_CAPABILITIES} onHome={ignore} layout={layout}>
  <CraftBody workspaceId="w" craft={null} onStatus={ignore} onAvailability={ignore} placeLease={place} fallback={null} revision={revision}
    item={{ slug: "plan", name: "Plan", kind: "file", native: true, pageId: "p1", craftApp } as unknown as LibraryItem} />
</ArtifactFrame>
const open = async (layout: FrameLayout, craftApp = "pdfcraft") => { const view = render(tree(layout, craftApp)); await act(async () => {}); return view }

beforeEach(() => { m.view = null; m.availability = { enabled: true, can_edit: true, application: "pdfcraft" } })
afterEach(cleanup)

it.each(["pdfcraft", "cadcraft", "figcraft", "deckcraft"])("reads a %s file first on a phone and opens its editor on Edit", async app => {
  m.availability = { enabled: true, can_edit: true, application: app }
  await open("phone", app)
  expect(screen.getByTestId("reading")).toBeInTheDocument()
  expect(screen.queryByTestId("file-editor")).toBeNull()
  act(() => m.view!.onVersion("4"))
  expect(screen.getByText("Saved version 4")).toBeInTheDocument()
  fireEvent.click(screen.getByRole("button", { name: "Edit" }))
  expect(screen.getByTestId("file-editor")).toBeInTheDocument()
  expect(screen.queryByTestId("reading")).toBeNull()
  expect(screen.queryByRole("button", { name: "Edit" })).toBeNull()
})

it.each(["desktop", "tablet"] as const)("opens the editor at once on a %s, and keeps it when the window narrows", async layout => {
  const view = await open(layout)
  expect(screen.getByTestId("file-editor")).toBeInTheDocument()
  view.rerender(tree("phone", "pdfcraft"))
  expect(screen.getByTestId("file-editor")).toBeInTheDocument()
  expect(screen.queryByTestId("reading")).toBeNull()
})

it("keeps reading when the phone is turned, and asks again for a new version", async () => {
  const view = await open("phone")
  view.rerender(tree("tablet", "pdfcraft", "5:3"))
  expect(screen.getByTestId("reading")).toBeInTheDocument()
  expect(m.view!.revision).toBe("5:3")
})

it("opens the editor when there is nothing to read", async () => {
  await open("phone")
  act(() => m.view!.onUnavailable())
  expect(screen.getByTestId("file-editor")).toBeInTheDocument()
})

it.each([
  ["Read", { enabled: true, can_edit: false, application: "pdfcraft" }, "file-editor"],
  ["Comment", { enabled: false, preview_enabled: true }, "needs-edit"],
])("changes nothing on a phone for a person with %s, who gets no Edit", async (_, availability, shown) => {
  m.availability = availability
  await open("phone")
  expect(screen.getByTestId(shown)).toBeInTheDocument()
  expect(screen.queryByTestId("reading")).toBeNull()
  expect(screen.queryByRole("button", { name: "Edit" })).toBeNull()
})
