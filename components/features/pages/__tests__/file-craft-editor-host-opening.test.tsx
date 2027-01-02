import { act, cleanup, render, screen } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"

// Opening a Craft file that takes long, or in a browser that cannot open it, says so.
const m = vi.hoisted(() => ({ supported: true, created: vi.fn(), refused: false }))
vi.mock("@/lib/mooring/native-document-client", () => ({ createNativeDocumentClient: () => {
  m.created()
  const never = () => new Promise(() => {})
  if (m.refused) return { open: async () => ({ sessionId: "s", applicationId: "figcraft" }), read: () => new Promise((_, reject) => setTimeout(() => reject(new Error("native_private_read_refused")), 50)),
    lease: () => Promise.reject(new Error("native_lease_unavailable")), leaseAction: never, events: never, reauthorize: never, save: never, close: () => {}, releaseOnExit: () => true }
  return { open: never, read: never, lease: never, leaseAction: never, events: never, reauthorize: never, save: never, close: () => {}, releaseOnExit: () => true }
} }))
vi.mock("../native-craft-editor-host", () => ({ nativeCraftFrameURL: () => "https://editor.test/b/x/index.html" }))
vi.mock("../workbook-editor-host", () => ({ editorFrameSupported: () => m.supported, createEditorFrame: () => document.createElement("div") }))

import { FileCraftEditorHost } from "../file-craft-editor-host"

const show = () => render(<FileCraftEditorHost workspaceId="w" pageId="p" humanId="h" applicationId="figcraft" />)
beforeEach(() => { vi.useFakeTimers(); m.supported = true; m.refused = false; m.created.mockClear() })
afterEach(() => { cleanup(); vi.useRealTimers() })

describe("opening a Craft file", () => {
  it("names the browser that opens it instead of connecting forever", () => {
    m.supported = false
    show()
    expect(screen.getByRole("alert")).toHaveTextContent("FigCraft documents open in Chrome or Edge on a computer. Open this page there.")
    expect(m.created).not.toHaveBeenCalled()
  })

  it("over plain http says that the file needs https instead of connecting forever", () => {
    vi.stubGlobal("crypto", { getRandomValues: crypto.getRandomValues.bind(crypto) })
    try {
      show()
      expect(screen.getByRole("alert")).toHaveTextContent("FigCraft documents need a secure address (https). Ask your administrator to turn on https for this server.")
      expect(m.created).not.toHaveBeenCalled()
    } finally { vi.unstubAllGlobals() }
  })

  it("says what a slow opening waits for, then offers a reload", () => {
    show()
    expect(screen.queryByTestId("file-craft-slow")).toBeNull()
    act(() => { vi.advanceTimersByTime(4_000) })
    expect(screen.getByTestId("file-craft-slow")).toHaveTextContent("Downloading FigCraft. This is needed only the first time.")
    expect(screen.queryByRole("button", { name: "Reload" })).toBeNull()
    act(() => { vi.advanceTimersByTime(56_000) })
    expect(screen.getByTestId("file-craft-slow")).toHaveTextContent("FigCraft is still loading. Check your connection, or try again.")
    expect(screen.getByRole("button", { name: "Reload" })).toBeInTheDocument()
  })

  it("tells a person who may not read the file to ask for edit access, though the lease was refused first", async () => {
    m.refused = true
    show()
    await act(async () => { await vi.advanceTimersByTimeAsync(60) })
    expect(document.body).toHaveTextContent(/edit access/i)
    expect(document.body).not.toHaveTextContent("could not be opened")
  })
})
