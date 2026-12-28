import { currentOpenDocument, useKeepDrawn, useReportOpenDocument } from "../../artifact-context/open-document"
import { useEffect, useState } from "react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { act, fireEvent, render, screen } from "@testing-library/react"

const saved = vi.hoisted(() => ({ values: new Map<string, unknown>(), save: vi.fn() }))

vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "user-1" } } }) }))
vi.mock("@/hooks/use-user-preference", async () => {
  const { useState } = await import("react")
  return {
    useUserPreference: <T,>(key: string, fallback: T) => {
      const [value, setValue] = useState<T>(() => (saved.values.has(key) ? saved.values.get(key) as T : fallback))
      return [value, (next: T) => { saved.save(key, next); saved.values.set(key, next); setValue(next) }] as const
    },
  }
})
// The tab bodies have their own tests; here they only say which one is shown.
vi.mock("../panel/tabs/artifacts-tab", () => ({ V5ArtifactsTab: () => <p>artifacts body</p> }))
vi.mock("../panel/tabs/work-tab", () => ({ V5WorkTab: () => <p>work body</p> }))
vi.mock("../panel/tabs/memory-tab", () => ({ V5MemoryTab: () => <p>memory body</p> }))
vi.mock("../panel/tabs/files-tab", () => ({
  V5FilesTab: ({ onPreviewFile }: { onPreviewFile: (file: V5PanelFile, opener: HTMLButtonElement) => void }) =>
    <><p>files body</p><button onClick={event => onPreviewFile({ name: "notes.txt", path: "c1/notes.txt", crewId: "c1", size: 12 }, event.currentTarget)}>Preview notes.txt</button></>,
}))
vi.mock("../../files/file-workspace", () => ({
  FileWorkspace: ({ file, workspaceId, readOnly }: FileWorkspaceProps) =>
    <p>{JSON.stringify({ file, workspaceId, readOnly })}</p>,
}))

import { V5RightPanel } from "../panel/v5-right-panel"
import { claimKeyboard } from "@/components/ui/confirm-host"
import { v5PanelShortcut } from "../panel/shortcuts"
import type { FileWorkspaceProps } from "../../files/file-workspace"
import type { V5PanelDocument, V5PanelFile, V5PanelTab, V5RightPanelProps } from "../panel/types"

function setWidth(width: number) {
  Object.defineProperty(window, "innerWidth", { configurable: true, value: width })
  act(() => { window.dispatchEvent(new Event("resize")) })
}

function props(overrides: Partial<V5RightPanelProps> = {}): V5RightPanelProps {
  return {
    sessionId: "s1", agentId: "a1", agentName: "Scout", crewName: "Research crew", executionProfile: "trusted",
    open: true, onOpenChange: vi.fn(), activeTab: "artifacts", onTabChange: vi.fn(), openDocument: null,
    onCloseDocument: vi.fn(), onAddFileToMessage: vi.fn(), runActive: false, ...overrides,
  }
}

/** A panel whose open state and tab live in the test, as ChatPanel keeps them in the drawer store. */
function Controlled({ initial, document, onChange }: { initial?: Partial<V5RightPanelProps>; document?: V5PanelDocument | null; onChange?: (open: boolean, tab: V5PanelTab) => void }) {
  const [open, setOpen] = useState(initial?.open ?? true)
  const [tab, setTab] = useState<V5PanelTab>(initial?.activeTab ?? "artifacts")
  useEffect(() => { onChange?.(open, tab) }, [open, tab, onChange])
  return <V5RightPanel {...props({ ...initial, open, activeTab: tab, onOpenChange: setOpen, onTabChange: setTab, openDocument: document })} />
}

let mounts = 0
function Editor() {
  useKeepDrawn()
  const [value, setValue] = useState("")
  useEffect(() => { mounts += 1 }, [])
  return <input aria-label="Cell B2" value={value} onChange={event => setValue(event.target.value)} />
}

beforeEach(() => {
  saved.values.clear()
  saved.save.mockClear()
  mounts = 0
  setWidth(1440)
})
afterEach(() => setWidth(1440))

