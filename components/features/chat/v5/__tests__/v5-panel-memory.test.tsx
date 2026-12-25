import { beforeEach, describe, expect, it, vi } from "vitest"
import { act, renderHook } from "@testing-library/react"

import { useDrawerStore } from "@/stores/drawer-store"
import { toV5Tab, useV5SessionMemory } from "../panel/chat-panel-region"
import { useV5PanelMemory } from "../panel/panel-store"
import type { V5PanelDocument, V5RememberedDocument } from "../panel/types"

const sheet = (pageId: string): V5PanelDocument => ({ id: `sheet:${pageId}`, title: "Sheet panel", content: null, memory: { kind: "sheet", pageId } })

type Props = { sessionId: string; document: V5PanelDocument | null; canRestore: boolean }

beforeEach(() => {
  useV5PanelMemory.setState({ sessions: {} })
  useDrawerStore.setState({ open: true, activeTab: "artifacts" })
  localStorage.clear()
})

describe("per-session panel memory (P15)", () => {
  it("remembers the last tab and the open Sheet of each session and brings them back on return", () => {
    const restore = vi.fn<(doc: V5RememberedDocument) => void>()
    const { result, rerender } = renderHook((props: Props) => useV5SessionMemory({ ...props, restoreDocument: restore }),
      { initialProps: { sessionId: "A", document: null, canRestore: true } as Props })

    act(() => { result.current("artifacts"); useDrawerStore.getState().setActiveTab("artifacts") })
    rerender({ sessionId: "A", document: sheet("p1"), canRestore: true })
    expect(useV5PanelMemory.getState().sessions.A).toEqual({ tab: "artifacts", document: { kind: "sheet", pageId: "p1" } })

    // Session B: its own tab; A's Sheet is not B's and the switch itself writes nothing.
    act(() => { useV5PanelMemory.getState().remember("B", { tab: "files" }) })
    rerender({ sessionId: "B", document: null, canRestore: true })
    expect(useDrawerStore.getState().activeTab).toBe("files")
    expect(useV5PanelMemory.getState().sessions.A.document).toEqual({ kind: "sheet", pageId: "p1" })
    expect(restore).not.toHaveBeenCalled()

    // Back on A: Artifacts again, and the Sheet opens again once the chat can open it.
    rerender({ sessionId: "A", document: null, canRestore: false })
    expect(useDrawerStore.getState().activeTab).toBe("artifacts")
    expect(restore).not.toHaveBeenCalled()
    rerender({ sessionId: "A", document: null, canRestore: true })
    expect(restore).toHaveBeenCalledWith({ kind: "sheet", pageId: "p1" })
  })

  it("forgets the document when it is closed in the session, and keeps the panel open or closed as it was", () => {
    const { rerender } = renderHook((props: Props) => useV5SessionMemory({ ...props, restoreDocument: vi.fn() }),
      { initialProps: { sessionId: "A", document: sheet("p1"), canRestore: false } as Props })
    rerender({ sessionId: "A", document: sheet("p2"), canRestore: false })
    expect(useV5PanelMemory.getState().sessions.A.document).toEqual({ kind: "sheet", pageId: "p2" })
    act(() => { useDrawerStore.getState().setOpen(false) })
    rerender({ sessionId: "A", document: null, canRestore: false })
    expect(useV5PanelMemory.getState().sessions.A.document).toBeNull()
    act(() => { useV5PanelMemory.getState().remember("B", { tab: "memory" }) })
    rerender({ sessionId: "B", document: null, canRestore: false })
    expect(useDrawerStore.getState().open).toBe(false)
  })

  it("persists only valid memories and caps the number of sessions", () => {
    for (let i = 0; i < 105; i++) useV5PanelMemory.getState().remember(`s${i}`, { tab: "work" })
    const ids = Object.keys(useV5PanelMemory.getState().sessions)
    expect(ids).toHaveLength(100)
    expect(ids[0]).toBe("s5")
    expect(ids.at(-1)).toBe("s104")
  })

  it("reads tabs v5 does not have as Artifacts", () => {
    expect(toV5Tab("team")).toBe("artifacts")
    expect(toV5Tab("context")).toBe("artifacts")
    expect(toV5Tab("files")).toBe("files")
  })
})
