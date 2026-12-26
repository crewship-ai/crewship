import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { act, cleanup, render } from "@testing-library/react"
import { useState } from "react"

const seen = vi.hoisted(() => ({ open: [] as boolean[] }))
vi.mock("../panel/v5-right-panel", () => ({ V5RightPanel: ({ open }: { open: boolean }) => { seen.open.push(open); return null } }))
vi.mock("../../composer/attachment-zone", () => ({ EnsureChatSessionProvider: ({ children }: { children: React.ReactNode }) => children, useAttachmentUpload: () => ({ upload: vi.fn() }) }))

import { V5ChatPanelRegion } from "../panel/chat-panel-region"
import { useV5PanelMemory, v5PanelMemoryKey } from "../panel/panel-store"
import type { V5PanelDocument } from "../panel/types"
import { useDrawerStore } from "@/stores/drawer-store"

const keyOf = (sessionId: string) => v5PanelMemoryKey({ userId: "u", workspaceId: "ws", agentId: "a1", sessionId })!
const S1 = keyOf("s1")
const setWidth = (width: number) => Object.defineProperty(window, "innerWidth", { configurable: true, value: width })

/** ChatPanel's part: a remembered Sheet opens again through restoreDocument. */
function Host() {
  const [doc, setDoc] = useState<V5PanelDocument | null>(null)
  return <V5ChatPanelRegion sessionId="s1" agentId="a1" agentName="Scout" executionProfile="trusted" workspaceId="ws" viewerId="u" runActive={false}
    openDocument={doc} onCloseDocument={() => setDoc(null)} canRestoreDocument
    restoreDocument={remembered => setDoc({ id: "restored", title: "Sheet panel", memory: remembered, content: <div /> })} />
}

const pageOf = (document: object | null | undefined) => document && "pageId" in document ? document.pageId : undefined

beforeEach(() => {
  seen.open = []
  useV5PanelMemory.setState({ sessions: { [S1]: { tab: "artifacts", document: { kind: "sheet", pageId: "p1" } } } })
})
afterEach(() => { cleanup(); setWidth(1024) })

describe("a browser with no room left", () => {
  const full = () => { throw new DOMException("full", "QuotaExceededError") }
  afterEach(() => { vi.mocked(localStorage.setItem).mockReset() })

  it("a chat opens on a phone, with the panel closed", () => {
    setWidth(390)
    useDrawerStore.setState({ open: true, activeTab: "artifacts" })
    vi.mocked(localStorage.setItem).mockImplementation(full)
    render(<Host />)
    expect(useDrawerStore.getState().open).toBe(false)
  })

  it("the panel of a desktop still opens and changes, for as long as the page is open", () => {
    setWidth(1440)
    vi.mocked(localStorage.setItem).mockImplementation(full)
    render(<Host />)
    act(() => useDrawerStore.getState().setActiveTab("memory"))
    expect(useDrawerStore.getState()).toMatchObject({ open: true, activeTab: "memory" })
    expect(useV5PanelMemory.getState().sessions[S1].document).toBeNull()
  })
})

describe("entering a chat with a remembered document", () => {
  it.each([390, 1024])("keeps the overlay closed from the first render at %s px", width => {
    setWidth(width)
    useDrawerStore.setState({ open: true, activeTab: "artifacts" })
    const first = render(<Host />)
    expect(useDrawerStore.getState().open).toBe(false)
    expect(seen.open.every(open => !open)).toBe(true)
    expect(useV5PanelMemory.getState().sessions[S1].document).toEqual({ kind: "sheet", pageId: "p1" })
    first.unmount()
    setWidth(1440)
    render(<Host />)
    expect(useDrawerStore.getState().open).toBe(true)
  })

  it("opens the panel on the remembered Sheet on a desktop", () => {
    setWidth(1440)
    useDrawerStore.setState({ open: false, activeTab: "work" })
    render(<Host />)
    expect(useDrawerStore.getState()).toMatchObject({ open: true, activeTab: "artifacts" })
  })

  it.each(["visible", "close", "work", "memory"] as const)("restores only a visible desktop Sheet after remount (%s)", action => {
    setWidth(1440)
    useDrawerStore.setState({ open: true, activeTab: "artifacts" })
    const first = render(<Host />)
    expect(useV5PanelMemory.getState().sessions[S1].document).toEqual({ kind: "sheet", pageId: "p1" })
    if (action === "close") act(() => useDrawerStore.getState().setOpen(false))
    if (action === "work" || action === "memory") act(() => useDrawerStore.getState().setActiveTab(action))
    first.unmount()
    // The global drawer can have been closed in another chat.
    useDrawerStore.setState({ open: false, activeTab: "work" })
    render(<Host />)
    expect(useDrawerStore.getState().open).toBe(action === "visible")
    expect(pageOf(useV5PanelMemory.getState().sessions[S1].document)).toBe(action === "visible" ? "p1" : undefined)
  })
})

function delayed(sessionId: string, pageId?: string, visible = true) {
  return <V5ChatPanelRegion sessionId={sessionId} agentId="a1" agentName="Scout" executionProfile="trusted" workspaceId="ws" viewerId="u" runActive={false}
    openDocument={pageId ? { id: `sheet:${pageId}`, title: "Sheet", memory: { kind: "sheet", pageId }, content: null, visible } : null}
    onCloseDocument={() => {}} canRestoreDocument restoreDocument={() => {}} />
}

it.each([[1024, 1440], [1440, 1024]])("uses the layout at delivery after resizing from %s to %s", (from, to) => {
  setWidth(from)
  useDrawerStore.setState({ open: false, activeTab: "artifacts" })
  const view = render(delayed("s1"))
  view.rerender(delayed("s1", "p1", false))
  expect(useV5PanelMemory.getState().sessions[S1].document).toEqual({ kind: "sheet", pageId: "p1" })
  act(() => { setWidth(to); window.dispatchEvent(new Event("resize")) })
  view.rerender(delayed("s1", "p1"))
  expect(useDrawerStore.getState().open).toBe(to === 1440)
  view.rerender(delayed("s1"))
  view.rerender(delayed("s1", "p1"))
  expect(useDrawerStore.getState().open).toBe(to === 1440)
  expect(useV5PanelMemory.getState().sessions[S1].document).toEqual({ kind: "sheet", pageId: "p1" })
})

it.each([["s2", "p1"], ["s1", "p2"]])("does not suppress a different document during restore: %s/%s", (chat, page) => {
  setWidth(1024)
  useDrawerStore.setState({ open: false, activeTab: "artifacts" })
  const view = render(delayed("s1"))
  view.rerender(delayed(chat, page))
  expect(useDrawerStore.getState().open).toBe(true)
  expect(pageOf(useV5PanelMemory.getState().sessions[keyOf(chat)].document)).toBe(page)
})
