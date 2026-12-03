import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"

vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "ws-test", loading: false }) }))
vi.mock("@/hooks/use-auth", async (orig) => ({
  ...(await orig<typeof import("@/hooks/use-auth")>()),
  useSessionSafe: () => ({ data: { user: { id: "user-test", name: "t", email: "" } }, status: "authenticated" }),
}))
const toasts = vi.hoisted(() => ({ plain: vi.fn(), error: vi.fn() }))
vi.mock("@/lib/toast", () => ({ toast: Object.assign(toasts.plain, { error: toasts.error, success: vi.fn(), info: vi.fn(), warning: vi.fn(), dismiss: vi.fn() }) }))

import { ChatComposer } from "../../composer/chat-composer"
import { V5Composer } from "../composer/v5-composer"
import { SCREEN_CAPTURE_REFUSED } from "../composer/v5-capture"
import { PLUS_MENU_HINT } from "../composer/v5-plus-menu"
import { handOffFiles, takeHandedOffFiles } from "../composer/handed-off-files"
import { useComposerStore } from "@/stores/composer-store"
import { useDrawerStore } from "@/stores/drawer-store"

const K = "user-test::ws-test::sess-1"
const ensureSession = vi.fn(async () => true)
const sendMessage = vi.fn(async () => true)
const stopGeneration = vi.fn()
const onOpenCommands = vi.fn()

function mount({ isStreaming = false, panelAvailable = true, artifacts = false, held = false, heldMessageKept = false }: { isStreaming?: boolean; panelAvailable?: boolean; artifacts?: boolean; held?: boolean; heldMessageKept?: boolean } = {}) {
  return render(
    <div id="chat-conversation-column">
      <V5Composer agentName="Scout" modelLabel="Opus 5.5" isStreaming={isStreaming} sessionId="sess-1" panelAvailable={panelAvailable} onOpenCommands={onOpenCommands} held={held} heldMessageKept={heldMessageKept}>
        <ChatComposer agentId="agent-1" sessionId="sess-1" agentName="Scout" variant="desktop" isStreaming={isStreaming} connectionStatus="connected"
          stopGeneration={stopGeneration} ensureSession={ensureSession} sendMessage={sendMessage} artifactCreationEnabled={artifacts}
          mentionMembers={[{ id: "agent-1", slug: "scout", name: "Scout", kind: "agent" }, { id: "u2", slug: "janan", name: "Jana N", kind: "human" }]} />
      </V5Composer>
    </div>,
  )
}

const box = () => screen.getByRole("textbox") as HTMLTextAreaElement
function openPlus() {
  fireEvent.pointerDown(screen.getByRole("button", { name: "Add files and more" }), { button: 0, ctrlKey: false, pointerId: 1 })
  return screen.getByTestId("v5-plus-menu")
}
function sized(name: string, size: number, type = "text/plain") {
  const f = new File(["x"], name, { type })
  Object.defineProperty(f, "size", { value: size })
  return f
}
function dragEvent(type: string, files: File[]) {
  const e = new Event(type, { bubbles: true, cancelable: true })
  Object.defineProperty(e, "dataTransfer", { value: { types: ["Files"], files, dropEffect: "none" } })
  return e
}
const okUpload = (name: string) => ({ ok: true, status: 200, json: async () => ({ path: `attachments/sess-1/${name}`, agent_path: `/output/scout/attachments/sess-1/${name}` }) })

beforeEach(() => {
  useComposerStore.setState({ attachments: {}, drafts: {} })
  useDrawerStore.setState({ open: false, activeTab: "artifacts" })
  vi.clearAllMocks()
  global.fetch = vi.fn(async (url: RequestInfo | URL) => okUpload(String(url).includes("attachments") ? "a.txt" : "x")) as unknown as typeof fetch
})
afterEach(() => {
  vi.unstubAllEnvs()
  delete (window as unknown as { webkitSpeechRecognition?: unknown }).webkitSpeechRecognition
  Object.defineProperty(navigator, "mediaDevices", { value: undefined, configurable: true })
})

