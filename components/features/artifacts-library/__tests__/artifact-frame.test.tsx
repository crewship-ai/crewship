import { setPublicOrigin } from "@/lib/public-address"
import { act, cleanup, fireEvent, render, screen, within } from "@testing-library/react"
import { afterEach, describe, expect, it, vi } from "vitest"
import { History } from "lucide-react"
import {
  ArtifactAgentMode, ArtifactAgentNote, ArtifactDrawerSection, ArtifactFrame, ArtifactSlot, craftFrameStatus, NO_FRAME_CAPABILITIES, statusInfo,
  type CraftHostState, type FrameCapabilities, type FrameLayout,
} from "../frame"

vi.mock("@/lib/toast", () => ({ toast: { success: vi.fn(), error: vi.fn() } }))
vi.mock("@/lib/clipboard", () => ({ copyToClipboard: vi.fn() }))
import { toast } from "@/lib/toast"
import { copyToClipboard } from "@/lib/clipboard"

afterEach(cleanup)

const caps = (over: Partial<FrameCapabilities> = {}): FrameCapabilities => ({ ...NO_FRAME_CAPABILITIES, ...over })
const keepDraft = vi.fn()
const ask = { ask: { chatHref: (_agent?: string, key?: string) => `/chat?page=brief${key ? `&ask=${key}` : ""}`, keepDraft } }

function frame(props: { caps?: FrameCapabilities; layout?: FrameLayout; children?: React.ReactNode; onShare?: () => void } = {}) {
  return render(<ArtifactFrame name="Partner brief" kind={{ kind: "word" }} folder="Demo Lab" caps={props.caps ?? caps()} onHome={vi.fn()}
    href="/artifacts/page-1" onShare={props.onShare} layout={props.layout ?? "desktop"} info={<p>info body</p>}>
    {props.children ?? <p>body</p>}
  </ArtifactFrame>)
}

