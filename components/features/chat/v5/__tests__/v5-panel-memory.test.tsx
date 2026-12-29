import { beforeEach, describe, expect, it, vi } from "vitest"
import { act, renderHook } from "@testing-library/react"

import { useDrawerStore } from "@/stores/drawer-store"
import { toV5Tab, useV5SessionMemory } from "../panel/chat-panel-region"
import { useV5PanelMemory, v5PanelMemoryKey } from "../panel/panel-store"
import type { V5PanelDocument, V5RememberedDocument } from "../panel/types"

const sheet = (pageId: string): V5PanelDocument => ({ id: `sheet:${pageId}`, title: "Sheet panel", content: null, memory: { kind: "sheet", pageId } })

const KEY = v5PanelMemoryKey({ userId: "u1", workspaceId: "w", agentId: "a", sessionId: "c" })!

type Props = { sessionKey: string; document: V5PanelDocument | null; canRestore: boolean }

beforeEach(() => {
  useV5PanelMemory.setState({ sessions: {} })
  useDrawerStore.setState({ open: true, activeTab: "artifacts" })
  localStorage.clear()
})

describe("per-session panel memory (P15)", () => {
  it("remembers the last tab and the open Sheet of each session and brings them back on return", () => {
    const restore = vi.fn<(doc: V5RememberedDocument) => void>()
    const { result, rerender } = renderHook((props: Props) => useV5SessionMemory({ ...props, restoreDocument: restore }),
      { initialProps: { sessionKey: "A", document: null, canRestore: true } as Props })

    act(() => { result.current("artifacts"); useDrawerStore.getState().setActiveTab("artifacts") })
    rerender({ sessionKey: "A", document: sheet("p1"), canRestore: true })
    expect(useV5PanelMemory.getState().sessions.A).toEqual({ tab: "artifacts", document: { kind: "sheet", pageId: "p1" } })

    // Session B: its own tab; A's Sheet is not B's and the switch itself writes nothing.
    act(() => { useV5PanelMemory.getState().remember("B", { tab: "files" }) })
    rerender({ sessionKey: "B", document: null, canRestore: true })
    expect(useDrawerStore.getState().activeTab).toBe("files")
    expect(useV5PanelMemory.getState().sessions.A.document).toEqual({ kind: "sheet", pageId: "p1" })
    expect(restore).not.toHaveBeenCalled()

    // Back on A: Artifacts again, and the Sheet opens again once the chat can open it.
    rerender({ sessionKey: "A", document: null, canRestore: false })
    expect(useDrawerStore.getState().activeTab).toBe("artifacts")
    expect(restore).not.toHaveBeenCalled()
    rerender({ sessionKey: "A", document: null, canRestore: true })
    expect(restore).toHaveBeenCalledWith({ kind: "sheet", pageId: "p1" })
  })

  it("forgets the document when it is closed in the session, and keeps the panel open or closed as it was", () => {
    const { rerender } = renderHook((props: Props) => useV5SessionMemory({ ...props, restoreDocument: vi.fn() }),
      { initialProps: { sessionKey: "A", document: sheet("p1"), canRestore: false } as Props })
    rerender({ sessionKey: "A", document: sheet("p2"), canRestore: false })
    expect(useV5PanelMemory.getState().sessions.A.document).toEqual({ kind: "sheet", pageId: "p2" })
    act(() => { useDrawerStore.getState().setOpen(false) })
    rerender({ sessionKey: "A", document: null, canRestore: false })
    expect(useV5PanelMemory.getState().sessions.A.document).toBeNull()
    act(() => { useV5PanelMemory.getState().remember("B", { tab: "memory" }) })
    rerender({ sessionKey: "B", document: null, canRestore: false })
    expect(useDrawerStore.getState().open).toBe(false)
  })

  it("persists only valid memories and caps the number of sessions", () => {
    for (let i = 0; i < 105; i++) useV5PanelMemory.getState().remember(`s${i}`, { tab: "work" })
    const ids = Object.keys(useV5PanelMemory.getState().sessions)
    expect(ids).toHaveLength(100)
    expect(ids[0]).toBe("s5")
    expect(ids.at(-1)).toBe("s104")
  })

  it("keeps ids only, and drops what it does not know", () => {
    const merge = useV5PanelMemory.persist.getOptions().merge!
    const read = (document: unknown, closed?: unknown) => (merge({ sessions: { [KEY]: { tab: "files", document, closed } } }, useV5PanelMemory.getState()) as ReturnType<typeof useV5PanelMemory.getState>).sessions[KEY]
    expect(read({ kind: "page", pageId: "p1", name: "Secret" })).toEqual({ tab: "files", document: { kind: "page", pageId: "p1" } })
    expect(read({ kind: "attachment", attachmentId: "a1" }).document).toEqual({ kind: "attachment", attachmentId: "a1" })
    expect(read({ kind: "attachment", pageId: "p1" }).document).toBeNull()
    expect(read({ kind: "page", pageId: "../x" }).document).toBeNull()
    expect(read(null, ["p1", 3, "", "app:x"]).closed).toEqual(["p1", "app:x"])
  })

  it("keys the memory by person, workspace, agent and chat, and has none while one is missing", () => {
    const whole = { userId: "u1", workspaceId: "w", agentId: "a", sessionId: "c" }
    const keys = [whole, { ...whole, userId: "u2" }, { ...whole, workspaceId: "w2" }, { ...whole, agentId: "a2" }, { ...whole, sessionId: "c2" }].map(v5PanelMemoryKey)
    expect(new Set(keys).size).toBe(5)
    for (const missing of ["userId", "workspaceId", "agentId", "sessionId"]) expect(v5PanelMemoryKey({ ...whole, [missing]: null })).toBeNull()
  })

  it("drops records saved before the person was part of the key", () => {
    const merge = useV5PanelMemory.persist.getOptions().merge!
    const memory = { tab: "files", document: { kind: "page", pageId: "p1" }, closed: ["p2"] }
    const old = { "sess-1": memory, "123": memory, '["c"]': memory, '[null,"w","a","c"]': memory, [KEY]: memory }
    const read = merge({ sessions: old }, useV5PanelMemory.getState()) as ReturnType<typeof useV5PanelMemory.getState>
    expect(Object.keys(read.sessions)).toEqual([KEY])
  })

  it("remembers what the person closed until they open it again", () => {
    const { close, reopen, remember } = useV5PanelMemory.getState()
    const session = () => useV5PanelMemory.getState().sessions.A
    remember("A", { tab: "files", document: { kind: "page", pageId: "p1" } })
    close("A", "p1")
    expect(session()).toEqual({ tab: "files", document: null, closed: ["p1"] })
    for (let i = 0; i < 25; i++) close("A", `q${i}`)
    expect(session().closed).toHaveLength(20)
    reopen("A", "q24")
    expect(session().closed).not.toContain("q24")
  })

  it("reads tabs v5 does not have as Artifacts", () => {
    expect(toV5Tab("team")).toBe("artifacts")
    expect(toV5Tab("context")).toBe("artifacts")
    expect(toV5Tab("files")).toBe("files")
  })
})