describe("V5Composer tools (C2)", () => {
  it("puts +, the disclaimer and the model in one footer row; the old paperclip and + New artifact are gone", () => {
    mount()
    const footer = screen.getByTestId("v5-composer-footer")
    expect(within(footer).getByRole("button", { name: "Add files and more" })).toBeInTheDocument()
    expect(footer).toHaveTextContent("Scout is AI and can make mistakes")
    expect(footer).toHaveTextContent("Opus 5.5")
    expect(screen.queryByRole("button", { name: "Attach files" })).toBeNull()
    expect(screen.queryByRole("button", { name: "New artifact" })).toBeNull()
    expect(box()).toHaveAttribute("placeholder", "Reply to Scout")
  })

  it("the row's right end takes a trailing control before the model (New chat's agent picker)", () => {
    render(<V5Composer agentName="Scout" modelLabel="Opus 5.5" isStreaming={false} trailing={<button type="button">Scout ▾</button>}><textarea aria-label="Message" /></V5Composer>)
    const footer = screen.getByTestId("v5-composer-footer")
    expect(within(footer).getByRole("button", { name: "Scout ▾" })).toBeInTheDocument()
    expect(footer.textContent?.indexOf("Scout ▾")).toBeLessThan(footer.textContent?.indexOf("Opus 5.5") ?? 0)
  })

  it("send is an arrow and Stop a filled square", () => {
    const { unmount } = mount()
    expect(screen.getByRole("button", { name: "Submit" }).querySelector("svg.lucide-arrow-up")).not.toBeNull()
    unmount()
    mount({ isStreaming: true })
    expect(screen.getByRole("button", { name: "Stop" }).querySelector("svg.fill-current")).not.toBeNull()
  })

  it("a held run (no model credential) is not working: the box says the message will wait and the button stays Send", () => {
    const { unmount } = mount({ isStreaming: true, held: true })
    expect(box()).toHaveAttribute("placeholder", "Your message will wait until Scout can run")
    expect(screen.queryByRole("button", { name: "Stop" })).toBeNull()
    expect(screen.getByRole("button", { name: "Submit" }).querySelector("svg.lucide-arrow-up")).not.toBeNull()
    unmount()
    // With a kept message waiting, the button cancels that message, by name.
    mount({ isStreaming: true, held: true, heldMessageKept: true })
    const cancel = screen.getByRole("button", { name: "Cancel waiting message" })
    expect(cancel).toHaveAttribute("title", "Cancel waiting message")
    fireEvent.click(cancel)
    expect(stopGeneration).toHaveBeenCalledOnce()
  })

  it("+ lists only what works here: files always, panel entries in a trusted chat, the paste hint", () => {
    mount()
    const menu = openPlus()
    expect(within(menu).getByRole("menuitem", { name: /Add files or photos/ })).toHaveTextContent("⌘U")
    expect(within(menu).getByRole("menuitem", { name: "Add from Artifacts" })).toBeInTheDocument()
    expect(within(menu).getByRole("menuitem", { name: "Add from crew files" })).toBeInTheDocument()
    // A fine pointer has no camera entry; this browser has no Screen Capture API.
    expect(within(menu).queryByRole("menuitem", { name: "Take a photo" })).toBeNull()
    expect(within(menu).queryByRole("menuitem", { name: "Take a screenshot" })).toBeNull()
    expect(within(menu).getByRole("menuitem", { name: /Paste a link/ })).toBeInTheDocument()
    expect(within(menu).queryByRole("menuitem", { name: /New artifact/ })).toBeNull()
    expect(menu).toHaveTextContent(PLUS_MENU_HINT)
  })

  it("a restricted chat (no side panel) gets no Artifacts or crew files entries", () => {
    mount({ panelAvailable: false })
    const menu = openPlus()
    expect(within(menu).queryByRole("menuitem", { name: "Add from Artifacts" })).toBeNull()
    expect(within(menu).queryByRole("menuitem", { name: "Add from crew files" })).toBeNull()
    expect(within(menu).getByRole("menuitem", { name: /Add files or photos/ })).toBeInTheDocument()
  })

  it("Add from crew files opens the side panel on Files", () => {
    mount()
    fireEvent.click(within(openPlus()).getByRole("menuitem", { name: "Add from crew files" }))
    expect(useDrawerStore.getState()).toMatchObject({ open: true, activeTab: "files" })
  })

  it("New artifact… appears when the chat may start one and opens the kinds", () => {
    mount({ artifacts: true })
    fireEvent.click(within(openPlus()).getByRole("menuitem", { name: /New artifact/ }))
    expect(screen.getByRole("dialog", { name: "New artifact" })).toBeInTheDocument()
  })

  it("Paste a link validates the address, adds it to the message with a chip, and the chip's remove takes it out", async () => {
    mount()
    const message = box()
    const msg = () => message
    fireEvent.change(message, { target: { value: "Summarize this" } })
    fireEvent.click(within(openPlus()).getByRole("menuitem", { name: /Paste a link/ }))
    const form = await screen.findByTestId("v5-link-form")
    const field = within(form).getByLabelText("Paste a link", { selector: "input" })
    fireEvent.change(field, { target: { value: "javascript:alert(1)" } })
    fireEvent.click(within(form).getByRole("button", { name: "Add link" }))
    expect(within(form).getByRole("alert")).toHaveTextContent("Enter a web address")
    expect(msg().value).toBe("Summarize this")
    fireEvent.change(field, { target: { value: "example.com/report?q=1" } })
    fireEvent.click(within(form).getByRole("button", { name: "Add link" }))
    await waitFor(() => expect(msg().value).toBe("Summarize this\nhttps://example.com/report?q=1"))
    const chip = await screen.findByTestId("v5-link-chip")
    expect(chip).toHaveTextContent("example.com/report")
    fireEvent.click(within(chip).getByRole("button", { name: /Remove link/ }))
    await waitFor(() => expect(msg().value).toBe("Summarize this"))
    expect(screen.queryByTestId("v5-link-chip")).toBeNull()
  })

  it("Take a photo is offered on a touch device and opens the camera input", () => {
    const mm = window.matchMedia
    window.matchMedia = ((q: string) => ({ matches: q === "(pointer: coarse)", media: q, addEventListener: vi.fn(), removeEventListener: vi.fn(), addListener: vi.fn(), removeListener: vi.fn(), onchange: null, dispatchEvent: vi.fn() })) as typeof window.matchMedia
    try {
      mount()
      const camera = screen.getByTestId("v5-camera-input") as HTMLInputElement
      expect(camera).toHaveAttribute("capture", "environment")
      const click = vi.spyOn(camera, "click")
      fireEvent.click(within(openPlus()).getByRole("menuitem", { name: "Take a photo" }))
      expect(click).toHaveBeenCalled()
    } finally {
      window.matchMedia = mm
    }
  })

  it("uploads files handed over from the New chat page once, through the chat's upload path (N5a)", async () => {
    handOffFiles("agent-1", [sized("picked.txt", 10)])
    mount()
    await waitFor(() => expect(useComposerStore.getState().attachments[K]?.[0]?.status).toBe("ready"))
    expect(useComposerStore.getState().attachments[K]).toHaveLength(1)
    expect(takeHandedOffFiles("agent-1")).toEqual([])
  })

  it("Add files or photos and ⌘U open the file picker; a picked file takes the chat's upload path", async () => {
    mount()
    const input = screen.getByTestId("v5-file-input") as HTMLInputElement
    const click = vi.spyOn(input, "click")
    fireEvent.click(within(openPlus()).getByRole("menuitem", { name: /Add files or photos/ }))
    fireEvent.keyDown(box(), { key: "u", metaKey: true })
    expect(click).toHaveBeenCalledTimes(2)
    Object.defineProperty(input, "files", { value: [sized("a.txt", 10)], configurable: true })
    fireEvent.change(input)
    await waitFor(() => expect(useComposerStore.getState().attachments[K]?.[0]?.status).toBe("ready"))
    expect(ensureSession).toHaveBeenCalled()
    expect(String(vi.mocked(global.fetch).mock.calls[0][0])).toContain("/api/v1/agents/agent-1/chats/sess-1/attachments")
  })
})