it("keeps the original crew file scope, closes on Escape and clears the preview on scope changes", () => {
  const panel = props({ activeTab: "files", workspaceId: "ws-1", viewerId: "user-1" })
  const view = render(<V5RightPanel {...panel} />)
  fireEvent.click(screen.getByRole("button", { name: "Preview notes.txt" }))
  const preview = screen.getByTestId("v5-document-host")
  expect(preview).toBeVisible()
  expect(preview).toHaveTextContent(JSON.stringify({
    file: { path: "c1/notes.txt", name: "notes.txt", scope: { kind: "crew", crewId: "c1" } },
    workspaceId: "ws-1",
    readOnly: true,
  }))
  fireEvent.keyDown(preview, { key: "Escape" })
  expect(screen.queryByTestId("v5-document-host")).not.toBeInTheDocument()
  fireEvent.click(screen.getByRole("button", { name: "Preview notes.txt" }))
  view.rerender(<V5RightPanel {...panel} workspaceId="ws-2" />)
  expect(screen.queryByTestId("v5-document-host")).not.toBeInTheDocument()
})

it("keeps a previewed crew file mounted under another tab and under a document of the chat", () => {
  const panel = props({ activeTab: "files", workspaceId: "ws-1", viewerId: "user-1" })
  const view = render(<V5RightPanel {...panel} />)
  fireEvent.click(screen.getByRole("button", { name: "Preview notes.txt" }))
  const file = screen.getByText(/c1\/notes\.txt/)
  view.rerender(<V5RightPanel {...panel} activeTab="work" />)
  expect(file).toBeInTheDocument()
  expect(file).not.toBeVisible()
  // Hidden, it is no document of the panel: a result of the agent may open by itself.
  expect(document.querySelector("[data-v5-document-host]")).toBeNull()
  view.rerender(<V5RightPanel {...panel} openDocument={{ id: "sheet:1", title: "Sheet", content: <p>the sheet</p> }} />)
  expect(file).not.toBeVisible()
  expect(screen.getByText("the sheet")).toBeVisible()
  view.rerender(<V5RightPanel {...panel} />)
  expect(screen.getByText(/c1\/notes\.txt/)).toBe(file)
  expect(file).toBeVisible()
})

describe("V5RightPanel rail (P1, P2, P3)", () => {
  it("shows four icon buttons on the right, with the shortcut, and only the tab title and Close in the header", () => {
    render(<V5RightPanel {...props()} />)
    const rail = screen.getByRole("navigation", { name: "Side panel" })
    expect([...rail.querySelectorAll("button")].map(b => b.getAttribute("aria-label"))).toEqual(["Artifacts", "Work", "Memory", "Files"])
    expect(screen.getByTestId("v5-rail-work").getAttribute("aria-keyshortcuts")).toBe("Alt+2")
    const header = screen.getByRole("heading", { name: "Artifacts" }).closest("header")!
    expect(header.querySelectorAll("button")).toHaveLength(1)
    expect(screen.getByRole("button", { name: "Close side panel" })).toBeTruthy()
  })

  it("marks the open tab with aria-current, and none while the panel is closed (the rail stays)", () => {
    const { rerender } = render(<V5RightPanel {...props({ activeTab: "memory" })} />)
    expect(screen.getByTestId("v5-rail-memory").getAttribute("aria-current")).toBe("page")
    expect(screen.getByTestId("v5-rail-artifacts").getAttribute("aria-current")).toBeNull()
    rerender(<V5RightPanel {...props({ activeTab: "memory", open: false })} />)
    expect(screen.getByRole("navigation", { name: "Side panel" }).hidden).toBe(false)
    expect(screen.getByTestId("v5-rail-memory").getAttribute("aria-current")).toBeNull()
    expect(screen.getByTestId("v5-right-panel").hidden).toBe(true)
  })

  it("closes on a click on the active tab, switches on another, and opens a closed panel on the clicked tab", () => {
    const onOpenChange = vi.fn(), onTabChange = vi.fn()
    const { rerender } = render(<V5RightPanel {...props({ onOpenChange, onTabChange })} />)
    fireEvent.click(screen.getByTestId("v5-rail-artifacts"))
    expect(onOpenChange).toHaveBeenLastCalledWith(false)
    fireEvent.click(screen.getByTestId("v5-rail-work"))
    expect(onTabChange).toHaveBeenLastCalledWith("work")
    onOpenChange.mockClear()
    rerender(<V5RightPanel {...props({ onOpenChange, onTabChange, open: false })} />)
    fireEvent.click(screen.getByTestId("v5-rail-files"))
    expect(onTabChange).toHaveBeenLastCalledWith("files")
    expect(onOpenChange).toHaveBeenLastCalledWith(true)
  })

  it("puts a dot on Work while a task runs", () => {
    const { rerender } = render(<V5RightPanel {...props()} />)
    expect(screen.queryByTestId("v5-work-dot")).toBeNull()
    rerender(<V5RightPanel {...props({ runActive: true })} />)
    expect(screen.getByTestId("v5-work-dot")).toBeTruthy()
    expect(screen.getByTestId("v5-rail-work").getAttribute("aria-label")).toBe("Work, a task is running")
  })
})

