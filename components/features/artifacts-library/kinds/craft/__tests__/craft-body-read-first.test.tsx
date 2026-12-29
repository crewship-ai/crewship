import { useState } from "react"
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import type { LibraryItem } from "../../../library-items"

const m = vi.hoisted(() => ({ availability: {} as unknown, view: null as { onVersion: (v?: string) => void; onUnavailable: () => void; revision?: string } | null, mounts: 0,
  status: undefined as ((status: object) => void) | undefined, saved: undefined as ((version: string) => void) | undefined }))
// The parallel read and the surface over the opening have their own tests.
vi.mock("@/components/features/pages/native-early-open", () => ({ startEarlyOpen: () => undefined }))
vi.mock("@/hooks/use-content-preview", () => ({ useContentPreview: () => ({ state: "none" }) }))
vi.mock("@/components/features/pages/file-craft-editor-host", () => ({ FileCraftEditorHost: (p: { onStatus: typeof m.status; onSaved: typeof m.saved }) => { m.status = p.onStatus; m.saved = p.onSaved; return <button data-testid="file-editor">Editor</button> } }))
vi.mock("@/components/features/pages/native-craft-editor-host", () => ({ NativeCraftEditorHost: () => null }))
vi.mock("@/components/features/pages/file-needs-edit", () => ({ FileNeedsEdit: () => <div data-testid="needs-edit" /> }))
vi.mock("@/components/features/crew-files/readable-document", async importOriginal => ({ ...await importOriginal<typeof import("@/components/features/crew-files/readable-document")>(),
  ReadableDocument: (p: NonNullable<typeof m.view>) => { m.view = p; useState(() => { m.mounts++ }); return <div data-testid="reading" /> } }))
vi.mock("@/lib/mooring/native-read-loss", () => ({ verifyNativeReadLoss: () => Promise.resolve() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: () => Promise.resolve({ ok: true, json: () => Promise.resolve(m.availability) }), broadcastSessionExpired: vi.fn() }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ status: "authenticated", data: { user: { id: "u1" } } }), useIsInstanceAdmin: () => false }))

import { ArtifactFrame, NO_FRAME_CAPABILITIES, type FrameLayout } from "../../../frame"
import { CraftBody, type CraftBodyProps } from "../craft-body"

const place = vi.fn(), ignore = vi.fn()
/** Keeps the editor's last report, as the artifact's page does. */
function Body(p: Omit<CraftBodyProps, "craft" | "onStatus">) {
  const [craft, setCraft] = useState<CraftBodyProps["craft"]>(null)
  return <CraftBody {...p} craft={craft} onStatus={setCraft} />
}
const tree = (layout: FrameLayout, craftApp: string, revision?: string, pageId = "p1") => <ArtifactFrame name="Plan" kind={{ kind: "file" }} caps={NO_FRAME_CAPABILITIES} onHome={ignore} layout={layout}>
  <Body workspaceId="w" onAvailability={ignore} placeLease={place} fallback={null} revision={revision}
    item={{ slug: "plan", name: "Plan", kind: "file", native: true, pageId, craftApp } as unknown as LibraryItem} />
</ArtifactFrame>
const open = async (layout: FrameLayout, craftApp = "pdfcraft") => { const view = render(tree(layout, craftApp)); await act(async () => {}); return view }

beforeEach(() => { m.view = null; m.mounts = 0; m.availability = { enabled: true, can_edit: true, application: "pdfcraft" } })
afterEach(cleanup)

it.each(["pdfcraft", "cadcraft", "figcraft", "deckcraft"])("reads a %s file first on a phone and opens its editor on Edit", async app => {
  m.availability = { enabled: true, can_edit: true, application: app }
  await open("phone", app)
  expect(screen.getByTestId("reading")).toBeInTheDocument()
  expect(screen.queryByTestId("file-editor")).toBeNull()
  act(() => m.view!.onVersion("4"))
  expect(screen.getByText("Saved version 4")).toBeInTheDocument()
  fireEvent.click(screen.getByRole("button", { name: "Edit" }))
  const editor = screen.getByTestId("file-editor")
  expect(screen.queryByRole("button", { name: "Edit" })).toBeNull()
  // The very document that was read stays over the editor, which nothing reaches yet.
  act(() => m.status!({ ready: false, opening: true, phase: "connecting" }))
  expect(screen.getByTestId("reading")).toBeInTheDocument()
  expect(m.mounts).toBe(1)
  expect(editor.closest("[inert]")).not.toBeNull()
  expect(screen.getByTestId("reading").closest("[inert]")).toBeNull()
  act(() => m.status!({ ready: true, phase: "saved" }))
  expect(screen.queryByTestId("reading")).toBeNull()
  // The same editor, not a second one.
  expect(screen.getByTestId("file-editor")).toBe(editor)
  expect(editor.closest("[inert]")).toBeNull()
})

const edit = async () => {
  const view = await open("phone")
  act(() => m.view!.onVersion("4"))
  fireEvent.click(screen.getByRole("button", { name: "Edit" }))
  return view
}

it("says that the editor is opening only once that takes long", async () => {
  vi.useFakeTimers()
  try {
    await edit()
    expect(screen.queryByText(/^Opening in/)).toBeNull()
    await act(async () => { await vi.advanceTimersByTimeAsync(5_000) })
    expect(screen.getByText(/^Opening in/)).toBeInTheDocument()
    // However long it takes the document stays; an editor that may be stuck can be loaded again from above it.
    expect(screen.queryByRole("button", { name: "Reload" })).toBeNull()
    await act(async () => { await vi.advanceTimersByTimeAsync(10 * 60_000) })
    expect(screen.getByTestId("reading")).toBeInTheDocument()
    expect(screen.getByRole("button", { name: "Reload" }).closest("[inert]")).toBeNull()
    act(() => m.status!({ ready: true, phase: "saved" }))
    expect(screen.queryByTestId("reading")).toBeNull()
    expect(screen.queryByRole("button", { name: "Reload" })).toBeNull()
  } finally { vi.useRealTimers() }
})

it("keeps the document while the server still prepares the editor, and says so above it", async () => {
  m.availability = { enabled: true, can_edit: true, application: "pdfcraft", editor_state: "preparing" }
  await edit()
  expect(screen.getByTestId("reading")).toBeInTheDocument()
  expect(screen.getByTestId("craft-editor-wait-line")).toHaveTextContent(/getting ready\. You can keep reading/)
  expect(m.mounts).toBe(1)
})

it("ends the cover for a version saved past the one in view, and for a document that can no longer be read", async () => {
  await edit()
  act(() => m.saved!("4"))
  expect(screen.getByTestId("reading")).toBeInTheDocument()
  act(() => m.saved!("5"))
  expect(screen.queryByTestId("reading")).toBeNull()
  cleanup()
  await edit()
  act(() => m.view!.onUnavailable())
  expect(screen.queryByTestId("reading")).toBeNull()
  expect(screen.getByTestId("file-editor").closest("[inert]")).toBeNull()
})

it("leaves the cover behind with its document", async () => {
  const view = await edit()
  view.rerender(tree("desktop", "pdfcraft", undefined, "p2"))
  await act(async () => {})
  expect(screen.queryByTestId("reading")).toBeNull()
  expect(screen.getByTestId("file-editor").closest("[inert]")).toBeNull()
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