describe("V5Composer screenshot (C4)", () => {
  it("is offered with the Screen Capture API; a refusal says how to paste instead", async () => {
    const getDisplayMedia = vi.fn(async () => { throw new DOMException("denied", "NotAllowedError") })
    Object.defineProperty(navigator, "mediaDevices", { value: { getDisplayMedia }, configurable: true })
    mount()
    fireEvent.click(within(openPlus()).getByRole("menuitem", { name: "Take a screenshot" }))
    await waitFor(() => expect(toasts.plain).toHaveBeenCalledWith(SCREEN_CAPTURE_REFUSED))
    expect(getDisplayMedia).toHaveBeenCalledWith({ video: true, audio: false })
  })
})

describe("V5Composer paste and drop (C3)", () => {
  it("a file dragged over the column shows the drop overlay; dropping it uploads once", async () => {
    mount()
    const column = document.getElementById("chat-conversation-column")!
    act(() => { column.dispatchEvent(dragEvent("dragenter", [])) })
    expect(screen.getByTestId("v5-drop-overlay")).toHaveTextContent("Drop to add to the chat")
    expect(screen.getByTestId("v5-drop-overlay")).toHaveTextContent("Scout gets them with your next message")
    const drop = dragEvent("drop", [sized("a.txt", 10)])
    act(() => { box().dispatchEvent(drop) })
    expect(drop.defaultPrevented).toBe(true)
    expect(screen.queryByTestId("v5-drop-overlay")).toBeNull()
    await waitFor(() => expect(useComposerStore.getState().attachments[K]).toHaveLength(1))
  })

  it("a dropped file over the limit is an inline chip with the reason, not a toast; the text stays", async () => {
    mount()
    fireEvent.change(box(), { target: { value: "Look at this" } })
    act(() => { box().dispatchEvent(dragEvent("drop", [sized("huge.mov", 30 * 1024 * 1024, "video/quicktime")])) })
    const chip = await screen.findByTestId("v5-attachment-failed")
    expect(chip).toHaveTextContent("huge.mov")
    expect(chip).toHaveTextContent("Larger than 25 MB")
    expect(toasts.error).not.toHaveBeenCalled()
    expect(box().value).toBe("Look at this")
    fireEvent.click(within(chip).getByRole("button", { name: "Remove huge.mov" }))
    expect(screen.queryByTestId("v5-attachment-failed")).toBeNull()
  })

  it("a pasted empty file is refused inline the same way", async () => {
    mount()
    fireEvent.paste(box(), { clipboardData: { files: [sized("blank.png", 0, "image/png")], items: [], getData: () => "" } })
    expect(await screen.findByTestId("v5-attachment-failed")).toHaveTextContent("The file is empty")
    expect(toasts.error).not.toHaveBeenCalled()
  })
})

