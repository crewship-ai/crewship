import { act, fireEvent, render, screen, within } from "@testing-library/react"
import { AlertTriangle, KeyRound } from "lucide-react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { V5StateBlock } from "@/components/features/chat/v5/states/v5-state-block"
import { V5ChatSurface } from "@/components/features/chat/v5/v5-chat-surface"
import { AppBanner } from "../app-banner"
import { useFirstAnswer } from "../short-room-notices"

let low = true
let phone = false
beforeEach(() => {
  low = true
  phone = false
  vi.stubGlobal("matchMedia", (query: string) => ({ matches: query.includes("max-height") ? low : phone }))
  vi.stubGlobal("requestAnimationFrame", (run: () => void) => { run(); return 0 })
})
afterEach(() => { vi.restoreAllMocks(); delete document.documentElement.dataset.typing; vi.unstubAllGlobals() })

const Banner = () => <AppBanner leads tone="warn" icon={AlertTriangle} data-testid="banner" action={<a href="#fix">How to fix</a>} onDismiss={() => {}}><b>Docker is not running.</b> Agents can’t start.</AppBanner>
const Audit = () => <AppBanner tone="warn" icon={AlertTriangle} data-testid="audit" action={<a href="#audit">Open settings</a>}><b>The audit record needs a new segment.</b></AppBanner>
const Block = ({ kept = false }: { kept?: boolean }) => <V5StateBlock sharesLine icon={KeyRound} testId="block" title="Jordan can’t run yet" actions={<a href="#add">Add credential</a>}><span>No model credential.</span>{kept && <span>Your message is kept.</span>}</V5StateBlock>
function Page({ banner = true, audit = false, block = true, kept = false, chat = true, chatKey = "a", loaded = true }: { banner?: boolean; audit?: boolean; block?: boolean; kept?: boolean; chat?: boolean; chatKey?: string; loaded?: boolean }) {
  return <>
    {banner && <Banner />}
    {audit && <Audit />}
    {chat && <V5ChatSurface chatKey={chatKey} loaded={loaded} header={null} thread={<p data-turn-id="t">Newest reply</p>} composer={<>{block && <Block kept={kept} />}<textarea aria-label="Message" data-chat-composer-input="" /></>} />}
  </>
}
/** The column is 300 px: a message box of 100 px, the rest for the thread. */
const turnIs = (height: () => number) => {
  vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockReturnValue(300)
  vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (this: HTMLElement) {
    return this.dataset.slot === "chat-transcript" ? new DOMRect(0, 0, 300, 200)
      : this.dataset.turnId ? new DOMRect(0, 0, 300, height()) : new DOMRect(0, 0, 300, 300)
  })
}
const NAMES_BLOCK = "2 notices: Jordan can’t run yet"
const settle = () => act(async () => { await new Promise((done) => setTimeout(done, 5)) })

it("with little room both notices share one line, and its button opens and closes everything", () => {
  render(<Page />)
  const banner = screen.getByTestId("banner")
  expect(banner).toHaveTextContent("Docker is not running.")
  expect(screen.queryByRole("link", { name: "How to fix" })).toBeNull()
  expect(screen.queryByTestId("block")).toBeNull()
  const more = screen.getByRole("button", { name: NAMES_BLOCK })
  expect(more).toHaveAttribute("aria-expanded", "false")
  more.focus()
  fireEvent.click(more)
  // The same button stays, so the keyboard's focus does too.
  expect(more).toHaveFocus()
  expect(more).toHaveAttribute("aria-expanded", "true")
  expect(screen.getByRole("link", { name: "How to fix" })).toBeInTheDocument()
  expect(screen.getByRole("button", { name: "Dismiss" })).toBeInTheDocument()
  expect(within(screen.getByTestId("block")).getByRole("link", { name: "Add credential" })).toBeInTheDocument()
  fireEvent.click(more)
  expect(screen.queryByTestId("block")).toBeNull()
})