describe("V5RightPanel resize handle (P4)", () => {
  it("moves with the arrow keys, Home and End, and stores the width as the user's preference", () => {
    render(<V5RightPanel {...props()} />)
    const handle = screen.getByRole("separator", { name: "Resize side panel" })
    expect(handle.getAttribute("aria-valuenow")).toBe("460")
    fireEvent.keyDown(handle, { key: "ArrowLeft" })
    expect(saved.save).toHaveBeenLastCalledWith("chat.v5.panel.width.user-1", 492)
    expect(handle.getAttribute("aria-valuenow")).toBe("492")
    fireEvent.keyDown(handle, { key: "ArrowRight" })
    fireEvent.keyDown(handle, { key: "ArrowRight" })
    expect(handle.getAttribute("aria-valuenow")).toBe("428")
    fireEvent.keyDown(handle, { key: "Home" })
    expect(handle.getAttribute("aria-valuenow")).toBe("300")
    fireEvent.keyDown(handle, { key: "End" })
    expect(saved.save).toHaveBeenLastCalledWith("chat.v5.panel.width.user-1", 1100)
  })

  it("reads the stored width back on the next mount", () => {
    saved.values.set("chat.v5.panel.width.user-1", 612)
    render(<V5RightPanel {...props()} />)
    expect(screen.getByRole("separator").getAttribute("aria-valuenow")).toBe("612")
    expect((screen.getByTestId("v5-right-panel") as HTMLElement).style.width).toBe("612px")
  })

  it("cycles the preset widths on double-click", () => {
    render(<V5RightPanel {...props()} />)
    const handle = screen.getByRole("separator")
    fireEvent.doubleClick(handle)
    expect(handle.getAttribute("aria-valuenow")).toBe("720")
    fireEvent.doubleClick(handle)
    expect(handle.getAttribute("aria-valuenow")).toBe("922")
    fireEvent.doubleClick(handle)
    expect(handle.getAttribute("aria-valuenow")).toBe("400")
  })

  it("closes the panel when dragged below 260 px, and keeps the stored width", () => {
    const onOpenChange = vi.fn()
    render(<div data-testid="row"><V5RightPanel {...props({ onOpenChange })} /></div>)
    vi.spyOn(screen.getByTestId("row"), "getBoundingClientRect").mockReturnValue({ left: 0, right: 1440, width: 1440, top: 0, bottom: 900, height: 900, x: 0, y: 0, toJSON: () => ({}) })
    const handle = screen.getByRole("separator")
    fireEvent.pointerDown(handle, { button: 0, pointerId: 1, clientX: 932 })
    fireEvent.pointerMove(handle, { pointerId: 1, clientX: 1300 })
    fireEvent.pointerUp(handle, { pointerId: 1, clientX: 1300 })
    expect(onOpenChange).toHaveBeenCalledWith(false)
    expect(saved.save).not.toHaveBeenCalled()
  })
})