describe("V5Composer keyboard, Stop and commands (C1, C8, C9)", () => {
  it("while a run is active the button is Stop and the placeholder says the agent works", () => {
    mount({ isStreaming: true })
    expect(box()).toHaveAttribute("placeholder", "Reply while Scout works…")
    fireEvent.click(screen.getByRole("button", { name: /stop/i }))
    expect(stopGeneration).toHaveBeenCalled()
  })

  it("Enter sends, Shift+Enter does not", async () => {
    mount()
    fireEvent.change(box(), { target: { value: "Hello" } })
    fireEvent.keyDown(box(), { key: "Enter", shiftKey: true })
    expect(sendMessage).not.toHaveBeenCalled()
    fireEvent.keyDown(box(), { key: "Enter" })
    await waitFor(() => expect(sendMessage).toHaveBeenCalled())
    expect((sendMessage.mock.calls[0] as unknown[])[0]).toBe("Hello")
  })

  it("/ typed into an empty box opens the chat commands and leaves the box empty", () => {
    mount()
    fireEvent.change(box(), { target: { value: "/" } })
    expect(onOpenCommands).toHaveBeenCalledTimes(1)
    expect(box().value).toBe("")
    fireEvent.change(box(), { target: { value: "see /tmp/x" } })
    expect(onOpenCommands).toHaveBeenCalledTimes(1)
  })

  it("a key typed before the palette takes focus does not leave a slash token in the box (any command)", () => {
    mount()
    const ta = box()
    // The "/" key itself opens the commands and never lands in the box.
    const slash = fireEvent.keyDown(ta, { key: "/" })
    expect(slash).toBe(false)
    expect(onOpenCommands).toHaveBeenCalledTimes(1)
    // A fast next key while the palette is still opening is kept out of the box.
    expect(fireEvent.keyDown(ta, { key: "r" })).toBe(false)
    // Live on dev3 the box still received "/r" (stale value under the fast key): it is cleared.
    fireEvent.change(ta, { target: { value: "/r" } })
    expect(ta.value).toBe("")
    // The palette picked a command and focus came back: the box is empty and typing works again.
    fireEvent.change(ta, { target: { value: "/re" } })
    fireEvent.focus(ta)
    expect(ta.value).toBe("")
    expect(fireEvent.keyDown(ta, { key: "h" })).toBe(true)
    fireEvent.change(ta, { target: { value: "/tmp is full" } })
    expect(ta.value).toBe("/tmp is full")
    expect(onOpenCommands).toHaveBeenCalledTimes(1)
  })

  it("when the palette does not take focus, typing in the box works again shortly", () => {
    vi.useFakeTimers()
    try {
      mount()
      const ta = box()
      ta.focus()
      fireEvent.keyDown(ta, { key: "/" })
      expect(fireEvent.keyDown(ta, { key: "r" })).toBe(false)
      act(() => { vi.advanceTimersByTime(700) })
      expect(fireEvent.keyDown(ta, { key: "r" })).toBe(true)
    } finally {
      vi.useRealTimers()
    }
  })

  it("/ in a box that already has text is just a character", () => {
    mount()
    const ta = box()
    fireEvent.change(ta, { target: { value: "see " } })
    expect(fireEvent.keyDown(ta, { key: "/" })).toBe(true)
    expect(onOpenCommands).not.toHaveBeenCalled()
  })
})

