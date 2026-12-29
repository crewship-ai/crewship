import { useState } from "react"
import type { CraftStatusMenuItem } from "@/components/features/pages/craft-status-bar"
import type { LeaseEdit, PlaceLease } from "@/components/features/pages/native-craft-lease-bar"
import { act, cleanup, fireEvent, render, screen, within } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import type { NativeCraftHostStatus } from "@/components/features/pages/native-craft-editor-host"
import type { LibraryItem } from "../../../library-items"

// The host is the real lease, save and admission owner; here it only shows
// where it was asked to put its controls, and reports the status it is given.
const state = vi.hoisted(() => ({ refresh: vi.fn(), status: null as NativeCraftHostStatus | null, availability: { enabled: true, can_edit: true } as unknown, history: true, read: null as unknown, edit: null as LeaseEdit | null, menu: [] as CraftStatusMenuItem[] }))
const ready = (text: string) => ({ status: "ready", title: "Brief", content: { schema: 3, rev: 2, content: { type: "doc", text } } })
// The parallel read and the surface over the opening have their own tests.
vi.mock("@/components/features/pages/native-early-open", () => ({ startEarlyOpen: () => undefined }))
vi.mock("@/hooks/use-content-preview", () => ({ useContentPreview: () => ({ state: "none" }) }))
vi.mock("@/components/features/pages/native-craft-editor-host", async () => {
  const { useEffect } = await import("react")
  return { NativeCraftEditorHost: (props: { placeLease?: PlaceLease; placeHistory?: (n: React.ReactNode) => React.ReactNode; onStatus?: (s: NativeCraftHostStatus) => void; editorHidden?: boolean }) => {
    useEffect(() => { if (state.status) props.onStatus?.(state.status) }, [props])
    const lease = <div role="toolbar" aria-label="Document editing"><span>Jana is editing · since 10:20</span><button type="button">Request edit</button></div>
    return <section data-testid="native-host" data-editor-hidden={String(Boolean(props.editorHidden))}>
      {props.placeLease ? props.placeLease(lease, state.edit, state.menu) : lease}
      {state.history && (props.placeHistory ? props.placeHistory(<ol aria-label="Saved versions"><li>Saved by Jana</li></ol>) : null)}
      <div data-testid="editor-surface" hidden={props.editorHidden} />
    </section>
  } }
})
vi.mock("@/components/features/pages/native-craft-preview", () => ({ NativeCraftPreview: () => <div data-testid="native-preview" /> }))
vi.mock("@/components/features/pages/native-craft-reader-history", () => ({ NativeCraftReaderHistory: ({ place }: { place: (n: React.ReactNode) => React.ReactNode }) => state.history ? place(<ol aria-label="Saved versions" />) : null }))
vi.mock("@/lib/mooring/native-read-loss", () => ({ verifyNativeReadLoss: () => Promise.resolve() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: () => Promise.resolve({ ok: true, json: () => Promise.resolve(state.availability) }), broadcastSessionExpired: vi.fn() }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ status: "authenticated", data: { user: { id: "u1" } } }) }))
vi.mock("@/hooks/use-document-viewer-read", () => ({
  useDocumentViewerRead: () => ({ scopeKey: "k", refresh: state.refresh, read: state.read }),
}))
vi.mock("@/components/features/pages/document-readonly/document-readonly", () => ({ DocumentReadonly: ({ accessibleLabel, content }: { accessibleLabel: string; content: { text: string } }) => <article aria-label={accessibleLabel}>{content.text}</article> }))

import { ArtifactFrame, craftFrameStatus, NO_FRAME_CAPABILITIES, type FrameLayout } from "../../../frame"
import { CRAFT_LOCK_RULE, CraftBody, useCraftLeaseTarget, versionLabel } from "../craft-body"

const item = (kind: "word" | "sheet"): LibraryItem => ({ slug: "brief", name: "Partner brief", kind, native: true, pageId: "page-1" } as unknown as LibraryItem)
const host = (over: Partial<NativeCraftHostStatus> = {}): NativeCraftHostStatus => ({ ready: true, dirty: false, canEdit: true, editing: false, holder: { kind: "human", name: "Jana" }, holderIsMe: false, openProposals: 0, recoveredDrafts: 0, version: "5", ...over })

function Harness({ kind, layout }: { kind: "word" | "sheet"; layout: FrameLayout }) {
  const lease = useCraftLeaseTarget()
  const [craft, setCraft] = useState<NativeCraftHostStatus | null>(null)
  return <ArtifactFrame name="Partner brief" kind={{ kind }} caps={{ ...NO_FRAME_CAPABILITIES, status: craft ? craftFrameStatus(craft) : null }} onHome={vi.fn()} layout={layout}
    statusActions={lease.statusActions} statusFoot={CRAFT_LOCK_RULE}>
    <CraftBody workspaceId="ws1" item={item(kind)} craft={craft} onStatus={setCraft} onAvailability={vi.fn()} placeLease={lease.place} fallback={null} />
  </ArtifactFrame>
}

