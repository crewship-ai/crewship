import { act, cleanup, render, screen } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"

// Opening a Craft file that takes long, or in a browser that cannot open it, says so.
const m = vi.hoisted(() => ({ supported: true, created: vi.fn() }))
vi.mock("@/lib/mooring/native-document-client", () => ({ createNativeDocumentClient: () => {
  m.created()
  const never = () => new Promise(() => {})
  return { open: never, read: never, lease: never, leaseAction: never, events: never, reauthorize: never, save: never, close: () => {}, releaseOnExit: () => true }
} }))
vi.mock("../native-craft-editor-host", () => ({ nativeCraftFrameURL: () => "https://editor.test/b/x/index.html" }))
vi.mock("../workbook-editor-host", () => ({ editorFrameSupported: () => m.supported, createEditorFrame: () => document.createElement("div") }))

import { FileCraftEditorHost } from "../file-craft-editor-host"

const show = () => render(<FileCraftEditorHost workspaceId="w" pageId="p" applicationId="figcraft" />)
beforeEach(() => { vi.useFakeTimers(); m.supported = true; m.created.mockClear() })
afterEach(() => { cleanup(); vi.useRealTimers() })

describe("opening a Craft file", () => {
  it("names the browser that opens it instead of connecting forever", () => {
    m.supported = false
    show()
    expect(screen.getByRole("alert")).toHaveTextContent("FigCraft documents open in Chrome or Edge on a computer. Open this page there.")
    expect(m.created).not.toHaveBeenCalled()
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
})