describe("V5Composer @mentions (C7)", () => {
  it("@ opens a listbox of the chat's people and agents; arrows and Enter pick one", () => {
    mount()
    const ta = box()
    fireEvent.input(ta, { target: { value: "@ja" } })
    const list = screen.getByRole("listbox", { name: "Mention suggestions" })
    expect(within(list).getAllByRole("option")).toHaveLength(1)
    expect(ta).toHaveAttribute("aria-autocomplete", "list")
    fireEvent.keyDown(ta, { key: "Enter" })
    expect(ta.value).toBe("@janan ")
    expect(sendMessage).not.toHaveBeenCalled()
  })
})

describe("V5Composer dictation (C5)", () => {
  // jsdom is not a secure context; a browser on https (or localhost) is. With no
  // Permissions or MediaDevices API here, recognition itself asks (see v5-dictation.test.ts).
  beforeEach(() => {
    Object.defineProperty(window, "isSecureContext", { value: true, configurable: true })
    Object.defineProperty(navigator, "permissions", { value: undefined, configurable: true })
    Object.defineProperty(navigator, "mediaDevices", { value: undefined, configurable: true })
  })
  it("is hidden where the browser has no speech recognition", () => {
    mount()
    expect(screen.queryByRole("button", { name: "Dictate" })).toBeNull()
  })

  it("listens on click, writes the transcript after the draft, and stops on Done", () => {
    const made: { onresult: ((e: unknown) => void) | null; start: ReturnType<typeof vi.fn>; stop: ReturnType<typeof vi.fn> }[] = []
    ;(window as unknown as { webkitSpeechRecognition: unknown }).webkitSpeechRecognition = class {
      lang = ""; interimResults = false; continuous = false
      onresult: ((e: unknown) => void) | null = null; onerror = null; onend = null
      start = vi.fn(); stop = vi.fn(); abort = vi.fn()
      constructor() { made.push(this) }
    }
    mount()
    fireEvent.change(box(), { target: { value: "Find" } })
    const mic = screen.getByRole("button", { name: "Dictate" })
    fireEvent.click(mic)
    expect(made).toHaveLength(1)
    expect(made[0].start).toHaveBeenCalled()
    expect(screen.getByRole("button", { name: "Stop dictation" })).toHaveAttribute("aria-pressed", "true")
    expect(screen.getByTestId("v5-listening")).toHaveTextContent("Listening")
    act(() => made[0].onresult?.({ results: [[{ transcript: "overdue loans" }]] }))
    expect(box().value).toBe("Find overdue loans")
    fireEvent.click(within(screen.getByTestId("v5-listening")).getByRole("button", { name: "Done" }))
    expect(made[0].stop).toHaveBeenCalled()
    expect(screen.queryByTestId("v5-listening")).toBeNull()
  })

  it("a refused microphone says so under the box", () => {
    let instance: { onerror: ((e: { error: string }) => void) | null } | null = null
    ;(window as unknown as { webkitSpeechRecognition: unknown }).webkitSpeechRecognition = class {
      lang = ""; interimResults = false; continuous = false
      onresult = null; onerror: ((e: { error: string }) => void) | null = null; onend = null
      start = vi.fn(); stop = vi.fn(); abort = vi.fn()
      constructor() { instance = this }
    }
    mount()
    fireEvent.click(screen.getByRole("button", { name: "Dictate" }))
    act(() => instance!.onerror?.({ error: "not-allowed" }))
    expect(screen.getByTestId("v5-dictation-error")).toHaveTextContent("Microphone not allowed here")
    expect(screen.getByRole("button", { name: "Dictate" })).toHaveAttribute("aria-pressed", "false")
  })
})

describe("V5Composer modes (C6)", () => {
  it("are off by default", () => {
    mount()
    expect(screen.queryByTestId("v5-mode-button")).toBeNull()
  })

  it("behind their flag: the menu lists the four modes; a mode shows as a removable tag", () => {
    vi.stubEnv("NEXT_PUBLIC_CHAT_V5_MODES", "true")
    mount()
    fireEvent.pointerDown(screen.getByTestId("v5-mode-button"), { button: 0, ctrlKey: false, pointerId: 1 })
    expect(screen.getByTestId("v5-mode-routine")).toHaveTextContent("Turn this into a scheduled routine")
    fireEvent.click(screen.getByTestId("v5-mode-skill"))
    expect(screen.getByTestId("v5-mode-chip")).toHaveTextContent("Teach a skill")
    fireEvent.click(screen.getByRole("button", { name: "Back to chat" }))
    expect(screen.queryByTestId("v5-mode-chip")).toBeNull()
  })
})