const mount = async (kind: "word" | "sheet" = "word", layout: FrameLayout = "desktop") => {
  render(<Harness kind={kind} layout={layout} />)
  await screen.findByTestId("native-host")
  await act(async () => {})
}

beforeEach(() => { state.status = host(); state.availability = { enabled: true, can_edit: true }; state.history = true; state.read = ready("reflowed text") })
afterEach(() => { cleanup(); state.edit = null; state.menu = [] })

describe("Craft body in the ArtifactFrame", () => {
  it("keeps the lock out of the stage: the controls render only inside the status popover", async () => {
    await mount()
    expect(screen.queryByRole("toolbar", { name: "Document editing" })).toBeNull()
    const chip = screen.getByRole("button", { name: "Status: Jana is editing" })
    fireEvent.click(chip)
    const popover = await screen.findByRole("dialog")
    const bar = within(popover).getByRole("toolbar", { name: "Document editing" })
    expect(bar).toHaveTextContent("Jana is editing · since 10:20")
    expect(within(bar).getByRole("button", { name: "Request edit" })).toBeInTheDocument()
    expect(popover).toHaveTextContent(CRAFT_LOCK_RULE)
  })

  it("shows a free file's Edit in the header itself, and in the menu of a phone", async () => {
    const onEdit = vi.fn()
    state.status = host({ holder: null })
    state.edit = { label: "Edit", hint: "You start editing.", disabled: false, onEdit }
    await mount("sheet")
    fireEvent.click(within(document.querySelector<HTMLElement>("[data-header-dock=tools]")!).getByRole("button", { name: "Edit" }))
    expect(onEdit).toHaveBeenCalledOnce()
    cleanup()
    await mount("sheet", "phone")
    expect(screen.queryByRole("button", { name: "Edit" })).toBeNull()
    const menu = screen.getByRole("button", { name: "Partner brief, artifact menu" })
    await act(async () => { menu.focus(); fireEvent.keyDown(menu, { key: "Enter" }) })
    fireEvent.click(await screen.findByRole("menuitem", { name: "Edit" }))
    expect(onEdit).toHaveBeenCalledTimes(2)
  })

  it("keeps the file's own actions in the header's one menu", async () => {
    const onSelect = vi.fn()
    state.menu = [{ key: "download", label: "Download as .xlsx", detail: "Last saved version, without unsaved changes", onSelect }, { separator: true, key: "s" }, { key: "publish", label: "Publish preview", disabled: true }]
    await mount("sheet")
    const menu = screen.getByRole("button", { name: "Partner brief, artifact menu" })
    await act(async () => { menu.focus(); fireEvent.keyDown(menu, { key: "Enter" }) })
    expect(await screen.findByRole("menuitem", { name: /Publish preview/ })).toHaveAttribute("aria-disabled", "true")
    fireEvent.click(screen.getByRole("menuitem", { name: /Download as \.xlsx.*without unsaved changes/ }))
    expect(onSelect).toHaveBeenCalledOnce()
  })

  it("offers no Edit in the header while someone else edits", async () => {
    await mount("sheet")
    expect(document.querySelector("[data-craft-edit]")).toBeNull()
  })

  it.each([
    [{ holder: null, editing: false }, "free", "Free to edit"],
    [{ holder: { kind: "human" as const, name: "Pavel" }, holderIsMe: true, editing: true }, "editing", "You are editing"],
    [{ holder: { kind: "agent" as const, name: "Scout" } }, "agent", "Scout is editing"],
    [{ openProposals: 1 }, "proposal", "Proposal waiting"],
    [{ recoveredDrafts: 1 }, "draft", "Recovered draft"],
    [{ holder: null, canEdit: false }, "readonly", "Read-only"],
  ])("maps the host state %o to the %s chip", async (over, key, label) => {
    state.status = host(over)
    await mount()
    const chip = screen.getByRole("button", { name: `Status: ${label}` })
    expect(chip.dataset.status).toBe(key)
  })

  it("shows the version in the header, never a storage file name, floats nothing over the editor, and opens History from it", async () => {
    await mount("sheet")
    expect(document.querySelector("[data-artifact-slot]")).toBeNull()
    const version = document.querySelector<HTMLElement>("[data-header-dock=version] [data-craft-version]")!
    expect(version).toHaveTextContent("v5")
    expect(document.querySelector("[data-artifact-frame]")!.parentElement).not.toHaveTextContent(/document\.json/)
    fireEvent.click(screen.getByRole("button", { name: "v5, latest. Version history" }))
    expect(screen.getByRole("complementary", { name: "History" })).not.toHaveAttribute("hidden")
    expect(screen.getByRole("list", { name: "Saved versions" })).toBeInTheDocument()
    // One way to History in the row, not two.
    expect(screen.queryByRole("button", { name: "History" })).toBeNull()
  })

  it("shows the version as a static label when no History tab exists", async () => {
    state.history = false
    await mount()
    expect(document.querySelector("span[data-craft-version]")).toHaveTextContent("v5")
    expect(screen.queryByRole("button", { name: /Version history/ })).toBeNull()
  })

  it("offers a reader no History until the server lets them read it", async () => {
    state.availability = { enabled: true, can_edit: false, preview_enabled: true }
    state.history = false
    render(<Harness kind="word" layout="desktop" />)
    await screen.findByTestId("native-preview")
    expect(screen.queryByRole("button", { name: /History/ })).toBeNull()
    cleanup()
    state.history = true
    render(<Harness kind="word" layout="desktop" />)
    fireEvent.click(await screen.findByRole("button", { name: "History" }))
    expect(screen.getByRole("list", { name: "Saved versions" })).toBeVisible()
  })

  it("puts no Export in the output slot: the parent has no export path, the editor's own ribbon keeps it", async () => {
    await mount()
    expect(document.querySelector('[data-artifact-slot="output"]')).toBeNull()
    expect(document.querySelector('[data-artifact-slot="nav"]')).toBeNull()
  })

  it("reads a Word reflowed on a phone and hides only the editor surface until this person edits", async () => {
    await mount("word", "phone")
    expect(screen.getByRole("article", { name: "Partner brief, saved version" })).toBeInTheDocument()
    expect(screen.getByTestId("native-host").dataset.editorHidden).toBe("true")
  })

  it("keeps the text and its place on a phone while a new version loads, and drops it when access ends", async () => {
    const view = render(<Harness kind="word" layout="phone" />)
    const name = "Partner brief, saved version"
    const before = await screen.findByRole("article", { name })
    const load = (read: unknown) => { state.read = read; view.rerender(<Harness kind="word" layout="phone" />) }
    load({ status: "loading" })
    // The same element, not a copy: nothing was unmounted, so the scroll position stays.
    expect(screen.getByRole("article", { name })).toBe(before)
    expect(before).toHaveTextContent("reflowed text")
    load(ready("second version"))
    expect(screen.getByRole("article", { name })).toBe(before)
    expect(before).toHaveTextContent("second version")
    load({ status: "denied" })
    expect(screen.queryByRole("article", { name })).toBeNull()
    expect(screen.getByText("You can't read this document.")).toBeInTheDocument()
    load({ status: "loading" })
    expect(screen.queryByText("second version")).toBeNull()
  })

  it.each(["unavailable", "error"])("offers another try on a phone when the text could not be read (%s), and reads it again", async status => {
    state.read = { status }
    const view = render(<Harness kind="word" layout="phone" />)
    fireEvent.click(await screen.findByRole("button", { name: "Try again" }))
    expect(state.refresh).toHaveBeenCalled()
    expect(screen.getByTestId("native-host").dataset.editorHidden).toBe("true")
    state.read = ready("reflowed text")
    view.rerender(<Harness kind="word" layout="phone" />)
    expect(screen.getByRole("article", { name: "Partner brief, saved version" })).toBeInTheDocument()
  })

  it("lets a person open the editor instead when the text cannot be read", async () => {
    state.read = { status: "error" }
    await mount("word", "phone")
    fireEvent.click(screen.getByRole("button", { name: "Open the full page view" }))
    expect(screen.getByTestId("native-host").dataset.editorHidden).toBe("false")
  })

  it("opens the editor, read-only, on a phone when a Word file has no text to reflow", async () => {
    state.read = { status: "unavailable", noDocument: true }
    await mount("word", "phone")
    expect(screen.getByTestId("native-host").dataset.editorHidden).toBe("false")
    expect(screen.getByTestId("editor-surface")).toBeVisible()
    expect(screen.queryByText(/could not be loaded|can't read/)).toBeNull()
  })

  it("keeps the editor hidden on a phone from a person who may not read the document", async () => {
    state.read = { status: "denied" }
    await mount("word", "phone")
    expect(screen.getByText("You can't read this document.")).toBeInTheDocument()
    expect(screen.getByTestId("native-host").dataset.editorHidden).toBe("true")
  })

  it("shows the editor on a phone once this person holds the lock", async () => {
    state.status = host({ holder: { kind: "human", name: "Pavel" }, holderIsMe: true, editing: true })
    await mount("word", "phone")
    expect(screen.queryByRole("article", { name: "Partner brief, saved version" })).toBeNull()
    expect(screen.getByTestId("native-host").dataset.editorHidden).toBe("false")
  })

  it("never lays the saved text over changes that are only in the editor", async () => {
    state.status = host({ dirty: true })
    await mount("word", "phone")
    expect(screen.getByTestId("editor-surface")).toBeVisible()
    expect(screen.queryByText("reflowed text")).toBeNull()
  })
  it("never swaps a Sheet for a reader on a phone: the grid scrolls inside the editor", async () => {
    await mount("sheet", "phone")
    expect(screen.queryByRole("article")).toBeNull()
    expect(screen.getByTestId("native-host").dataset.editorHidden).toBe("false")
  })

  it("formats only a server version number", () => {
    expect(versionLabel("12")).toBe("v12")
    expect(versionLabel(undefined)).toBeNull()
    expect(versionLabel("document.json")).toBeNull()
  })
})
