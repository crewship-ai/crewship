import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { act, cleanup, render } from "@testing-library/react"
import { useState } from "react"

const seen = vi.hoisted(() => ({ open: [] as boolean[] }))
vi.mock("../panel/v5-right-panel", () => ({ V5RightPanel: ({ open }: { open: boolean }) => { seen.open.push(open); return null } }))
vi.mock("../../composer/attachment-zone", () => ({ EnsureChatSessionProvider: ({ children }: { children: React.ReactNode }) => children, useAttachmentUpload: () => ({ upload: vi.fn() }) }))

import { V5ChatPanelRegion } from "../panel/chat-panel-region"
import { useV5PanelMemory } from "../panel/panel-store"
import type { V5PanelDocument } from "../panel/types"
import { useDrawerStore } from "@/stores/drawer-store"

const setWidth = (width: number) => Object.defineProperty(window, "innerWidth", { configurable: true, value: width })

/** ChatPanel's part: a remembered Sheet opens again through restoreDocument. */
function Host() {
  const [doc, setDoc] = useState<V5PanelDocument | null>(null)
  return <V5ChatPanelRegion sessionId="s1" agentId="a1" agentName="Scout" executionProfile="trusted" workspaceId="ws" viewerId="u" runActive={false}
    openDocument={doc} onCloseDocument={() => setDoc(null)} canRestoreDocument
    restoreDocument={remembered => setDoc({ id: `sheet:${remembered.pageId}`, title: "Sheet panel", memory: remembered, content: <div /> })} />
}

beforeEach(() => {
  seen.open = []
  useV5PanelMemory.setState({ sessions: { s1: { tab: "artifacts", document: { kind: "sheet", pageId: "p1" } } } })
})
afterEach(() => { cleanup(); setWidth(1024) })

describe("entering a chat with a remembered document", () => {
  it.each([390, 1024])("keeps the overlay closed from the first render at %s px", width => {
    setWidth(width)
    useDrawerStore.setState({ open: true, activeTab: "artifacts" })
    render(<Host />)
    expect(useDrawerStore.getState().open).toBe(false)
    expect(seen.open.every(open => !open)).toBe(true)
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
    expect(useV5PanelMemory.getState().sessions.s1.document?.pageId).toBe("p1")
    if (action === "close") act(() => useDrawerStore.getState().setOpen(false))
    if (action === "work" || action === "memory") act(() => useDrawerStore.getState().setActiveTab(action))
    first.unmount()
    // The global drawer can have been closed in another chat.
    useDrawerStore.setState({ open: false, activeTab: "work" })
    render(<Host />)
    expect(useDrawerStore.getState().open).toBe(action === "visible")
    expect(useV5PanelMemory.getState().sessions.s1.document?.pageId).toBe(action === "visible" ? "p1" : undefined)
  })
})