describe("V5RightPanel on a tablet and a phone (P11, P12)", () => {
  it("lies over the thread on a tablet beside the rail, with a scrim that closes it", () => {
    setWidth(1024)
    const onOpenChange = vi.fn()
    render(<V5RightPanel {...props({ onOpenChange })} />)
    const panel = screen.getByTestId("v5-right-panel")
    expect(panel.getAttribute("data-layout")).toBe("tablet")
    expect(panel.className).toContain("right-12")
    expect(screen.getByTestId("v5-rail").hidden).toBe(false)
    expect(screen.queryAllByRole("tab")).toHaveLength(0)
    expect(screen.getByTestId("v5-panel-scrim").className).toContain("right-12")
    fireEvent.click(screen.getByTestId("v5-panel-scrim"))
    expect(onOpenChange).toHaveBeenCalledWith(false)
  })

  it.each([1024, 1440])("keeps the rail of four tabs with the panel closed at %i px (P1)", (width) => {
    setWidth(width)
    const onOpenChange = vi.fn()
    const onTabChange = vi.fn()
    render(<V5RightPanel {...props({ open: false, onOpenChange, onTabChange })} />)
    expect(screen.getByTestId("v5-right-panel").hidden).toBe(true)
    expect(screen.getByTestId("v5-rail").hidden).toBe(false)
    expect(["artifacts", "work", "memory", "files"].map(tab => Boolean(screen.getByTestId(`v5-rail-${tab}`)))).toEqual([true, true, true, true])
    fireEvent.click(screen.getByTestId("v5-rail-memory"))
    expect(onTabChange).toHaveBeenCalledWith("memory")
    expect(onOpenChange).toHaveBeenCalledWith(true)
  })

  it("has no rail on a phone, open or closed", () => {
    setWidth(390)
    render(<V5RightPanel {...props({ open: false })} />)
    expect(screen.getByTestId("v5-rail").hidden).toBe(true)
  })

  it("is a fixed-height bottom sheet with a grab handle and the tabs as chips on a phone", () => {
    setWidth(390)
    const onTabChange = vi.fn()
    render(<V5RightPanel {...props({ activeTab: "work", onTabChange })} />)
    const panel = screen.getByTestId("v5-right-panel")
    expect(panel.getAttribute("data-layout")).toBe("phone")
    expect(panel.className).toContain("bottom-[var(--keyboard-inset,0px)]")
    expect(panel.className).toContain("h-[min(85dvh")
    expect(screen.getByTestId("v5-panel-grab")).toBeTruthy()
    const chips = screen.getAllByRole("tab")
    expect(chips.map(chip => chip.textContent)).toEqual(["Artifacts", "Work", "Memory", "Files"])
    expect(screen.getByTestId("v5-chip-work").getAttribute("aria-selected")).toBe("true")
    fireEvent.click(screen.getByTestId("v5-chip-files"))
    expect(onTabChange).toHaveBeenCalledWith("files")
    expect(screen.getByTestId("v5-panel-scrim")).toBeTruthy()
  })

  it("makes the sheet as tall as the screen when a document is expanded on a phone", () => {
    setWidth(390)
    const onMaximizedChange = vi.fn()
    render(<V5RightPanel {...props({ openDocument: { id: "doc-1", title: "Budget", content: <p>Document</p>, maximized: true, onMaximizedChange } })} />)
    const panel = screen.getByTestId("v5-right-panel")
    expect(onMaximizedChange).not.toHaveBeenCalled()
    expect(panel.getAttribute("data-maximized")).toBe("true")
    expect(panel.className).toContain("h-[calc(100dvh-var(--keyboard-inset,0px))]")
  })
})

describe("V5RightPanel expanded on a tablet", () => {
  it("covers the whole row, rail included, and stays so until the person makes it smaller", () => {
    setWidth(900)
    const onMaximizedChange = vi.fn()
    const doc = { id: "doc-1", title: "Budget", content: <p>Document</p>, onMaximizedChange }
    const { rerender } = render(<V5RightPanel {...props({ openDocument: { ...doc, maximized: true } })} />)
    const panel = screen.getByTestId("v5-right-panel")
    expect(panel.getAttribute("data-layout")).toBe("tablet")
    expect(panel.getAttribute("data-maximized")).toBe("true")
    expect(panel.className).toContain("inset-0")
    expect(panel.className).not.toContain("640px")
    expect(screen.getByTestId("v5-rail").hidden).toBe(true)
    expect(onMaximizedChange).not.toHaveBeenCalled()
    rerender(<V5RightPanel {...props({ openDocument: { ...doc, maximized: false } })} />)
    expect(panel.className).toContain("640px")
    expect(screen.getByTestId("v5-rail").hidden).toBe(false)
  })
})

describe("V5RightPanel profiles (P13)", () => {
  it("renders nothing for a restricted or pending chat", () => {
    const { container, rerender } = render(<V5RightPanel {...props({ executionProfile: "restricted" })} />)
    expect(container.innerHTML).toBe("")
    rerender(<V5RightPanel {...props({ executionProfile: "pending" })} />)
    expect(container.innerHTML).toBe("")
  })
})

/** Out of sight, yet neither fully transparent, hidden nor behind the page: Chrome gives such a frame about one picture
 *  a second, and the editor takes what was typed picture by picture. */