it("writing a message closes them again", () => {
  render(<Page />)
  fireEvent.click(screen.getByRole("button", { name: NAMES_BLOCK }))
  fireEvent.input(screen.getByLabelText("Message"), { target: { value: "a" } })
  expect(screen.getByRole("button", { name: NAMES_BLOCK })).toHaveAttribute("aria-expanded", "false")
  expect(screen.queryByTestId("block")).toBeNull()
})

it("a notice alone gets smaller only when the newest reply does not fit beside it", () => {
  let height = 192
  turnIs(() => height)
  const { rerender } = render(<Page banner={false} />)
  const block = screen.getByTestId("block")
  expect(within(block).getByRole("link", { name: "Add credential" })).toBeInTheDocument()
  expect(screen.queryByRole("button", { name: "Details" })).toBeNull()
  height = 193
  rerender(<Page banner={false} chatKey="b" />)
  expect(block).toHaveTextContent("Jordan can’t run yet")
  expect(within(block).queryByRole("link", { name: "Add credential" })).toBeNull()
  fireEvent.click(screen.getByRole("button", { name: "Details" }))
  expect(within(block).getByRole("link", { name: "Add credential" })).toBeInTheDocument()
  // The app's banner alone does the same.
  rerender(<Page block={false} chatKey="c" />)
  expect(screen.getByRole("button", { name: "Details" })).toBeInTheDocument()
  height = 40
  rerender(<Page block={false} chatKey="d" />)
  expect(screen.getByRole("link", { name: "How to fix" })).toBeInTheDocument()
})

it("a notice alone gets smaller when the newest reply grows, and stays so", async () => {
  let height = 40
  turnIs(() => height)
  const grown: (() => void)[] = []
  vi.stubGlobal("ResizeObserver", class { constructor(run: () => void) { grown.push(run) } observe() {} unobserve() {} disconnect() {} })
  render(<Page banner={false} />)
  expect(screen.getByRole("link", { name: "Add credential" })).toBeInTheDocument()
  height = 400
  act(() => grown.forEach((run) => run()))
  expect(screen.getByRole("button", { name: "Details" })).toBeInTheDocument()
  height = 40
  act(() => grown.forEach((run) => run()))
  expect(screen.getByRole("button", { name: "Details" })).toBeInTheDocument()
})

it("when one of two notices goes away, the other opens up if the newest reply fits", () => {
  turnIs(() => 40)
  const { rerender } = render(<Page />)
  expect(screen.queryByTestId("block")).toBeNull()
  rerender(<Page banner={false} />)
  expect(within(screen.getByTestId("block")).getByRole("link", { name: "Add credential" })).toBeInTheDocument()
})

it("what keeps the agent from answering speaks before a banner that stops nothing", () => {
  render(<Page banner={false} audit />)
  expect(screen.getByTestId("block")).toHaveTextContent("Jordan can’t run yet")
  expect(screen.queryByTestId("audit")).toBeNull()
  fireEvent.click(screen.getByRole("button", { name: "2 notices: The audit record needs a new segment." }))
  expect(screen.getByRole("link", { name: "Open settings" })).toBeInTheDocument()
})

it("a notice that arrives opens the line; writing closes it and its name stays on the button", () => {
  const { rerender } = render(<Page block={false} />)
  rerender(<Page />)
  expect(within(screen.getByTestId("block")).getByRole("link", { name: "Add credential" })).toBeInTheDocument()
  const write = () => fireEvent.input(screen.getByLabelText("Message"), { target: { value: `${Math.random()}` } })
  write()
  expect(screen.queryByTestId("block")).toBeNull()
  expect(screen.getByRole("button", { name: NAMES_BLOCK })).toHaveAttribute("aria-expanded", "false")
  // The message was kept, not sent: that is news too.
  rerender(<Page kept />)
  expect(screen.getByText("Your message is kept.")).toBeInTheDocument()
  rerender(<Page kept banner={false} audit />)
  write()
  expect(screen.getByTestId("block")).toHaveTextContent("Your message is kept.")
})