describe("ArtifactFrame", () => {
  it("renders one header row: folder crumb, name, status, one menu and one Share", () => {
    frame({ caps: caps({ status: { key: "saving" } }), onShare: vi.fn() })
    expect(screen.getByText("Demo Lab")).toBeTruthy()
    expect(screen.getByRole("button", { name: "Partner brief, artifact menu" })).toBeTruthy()
    expect(screen.getByRole("button", { name: "Status: Saving…" })).toBeTruthy()
    expect(screen.getByRole("button", { name: "Share" })).toBeTruthy()
    expect(screen.getByText("body")).toBeTruthy()
  })

  it("keeps the name, one menu and an icon Share on a phone; the menu has the rest", async () => {
    const onShare = vi.fn()
    frame({ caps: caps({ status: { key: "readonly" }, agent: ask }), layout: "phone", onShare })
    expect(screen.queryByText("Demo Lab")).toBeNull()
    expect(screen.getByRole("button", { name: "Status: Read-only" })).toBeTruthy()
    expect(screen.queryByRole("button", { name: "Agent" })).toBeNull()
    const share = screen.getByRole("button", { name: "Share" })
    expect(share).toHaveTextContent("")
    fireEvent.click(share)
    expect(onShare).toHaveBeenCalledOnce()
    const menu = screen.getByRole("button", { name: "Partner brief, artifact menu" })
    await act(async () => { menu.focus(); fireEvent.keyDown(menu, { key: "Enter" }) })
    fireEvent.click(await screen.findByRole("menuitem", { name: "Ask an agent" }))
    expect(screen.getByRole("complementary", { name: "Agent" })).toBeTruthy()
  })

  it.each([true, false])("says that the link was copied, or shows it to copy by hand (copied: %s)", async copied => {
    vi.mocked(copyToClipboard).mockResolvedValue(copied)
    vi.mocked(toast.success).mockClear()
    frame()
    const menu = screen.getByRole("button", { name: "Partner brief, artifact menu" })
    await act(async () => { menu.focus(); fireEvent.keyDown(menu, { key: "Enter" }) })
    await act(async () => { fireEvent.click(await screen.findByRole("menuitem", { name: "Copy link" })) })
    const link = new URL("/artifacts/page-1", window.location.origin).toString()
    expect(copyToClipboard).toHaveBeenCalledWith(link)
    if (copied) {
      expect(toast.success).toHaveBeenCalledWith("Link copied")
      expect(screen.queryByRole("textbox", { name: "Link to this artifact" })).toBeNull()
    } else {
      expect(toast.success).not.toHaveBeenCalled()
      expect(await screen.findByRole("textbox", { name: "Link to this artifact" })).toHaveValue(link)
    }
  })

  it("offers no Share to a person who may not share", () => {
    frame({ caps: caps({ status: { key: "readonly" } }) })
    expect(screen.queryByRole("button", { name: "Share" })).toBeNull()
  })

  it("hides an agent mode the backend does not support and disables one that needs edit access", () => {
    const { unmount } = frame({ caps: caps({ agent: ask }) })
    fireEvent.click(screen.getByRole("button", { name: "Agent" }))
    // Ask only: no mode control at all, and Ask opens the existing chat with the artifact as context.
    expect(screen.queryByRole("radiogroup", { name: "Agent mode" })).toBeNull()
    fireEvent.change(screen.getByRole("textbox", { name: "What should the agent do?" }), { target: { value: "What changed?" } })
    expect(screen.getByRole("link", { name: "Ask in chat" }).getAttribute("href")).toMatch(/^\/chat\?page=brief&ask=[0-9a-f-]{36}$/)
    // The question is kept when the link is followed, in this tab or a new one; the address never carries it.
    expect(keepDraft).not.toHaveBeenCalled()
    fireEvent.contextMenu(screen.getByRole("link", { name: "Ask in chat" }))
    fireEvent(screen.getByRole("link", { name: "Ask in chat" }), new MouseEvent("auxclick", { bubbles: true, button: 1 }))
    expect(keepDraft).toHaveBeenCalledTimes(2)
    keepDraft.mockClear()
    fireEvent.click(screen.getByRole("link", { name: "Ask in chat" }))
    expect(keepDraft).toHaveBeenCalledExactlyOnceWith(expect.stringMatching(/^[0-9a-f-]{36}$/), "What changed?")
    unmount()

    frame({ caps: caps({ canEdit: false, agent: { ...ask, edit: { path: "test", send: vi.fn() } } }) })
    fireEvent.click(screen.getByRole("button", { name: "Agent" }))
    const modes = screen.getByRole("radiogroup", { name: "Agent mode" })
    expect(within(modes).getAllByRole("radio").map(radio => radio.textContent)).toEqual(["Ask", "Edit"])
    expect(within(modes).getByRole("radio", { name: "Edit" })).toBeDisabled()
  })

  const advised = (advice: () => Promise<{ agents: { slug: string; name: string }[]; refusal: string | null }>) => ({
    ask: { chatHref: (agent?: string) => `/chat/${agent}?new=1&page=brief`, advice },
    permission: "The agent can read this artifact only as far as you can.",
  })

  it("asks an agent the server says can read the artifact", async () => {
    const advice = vi.fn().mockResolvedValue({ agents: [{ slug: "riley", name: "Riley" }, { slug: "morgan", name: "Morgan" }], refusal: null })
    frame({ caps: caps({ agent: advised(advice) }) })
    expect(advice).not.toHaveBeenCalled()
    fireEvent.click(screen.getByRole("button", { name: "Agent" }))
    expect(screen.getByRole("button", { name: "Checking access…" })).toBeDisabled()
    expect(screen.queryByText(/only as far as you can/)).toBeNull()
    expect((await screen.findByRole("link", { name: "Ask in chat" })).getAttribute("href")).toMatch(/^\/chat\/riley\?new=1&page=brief/)
    expect(screen.getByText(/only as far as you can/)).toBeTruthy()
    fireEvent.click(screen.getByRole("combobox", { name: "Agent to ask" }))
    fireEvent.click(await screen.findByRole("option", { name: /Morgan/ }))
    expect(screen.getByRole("link", { name: "Ask in chat" }).getAttribute("href")).toMatch(/^\/chat\/morgan\?new=1/)
  })

  it("says why no agent can read the artifact and promises nothing", async () => {
    frame({ caps: caps({ agent: advised(() => Promise.resolve({ agents: [], refusal: "Agent access is off here." })) }) })
    fireEvent.click(screen.getByRole("button", { name: "Agent" }))
    expect(await screen.findByText("Agent access is off here.")).toBeTruthy()
    expect(screen.queryByRole("link", { name: "Ask in chat" })).toBeNull()
    expect(screen.queryByText(/only as far as you can/)).toBeNull()
  })

  it("offers a retry when access could not be checked", async () => {
    const advice = vi.fn().mockRejectedValueOnce(new Error("down")).mockResolvedValue({ agents: [{ slug: "riley", name: "Riley" }], refusal: null })
    frame({ caps: caps({ agent: advised(advice) }) })
    fireEvent.click(screen.getByRole("button", { name: "Agent" }))
    fireEvent.click(await screen.findByRole("button", { name: "Try again" }))
    expect(await screen.findByRole("link", { name: "Ask in chat" })).toBeTruthy()
    expect(advice).toHaveBeenCalledTimes(2)
  })

  it.each([["word", "document"], ["docs", "document"], ["sheet", "sheet"], ["slides", "deck"], ["app", "app"], ["design", "design"]] as const)(
    "asks about a %s in plain English: this %s", (kind, noun) => {
      render(<ArtifactFrame name="Item" kind={{ kind }} caps={caps({ agent: ask })} onHome={vi.fn()} layout="desktop"><p>body</p></ArtifactFrame>)
      fireEvent.click(screen.getByRole("button", { name: "Agent" }))
      const prompt = screen.getByRole("textbox", { name: "What should the agent do?" })
      expect(prompt).toHaveAttribute("placeholder", `Ask about this ${noun}…`)
      expect(prompt.getAttribute("placeholder")).not.toMatch(/docs|word\b/)
    })

  it("hides the Agent tab when there is no agent path at all", () => {
    frame({ caps: caps({ agent: null }) })
    expect(screen.queryByRole("button", { name: "Agent" })).toBeNull()
  })

  it("shows a kind's agent form only while the body mounts it", () => {
    function Body({ admitted }: { admitted: boolean }) {
      return <>{admitted && <ArtifactAgentMode mode="edit"><button type="button">Start the craft task</button></ArtifactAgentMode>}</>
    }
    const view = (admitted: boolean) => <ArtifactFrame name="Brief" kind={{ kind: "word" }} caps={caps({ canEdit: true, agent: ask })} onHome={vi.fn()} layout="desktop"><Body admitted={admitted} /></ArtifactFrame>
    const { rerender } = render(view(true))
    fireEvent.click(screen.getByRole("button", { name: "Agent" }))
    fireEvent.click(within(screen.getByRole("radiogroup", { name: "Agent mode" })).getByRole("radio", { name: "Edit" }))
    expect(screen.getByRole("button", { name: "Start the craft task" })).toBeTruthy()
    rerender(view(false))
    expect(screen.queryByRole("radiogroup", { name: "Agent mode" })).toBeNull()
    expect(screen.queryByRole("button", { name: "Start the craft task" })).toBeNull()
  })

  it("shows a kind's note under the agent modes without adding a mode", () => {
    render(<ArtifactFrame name="Budget" kind={{ kind: "sheet" }} caps={caps({ canEdit: true, agent: ask })} onHome={vi.fn()} layout="desktop"><ArtifactAgentNote>Change it from a chat.</ArtifactAgentNote></ArtifactFrame>)
    fireEvent.click(screen.getByRole("button", { name: "Agent" }))
    expect(screen.getByText("Change it from a chat.")).toBeVisible()
    expect(screen.queryByRole("radiogroup", { name: "Agent mode" })).toBeNull()
    expect(screen.getByRole("link", { name: "Ask in chat" })).toBeTruthy()
  })

  it("adds a History tab, header button and menu entry only when the body mounts history", () => {
    const { rerender } = frame()
    expect(screen.queryByRole("button", { name: "History" })).toBeNull()
    rerender(<ArtifactFrame name="Partner brief" kind={{ kind: "word" }} caps={caps()} onHome={vi.fn()} layout="desktop">
      <ArtifactDrawerSection tab="history" label="History" icon={History}><p>v3 · Latest</p></ArtifactDrawerSection>
    </ArtifactFrame>)
    fireEvent.click(screen.getByRole("button", { name: "History" }))
    const drawer = screen.getByRole("complementary", { name: "History" })
    expect(within(drawer).getByText("v3 · Latest")).toBeTruthy()
    fireEvent.click(within(drawer).getByRole("button", { name: "Close panel" }))
    expect(screen.queryByRole("complementary", { name: "History" })).toBeNull()
  })

  it("places slots by purpose, and moves them for the phone", () => {
    const body = <>
      <ArtifactSlot name="view" label="View">v</ArtifactSlot>
      <ArtifactSlot name="tools" label="Tools">t</ArtifactSlot>
      <ArtifactSlot name="viewport" label="Zoom">z</ArtifactSlot>
      <ArtifactSlot name="panel" label="Layers">p</ArtifactSlot>
    </>
    const { unmount } = frame({ children: body })
    const layer = document.querySelector("[data-slot-layer]")!
    expect(layer.querySelector("[data-artifact-slot=view]")!.className).toContain("left-3 top-3")
    expect(layer.querySelector("[data-artifact-slot=tools]")!.className).toContain("left-1/2")
    expect(layer.querySelector("[data-artifact-slot=viewport]")!.className).toContain("right-3 bottom-3")
    unmount()
    frame({ children: body, layout: "phone" })
    const phone = document.querySelector("[data-slot-layer]")!
    expect(phone.querySelector("[data-slot-dock=top] [data-artifact-slot=view]")!.className).toContain("overflow-x-auto")
    expect(phone.querySelector("[data-artifact-slot=tools]")!.className).toContain("inset-x-2 bottom-2")
    expect(phone.querySelector("[data-artifact-slot=viewport]")!.className).toMatch(/(^| )hidden( |$)/)
    expect(phone.querySelector("[data-artifact-slot=panel]")!.className).toContain("bottom-0 h-[62%]")
  })

  it("keeps focus on what is being edited when a tool is pressed, so a phone's first tap is not lost (D01)", () => {
    frame({ layout: "phone", children: <>
      <textarea aria-label="Body" />
      <ArtifactSlot name="tools" label="Tools"><button type="button" onClick={vi.fn()}>Bold</button><input aria-label="Size" /></ArtifactSlot>
      <ArtifactSlot name="view" label="View"><button type="button">Mode</button></ArtifactSlot>
    </> })
    const tools = within(document.querySelector("[data-artifact-slot=tools]") as HTMLElement)
    // fireEvent returns false when the default (moving focus) was prevented.
    expect(fireEvent.mouseDown(tools.getByRole("button", { name: "Bold" }))).toBe(false)
    expect(fireEvent.mouseDown(tools.getByLabelText("Size"))).toBe(true)
    expect(fireEvent.mouseDown(screen.getByRole("button", { name: "Mode" }))).toBe(true)
  })

  it("docks output beside view at the top of a phone, so it never floats over the content", () => {
    frame({ layout: "phone", children: <>
      <ArtifactSlot name="output" label="Output">o</ArtifactSlot>
      <ArtifactSlot name="view" label="View">v</ArtifactSlot>
    </> })
    const dock = document.querySelector("[data-slot-layer] [data-slot-dock=top]")!
    expect(dock).toBeTruthy()
    const view = dock.querySelector("[data-artifact-slot=view]")!
    const output = dock.querySelector("[data-artifact-slot=output]")!
    // One row, view first: the output sits top right whatever order the body mounts them in.
    expect(view.compareDocumentPosition(output) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
    expect(output.className).not.toMatch(/(^| )bottom-/)
    expect(output.className).not.toMatch(/(^| )absolute( |$)/)
    expect(view.className).toContain("min-w-0 flex-1")
  })

  it.each([
    ["signedout", "Sign in to open this artifact"],
    ["denied", "You don’t have access"],
    ["missing", "This artifact doesn’t exist"],
  ] as const)("shows the %s gate instead of the content", (access, heading) => {
    frame({ caps: caps({ access, status: { key: "live" }, agent: ask }) })
    expect(screen.getByRole("heading", { name: heading })).toBeTruthy()
    expect(screen.queryByText("body")).toBeNull()
    expect(screen.queryByRole("button", { name: /^Status/ })).toBeNull()
    expect(screen.queryByRole("button", { name: "Agent" })).toBeNull()
  })

  it("keeps a disabled menu action visible with its reason", async () => {
    frame({ caps: caps({ actions: [{ id: "move", label: "Move to folder…", disabledReason: "Only the owner can move it" }] }) })
    await act(async () => {
      fireEvent.pointerDown(screen.getByRole("button", { name: "Partner brief, artifact menu" }), { button: 0, ctrlKey: false })
    })
    const item = (await screen.findByText("Move to folder…")).closest("[role=menuitem]")!
    expect(item.getAttribute("aria-disabled")).toBe("true")
    expect(within(item as HTMLElement).getByText("Only the owner can move it")).toBeTruthy()
  })
})

describe("craftFrameStatus", () => {
  const base: CraftHostState = { ready: true, dirty: false, canEdit: true, editing: true, holder: null, holderIsMe: true, openProposals: 0, recoveredDrafts: 0 }
  it.each<[string, Partial<CraftHostState>, string | null]>([
    ["nothing before the editor opens", { ready: false }, null],
    ["offline with only an older copy in this browser", { ready: true, dirty: true, offlineText: "Offline · a copy is in this browser. Recent changes may be missing." }, "offline"],
    ["offline before a kept draft, also once the session ended", { ready: false, recoveredDrafts: 1, offlineText: "Offline · your changes are kept in this browser" }, "offline"],
    ["typing paused by a lost connection, with work kept", { ready: false, dirty: true, offlineText: "Offline. Typing is paused. Your earlier changes are kept in this browser." }, "offline"],
    ["the way back after it", { ready: false, dirty: true, offlineText: "Reconnecting…" }, "refreshing"],
    ["editing being taken again", { ready: false, editing: false, resuming: true }, "refreshing"],
    ["Saving… while the save is in flight", { phase: "saving", dirty: true }, "saving"],
    ["never Saved before the server acknowledged a version", { phase: "saved", savedVersion: undefined, dirty: true }, "unconfirmed"],
    ["Saved once acknowledged", { phase: "saved", savedVersion: "4" }, "saved"],
    ["held by another person", { editing: false, holderIsMe: false, holder: { kind: "human", name: "Jana" } }, "held"],
    ["an agent at work", { editing: false, holderIsMe: false, holder: { kind: "agent", name: "Scout" } }, "agent"],
    ["the save in flight before a proposal", { openProposals: 1, phase: "saving" }, "saving"],
    ["a save without an answer before a proposal", { openProposals: 1, dirty: true, phase: "uncertain" }, "unconfirmed"],
    ["a proposal before a recovered draft", { openProposals: 1, recoveredDrafts: 1 }, "proposal"],
    ["a proposal when only the browser's copy is left to remove", { openProposals: 1, dirty: true, phase: "draft", unretired: true }, "proposal"],
    ["a proposal for who does not edit", { openProposals: 1, dirty: true, editing: false }, "proposal"],
    ["the lost connection before a proposal", { openProposals: 1, dirty: true, offlineText: "Offline · not saved yet" }, "offline"],
    ["a recovered draft", { recoveredDrafts: 1 }, "draft"],
    ["unsaved work before a recovered draft", { recoveredDrafts: 1, dirty: true, phase: "draft" }, "unconfirmed"],
    ["its save before a recovered draft", { recoveredDrafts: 1, dirty: true, phase: "saving" }, "saving"],
    ["a recovered draft again once that is saved", { recoveredDrafts: 1, phase: "saved", savedVersion: "4" }, "draft"],
    ["a recovered draft when only the browser's copy is left to remove", { recoveredDrafts: 1, dirty: true, phase: "draft", unretired: true }, "draft"],
    ["Saved when only the browser's copy is left to remove", { dirty: true, phase: "draft", unretired: true }, "saved"],
    ["the lost connection before that", { recoveredDrafts: 1, dirty: true, phase: "draft", unretired: true, offlineText: "Offline · your changes are kept in this browser" }, "offline"],
    ["a save without an answer before a recovered draft", { recoveredDrafts: 1, dirty: true, phase: "uncertain" }, "unconfirmed"],
    ["a recovered draft for who does not edit", { recoveredDrafts: 1, dirty: true, editing: false }, "draft"],
    ["read-only", { editing: false, canEdit: false }, "readonly"],
    ["free to take", { editing: false }, "free"],
    ["a Sheet being calculated", { editing: false, canEdit: false, calculation: { state: "calculating" } }, "refreshing"],
    ["a Sheet that could not be calculated", { editing: false, canEdit: false, calculation: { state: "blocked" } }, "stale"],
    ["Saved in a Sheet edited anyway", { phase: "saved", savedVersion: "4", calculation: { state: "confirmed" } }, "saved"],
  ])("%s", (_name, over, key) => {
    expect(craftFrameStatus({ ...base, ...over })?.key ?? null).toBe(key)
  })
  it("keeps a small mark on a Sheet edited anyway", () => {
    expect(craftFrameStatus({ ...base, phase: "saved", savedVersion: "4", calculation: { state: "confirmed", message: "Why" } })).toMatchObject({ label: "Saved · v4 · check totals", detail: "Why", warn: true })
  })
  it("calls work typed beside a recovered draft unsaved", () => {
    expect(craftFrameStatus({ ...base, recoveredDrafts: 1, dirty: true })?.label).toBe("Unsaved changes")
    // Before the connection, which is closed as well then.
    expect(craftFrameStatus({ ...base, ready: false, offlineText: "Not connected", accessRemoved: true })).toMatchObject({ key: "error", label: "Access removed" })
  })
  it("follows the person's work while a proposal arrives, and shows the proposal once the work is saved", () => {
    const chip = (over: Partial<CraftHostState>) => { const status = craftFrameStatus({ ...base, ...over })!; return statusInfo(status).label }
    expect(chip({ dirty: true, phase: "draft" })).toBe("Not confirmed yet")
    expect(chip({ dirty: true, phase: "draft", openProposals: 1 })).toBe("Unsaved changes")
    expect(chip({ dirty: true, phase: "saving", openProposals: 1 })).toBe("Saving…")
    expect(chip({ phase: "saved", savedVersion: "4", openProposals: 1 })).toBe("Proposal waiting")
  })
  it("claims no copy on this device for unsaved work: the browser may have refused one", () => {
    expect(statusInfo({ key: "unconfirmed" }).detail).not.toMatch(/device|browser/)
  })
  it("names who holds the lock", () => {
    expect(craftFrameStatus({ ...base, editing: false, holderIsMe: false, holder: { kind: "human", name: "Jana" } })?.label).toBe("Jana is editing")
  })
})

it("copies the link with the server's public address", async () => {
  vi.mocked(copyToClipboard).mockClear().mockResolvedValue(true)
  setPublicOrigin("https://crew.example.com")
  try {
    frame()
    const menu = screen.getByRole("button", { name: "Partner brief, artifact menu" })
    await act(async () => { menu.focus(); fireEvent.keyDown(menu, { key: "Enter" }) })
    await act(async () => { fireEvent.click(await screen.findByRole("menuitem", { name: "Copy link" })) })
    expect(copyToClipboard).toHaveBeenCalledWith("https://crew.example.com/artifacts/page-1")
  } finally { setPublicOrigin("") }
})