function expectDrawnUnseen(element: HTMLElement) {
  expect(element.hidden).toBe(false)
  expect(Number(element.style.opacity)).toBeGreaterThan(0); expect(Number(element.style.opacity)).toBeLessThan(0.002)
  expect(element).toHaveAttribute("inert"); expect(element).toHaveAttribute("aria-hidden", "true")
  expect(element.className).toContain("pointer-events-none"); expect(element.className).not.toMatch(/-z-/)
}

describe("V5RightPanel editor lifecycle (P14)", () => {
  const sheet: V5PanelDocument = { id: "sheet:p1", title: "Sheet panel", content: <Editor /> }

  it("keeps the same editor instance and its unsaved cell across Work and back, close and reopen, and tablet and back", () => {
    render(<Controlled document={sheet} />)
    const cell = screen.getByLabelText("Cell B2") as HTMLInputElement
    fireEvent.change(cell, { target: { value: "1 250 000" } })

    fireEvent.click(screen.getByTestId("v5-rail-work"))
    expect(screen.getByText("work body")).toBeTruthy()
    // Drawn at full speed, so the editor can still save, but unseen and out of reach.
    expectDrawnUnseen(screen.getByTestId("v5-document-host"))
    expect(cell.closest("[inert]")).not.toBeNull()
    expect(screen.getByLabelText("Cell B2", { selector: "input" })).toBe(cell)

    setWidth(900)
    expect(screen.getByTestId("v5-right-panel").getAttribute("data-layout")).toBe("tablet")
    setWidth(1440)

    fireEvent.click(screen.getByTestId("v5-rail-artifacts"))
    expect(cell).toBeVisible()
    expect(cell.closest("[inert]")).toBeNull()
    fireEvent.click(screen.getByTestId("v5-rail-artifacts"))
    expectDrawnUnseen(screen.getByTestId("v5-right-panel"))
    fireEvent.click(screen.getByTestId("v5-rail-artifacts"))

    expect(screen.getByLabelText("Cell B2")).toBe(cell)
    expect(cell.value).toBe("1 250 000")
    expect(mounts).toBe(1)
  })

  it("closes the document through onCloseDocument on Escape inside the panel", () => {
    const onCloseDocument = vi.fn()
    render(<V5RightPanel {...props({ openDocument: sheet, onCloseDocument })} />)
    fireEvent.keyDown(screen.getByLabelText("Cell B2"), { key: "Escape" })
    expect(onCloseDocument).toHaveBeenCalled()
  })

  it("leaves the keyboard in the document when the window gets narrower, and still takes it when it opens over the thread", () => {
    const doc: V5PanelDocument = { id: "sheet", title: "Budget", content: <Editor /> }
    render(<><button>Message</button><Controlled document={doc} /></>)
    const cell = screen.getByLabelText("Cell B2"), close = () => screen.getByRole("button", { name: "Close side panel" })
    cell.focus()
    setWidth(1000)
    expect(document.activeElement).toBe(cell)
    setWidth(600)
    expect(document.activeElement).toBe(cell)
    // The thread is covered now: the keyboard must not stay under the scrim.
    setWidth(1440)
    screen.getByRole("button", { name: "Message" }).focus()
    setWidth(1000)
    expect(document.activeElement).toBe(close())
    fireEvent.click(close())
    fireEvent.click(screen.getByTestId("v5-rail-artifacts"))
    expect(document.activeElement).toBe(close())
  })

  it("returns focus to the thread card that opened the document without moving the thread (P15)", async () => {
    const scroller = document.createElement("div")
    const card = document.createElement("button")
    scroller.appendChild(card)
    document.body.appendChild(scroller)
    Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 4000 })
    Object.defineProperty(scroller, "clientHeight", { configurable: true, value: 800 })
    scroller.scrollTop = 1234
    const focus = vi.spyOn(card, "focus")
    const { rerender } = render(<V5RightPanel {...props({ openDocument: { ...sheet, opener: card } })} />)
    rerender(<V5RightPanel {...props({ openDocument: null })} />)
    scroller.scrollTop = 0
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 50)) })
    expect(focus).toHaveBeenCalledWith({ preventScroll: true })
    expect(scroller.scrollTop).toBe(1234)
    scroller.remove()
  })

  it("leaves the keyboard to a document that waits for it, and gives it to the card again afterwards", async () => {
    const card = document.createElement("button"); document.body.appendChild(card)
    const focus = vi.spyOn(card, "focus"), release = claimKeyboard()
    const { rerender } = render(<V5RightPanel {...props({ openDocument: { ...sheet, opener: card } })} />)
    rerender(<V5RightPanel {...props({ openDocument: null })} />)
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 50)) })
    expect(focus).not.toHaveBeenCalled()
    release()
    rerender(<V5RightPanel {...props({ openDocument: { ...sheet, opener: card } })} />)
    rerender(<V5RightPanel {...props({ openDocument: null })} />)
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 50)) })
    expect(focus).toHaveBeenCalledOnce()
    card.remove()
  })

  it("gives the thread its room back when a maximised document is hidden (P5)", () => {
    const onMaximizedChange = vi.fn()
    const { rerender } = render(<V5RightPanel {...props({ openDocument: { ...sheet, maximized: true, onMaximizedChange } })} />)
    expect(screen.getByTestId("v5-right-panel").getAttribute("data-maximized")).toBe("true")
    expect(screen.getByRole("separator", { hidden: true }).hidden).toBe(true)
    rerender(<V5RightPanel {...props({ activeTab: "work", openDocument: { ...sheet, maximized: true, onMaximizedChange } })} />)
    expect(onMaximizedChange).toHaveBeenCalledWith(false)
  })
})