it("what the chat loads with starts closed, with its name on the button; only what comes later opens the line", () => {
  const { rerender } = render(<Page banner={false} block={false} loaded={false} />)
  rerender(<Page block={false} loaded={false} />)
  // The answer that ends the loading brings the block, and a message kept before.
  rerender(<Page kept />)
  expect(screen.getByRole("button", { name: NAMES_BLOCK })).toHaveAttribute("aria-expanded", "false")
  expect(screen.getByTestId("banner")).toHaveTextContent("Docker is not running.")
  expect(screen.queryByTestId("block")).toBeNull()
  rerender(<Page block={false} />)
  rerender(<Page />)
  expect(screen.getByRole("button", { name: NAMES_BLOCK })).toHaveAttribute("aria-expanded", "true")
})

it("a banner's first answer is no news, also after the chat has loaded; a later one is", () => {
  function Source({ answered, down }: { answered: boolean; down: boolean }) {
    const first = useFirstAnswer(answered, down)
    return <>{down && <AppBanner leads first={first} tone="warn" icon={AlertTriangle}>Docker is not running.</AppBanner>}<Page banner={false} /></>
  }
  const { rerender } = render(<Source answered={false} down={false} />)
  rerender(<Source answered down />)
  expect(screen.getByRole("button", { name: NAMES_BLOCK })).toHaveAttribute("aria-expanded", "false")
  rerender(<Source answered down={false} />)
  rerender(<Source answered down />)
  expect(screen.getByRole("button", { name: NAMES_BLOCK })).toHaveAttribute("aria-expanded", "true")
})

it("the button is outside the live region", () => {
  render(<Page />)
  expect(screen.getByRole("button", { name: NAMES_BLOCK }).closest("[role=status]")).toBeNull()
})

it("the focus stays with the notices when they change or the window turns", async () => {
  const { rerender } = render(<Page />)
  act(() => screen.getByRole("button", { name: NAMES_BLOCK }).focus())
  rerender(<Page banner={false} audit />)
  expect(screen.getByRole("button", { name: /^2 notices: The audit/ })).toHaveFocus()
  low = false
  // Any change of the page reads the room again; a real window says so itself.
  await act(async () => { document.documentElement.dataset.typing = "" })
  expect(screen.queryByRole("button", { name: /notices/ })).toBeNull()
  expect(document.activeElement).not.toBe(document.body)
  expect(document.activeElement?.closest("[data-room-notice]")).not.toBeNull()
})

it.each([
  { where: "with enough room", room: false, chat: true },
  { where: "on a page without a chat", room: true, chat: false },
])("$where nothing changes", ({ room, chat }) => {
  low = room
  render(<Page chat={chat} />)
  expect(screen.getByRole("link", { name: "How to fix" })).toBeInTheDocument()
  expect(screen.getByRole("button", { name: "Dismiss" })).toBeInTheDocument()
  expect(screen.queryByRole("button", { name: /notices|Details/ })).toBeNull()
  if (chat) expect(screen.getByRole("link", { name: "Add credential" })).toBeInTheDocument()
})

it("on a phone they share the line while a message is written, and the line stays while its button has focus", async () => {
  low = false
  phone = true
  render(<Page />)
  expect(screen.getByRole("link", { name: "How to fix" })).toBeInTheDocument()
  await act(async () => { document.documentElement.dataset.typing = "" })
  const more = screen.getByRole("button", { name: NAMES_BLOCK })
  // Tab from the message box: the phone layout stops being in typing mode.
  more.focus()
  await act(async () => { delete document.documentElement.dataset.typing })
  await settle()
  expect(more).toBeInTheDocument()
  expect(more).toHaveFocus()
  fireEvent.click(more)
  expect(screen.getByRole("link", { name: "Add credential" })).toBeInTheDocument()
  // Focus gone from the line and no keyboard: the usual notices, no button.
  more.blur()
  await settle()
  expect(screen.queryByRole("button", { name: NAMES_BLOCK })).toBeNull()
  expect(screen.getByRole("link", { name: "How to fix" })).toBeInTheDocument()
  // Writing again starts closed.
  await act(async () => { document.documentElement.dataset.typing = "" })
  expect(screen.getByRole("button", { name: NAMES_BLOCK })).toHaveAttribute("aria-expanded", "false")
})