describe("panel shortcuts (P10)", () => {
  const key = (code: string, extra: Partial<KeyboardEvent> = {}) => ({ code, altKey: true, ctrlKey: false, metaKey: false, shiftKey: false, defaultPrevented: false, ...extra })

  it("maps ⌥1–⌥4 to the tabs and ⌥0 to the panel by physical key, and ignores AltGr, ⌘ and ⇧", () => {
    expect(v5PanelShortcut(key("Digit1"))).toEqual({ kind: "tab", tab: "artifacts" })
    expect(v5PanelShortcut(key("Digit4"))).toEqual({ kind: "tab", tab: "files" })
    expect(v5PanelShortcut(key("Digit0"))).toEqual({ kind: "toggle" })
    expect(v5PanelShortcut(key("Digit5"))).toBeNull()
    expect(v5PanelShortcut(key("KeyB"))).toBeNull()
    expect(v5PanelShortcut(key("Digit1", { ctrlKey: true }))).toBeNull()
    expect(v5PanelShortcut(key("Digit1", { metaKey: true }))).toBeNull()
    expect(v5PanelShortcut(key("Digit1", { shiftKey: true }))).toBeNull()
    expect(v5PanelShortcut(key("Digit1", { altKey: false }))).toBeNull()
  })

  it("is layout-safe on Linux and Windows: the physical digit counts, whatever character the layout types", () => {
    // US Linux/Windows: Alt+1 types "1"; French AZERTY: the Digit1 key types "&", Digit2 "é";
    // Czech QWERTZ: Digit2 types "ě"; German: Digit0 types "=" with ⇧ only, "0" plain.
    expect(v5PanelShortcut({ ...key("Digit1"), key: "1" } as never)).toEqual({ kind: "tab", tab: "artifacts" })
    expect(v5PanelShortcut({ ...key("Digit1"), key: "&" } as never)).toEqual({ kind: "tab", tab: "artifacts" })
    expect(v5PanelShortcut({ ...key("Digit2"), key: "é" } as never)).toEqual({ kind: "tab", tab: "work" })
    expect(v5PanelShortcut({ ...key("Digit2"), key: "ě" } as never)).toEqual({ kind: "tab", tab: "work" })
    expect(v5PanelShortcut({ ...key("Digit0"), key: "0" } as never)).toEqual({ kind: "toggle" })
    // A key that types a digit on another layout is not ours: only the physical digit row counts.
    expect(v5PanelShortcut({ ...key("KeyQ"), key: "1" } as never)).toBeNull()
    expect(v5PanelShortcut({ ...key("Numpad1"), key: "1" } as never)).toBeNull()
    // Windows AltGr arrives as Ctrl+Alt and types a character (AltGr+2 = "@" on Czech): never a panel key.
    expect(v5PanelShortcut({ ...key("Digit2", { ctrlKey: true }), key: "@" } as never)).toBeNull()
  })

  it("prints the keys for the platform: ⌥ on a Mac, Alt+ elsewhere", async () => {
    const { shortcutLabel } = await import("../panel/shortcuts")
    const { v5PaletteShortcuts } = await import("../v5-slots")
    expect(shortcutLabel("files", true)).toBe("⌥4")
    expect(shortcutLabel("files", false)).toBe("Alt+4")
    expect(v5PaletteShortcuts(false)).toEqual({ "toggle-drawer": "Alt+0", "open-artifacts": "Alt+1" })
    expect(v5PaletteShortcuts(true)).toEqual({ "toggle-drawer": "⌥0", "open-artifacts": "⌥1" })
  })

  it("on Linux a keydown with the layout's own character still switches the tab", () => {
    const changes: [boolean, V5PanelTab][] = []
    render(<Controlled document={{ id: "sheet:p1", title: "Sheet panel", content: <Editor /> }} onChange={(open, tab) => changes.push([open, tab])} />)
    fireEvent.keyDown(window, { code: "Digit3", key: "š", altKey: true })
    expect(changes.at(-1)).toEqual([true, "memory"])
    fireEvent.keyDown(window, { code: "Digit3", key: "#", altKey: true, ctrlKey: true })
    expect(changes.at(-1)).toEqual([true, "memory"])
  })

  it("never takes ⌥digits while the person is typing (⌥2 is @ and ⌥3 is # on a Spanish Mac)", () => {
    const changes: [boolean, V5PanelTab][] = []
    render(<><Controlled document={null} onChange={(open, tab) => changes.push([open, tab])} /><textarea aria-label="Message" /><input aria-label="Search" /><div contentEditable suppressContentEditableWarning aria-label="Rich" /></>)
    const before = [...changes]
    for (const label of ["Message", "Search", "Rich"]) {
      const target = screen.getByLabelText(label)
      expect(fireEvent.keyDown(target, { code: "Digit2", key: "@", altKey: true })).toBe(true)
      expect(fireEvent.keyDown(target, { code: "Digit3", key: "#", altKey: true })).toBe(true)
      expect(fireEvent.keyDown(target, { code: "Digit0", key: "=", altKey: true })).toBe(true)
    }
    expect(changes).toEqual(before)
    fireEvent.keyDown(window, { code: "Digit2", key: "@", altKey: true })
    expect(changes.at(-1)).toEqual([true, "work"])
  })

  it("switches tabs from the keyboard even though ⌥2 types another character, and leaves an open editor alone", () => {
    const changes: [boolean, V5PanelTab][] = []
    render(<Controlled document={{ id: "sheet:p1", title: "Sheet panel", content: <Editor /> }} onChange={(open, tab) => changes.push([open, tab])} />)
    fireEvent.keyDown(window, { code: "Digit2", key: "™", altKey: true })
    expect(changes.at(-1)).toEqual([true, "work"])
    fireEvent.keyDown(window, { code: "Digit2", key: "™", altKey: true })
    expect(changes.at(-1)).toEqual([false, "work"])
    fireEvent.keyDown(window, { code: "Digit0", key: "º", altKey: true })
    expect(changes.at(-1)).toEqual([true, "work"])
    fireEvent.keyDown(window, { code: "Digit2", key: "2", altKey: true, ctrlKey: true })
    expect(changes.at(-1)).toEqual([true, "work"])
    fireEvent.keyDown(window, { code: "Digit1", key: "¡", altKey: true })
    expect(changes.at(-1)).toEqual([true, "artifacts"])
    fireEvent.keyDown(screen.getByLabelText("Cell B2"), { code: "Digit3", key: "£", altKey: true })
    expect(changes.at(-1)).toEqual([true, "artifacts"])
  })
})

it("reports the mounted Word document only while the person can see it", () => {
  function Word() {
    useReportOpenDocument("brief-chat", { page_id: "brief", format: "docx", view: "viewing" })
    return <textarea aria-label="Draft" defaultValue="TEST" />
  }
  const openDocument = { id: "brief", title: "Brief.docx", content: <Word /> }
  const { rerender } = render(<V5RightPanel {...props({ openDocument })} />)
  const draft = screen.getByLabelText("Draft")
  expect(currentOpenDocument("brief-chat")?.page_id).toBe("brief")
  for (const change of [{ open: false }, { activeTab: "work" }, { activeTab: "memory" }] as const) {
    rerender(<V5RightPanel {...props({ openDocument, ...change })} />)
    expect(currentOpenDocument("brief-chat")).toBeNull()
    expect(screen.getByLabelText("Draft")).toBe(draft)
  }
  rerender(<V5RightPanel {...props({ openDocument, activeTab: "files" })} />)
  expect(currentOpenDocument("brief-chat")?.page_id).toBe("brief")
})

describe("a document in a closed panel", () => {
  const Live = () => { useKeepDrawn(); return <button type="button">Cell B2</button> }
  const sheet = { id: "sheet:1", title: "Sheet", content: <Live /> }
  it.each([390, 900, 1440])("stays drawn, unseen and out of reach at %i px, so its editor can still save", (width) => {
    setWidth(width)
    const panel = props({ openDocument: sheet })
    const view = render(<V5RightPanel {...panel} />)
    const cell = screen.getByText("Cell B2")
    view.rerender(<V5RightPanel {...panel} open={false} />)
    const aside = screen.getByTestId("v5-right-panel")
    // display:none would stop the editor: a browser gives such a frame no animation frames.
    expectDrawnUnseen(aside)
    expect(aside.className).toMatch(/\b(fixed|absolute)\b/); expect(aside.className).not.toMatch(/\brelative\b/)
    expect(screen.queryByRole("button", { name: "Cell B2" })).toBeNull()
    view.rerender(<V5RightPanel {...panel} />)
    expect(screen.getByText("Cell B2")).toBe(cell); expect(cell).toBeVisible()
    expect(aside).not.toHaveAttribute("inert"); expect(aside).not.toHaveAttribute("aria-hidden")
  })
  it.each([390, 900, 1440])("hides a preview, which has no editor to save, at %i px and under Work and Memory", (width) => {
    setWidth(width)
    const panel = props({ openDocument: { id: "csv", title: "selection.csv", content: <button type="button">Row 2</button> } })
    const view = render(<V5RightPanel {...panel} />)
    const row = screen.getByText("Row 2"), aside = screen.getByTestId("v5-right-panel")
    view.rerender(<V5RightPanel {...panel} open={false} />)
    expect(aside.hidden).toBe(true); expect(aside).not.toHaveAttribute("data-unseen"); expect(aside).not.toHaveAttribute("inert")
    for (const activeTab of ["work", "memory"] as const) {
      view.rerender(<V5RightPanel {...panel} activeTab={activeTab} />)
      expect(screen.getByTestId("v5-document-host").hidden).toBe(true); expect(row).not.toBeVisible()
    }
    view.rerender(<V5RightPanel {...panel} />)
    expect(screen.getByText("Row 2")).toBe(row); expect(row).toBeVisible()
  })
  it("is made see-through once, not twice, when its tab is left and the panel then closed", () => {
    const view = render(<V5RightPanel {...props({ openDocument: sheet })} />)
    const aside = screen.getByTestId("v5-right-panel"), host = screen.getByTestId("v5-document-host")
    view.rerender(<V5RightPanel {...props({ openDocument: sheet, activeTab: "work" })} />)
    expectDrawnUnseen(host); expect(aside.style.opacity).toBe("")
    view.rerender(<V5RightPanel {...props({ openDocument: sheet, activeTab: "work", open: false })} />)
    expectDrawnUnseen(aside); expect(host.style.opacity).toBe("")
    expect(host.hidden).toBe(false); expect(host).toHaveAttribute("inert")
    view.rerender(<V5RightPanel {...props({ openDocument: sheet, activeTab: "work" })} />)
    expectDrawnUnseen(host); expect(aside.style.opacity).toBe("")
  })
  it("keeps an editor drawn that is kept behind nothing, with the panel open and closed", () => {
    const kept = { ...sheet, visible: false }
    const view = render(<V5RightPanel {...props({ openDocument: kept })} />), aside = screen.getByTestId("v5-right-panel")
    expectDrawnUnseen(screen.getByTestId("v5-document-host"))
    expect(aside).not.toHaveAttribute("inert")
    view.rerender(<V5RightPanel {...props({ openDocument: kept, open: false })} />)
    expectDrawnUnseen(aside)
  })
  it("follows an editor that opens or ends while the panel is closed", () => {
    const closed = (live: boolean) => <V5RightPanel {...props({ open: false, openDocument: { id: "d", title: "Doc", content: live ? <Live /> : <p>Preview</p> } })} />
    const view = render(closed(false)), aside = screen.getByTestId("v5-right-panel")
    expect(aside.hidden).toBe(true)
    view.rerender(closed(true)); expect(aside.hidden).toBe(false); expect(aside).toHaveAttribute("inert")
    view.rerender(closed(false)); expect(aside.hidden).toBe(true); expect(aside).not.toHaveAttribute("inert")
  })
  it("is taken away as before when it holds no document", () => {
    render(<V5RightPanel {...props({ open: false })} />)
    expect(screen.getByTestId("v5-right-panel").hidden).toBe(true)
  })
})
