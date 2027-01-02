import { beforeEach, expect, it, vi } from "vitest"
import { act, fireEvent, render, screen } from "@testing-library/react"

const live = vi.hoisted(() => new Map<string, () => void>())
vi.mock("@/lib/api-fetch", async (importOriginal) => ({ ...(await importOriginal<typeof import("@/lib/api-fetch")>()), apiFetch: vi.fn() }))
vi.mock("@/hooks/use-realtime", async (importOriginal) => ({ ...(await importOriginal<typeof import("@/hooks/use-realtime")>()), useRealtimeEventSafe: (type: string, handler: () => void) => { live.set(type, handler) } }))

import { apiFetch } from "@/lib/api-fetch"
import { V5NewChatPage, type V5NewChatAgent } from "../new-chat/v5-new-chat-page"

const atlas = { id: "a-atlas", name: "Atlas", slug: "atlas", status: "IDLE" } as V5NewChatAgent
const page = () => <V5NewChatPage workspaceId="ws1" agents={[atlas]} people={[]} userName="Fixture" currentUserId="u1" onStarted={vi.fn()} onOpenRoom={vi.fn()} />
const box = () => screen.getByRole("textbox", { name: "Message" })
const type = (value: string) => fireEvent.change(box(), { target: { value } })
const fail = async () => { type("Plan the offsite"); fireEvent.click(screen.getByRole("button", { name: "Send" })); return screen.findByRole("alert") }
const reconnected = () => act(() => live.get("realtime.reconnected")?.())
const lost = () => Promise.reject(new TypeError("Failed to fetch"))
const refused = async () => new Response(JSON.stringify({ error: "Too many messages." }), { status: 429 })

beforeEach(() => {
  sessionStorage.clear()
  vi.mocked(apiFetch).mockReset()
  globalThis.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} } as unknown as typeof ResizeObserver
})

it("stops saying the server can't be reached once it is, and keeps the text", async () => {
  vi.mocked(apiFetch).mockImplementationOnce(lost)
  render(page())
  expect(await fail()).toHaveTextContent("Couldn't reach the server.")
  reconnected()
  expect(screen.queryByRole("alert")).toBeNull()
  expect(box()).toHaveValue("Plan the offsite")
})

it("keeps what the server refused through a reconnect, until the text changes", async () => {
  vi.mocked(apiFetch).mockImplementationOnce(refused)
  render(page())
  await fail()
  reconnected()
  expect(screen.getByRole("alert")).toBeInTheDocument()
  type("Plan the offsite in May")
  expect(screen.queryByRole("alert")).toBeNull()
})

it("keeps the note about files to attach again while the text changes", () => {
  const first = render(page())
  type("See the numbers")
  fireEvent.change(screen.getByTestId("file-input"), { target: { files: [new File(["a"], "q3.csv")] } })
  first.unmount()
  render(page())
  type("See the numbers, please")
  expect(screen.getByRole("alert")).toHaveTextContent("Attach again: q3.csv.")
})

it("says before sending that an agent without a crew can't read the file", () => {
  render(<V5NewChatPage workspaceId="ws1" agents={[{ ...atlas, crew_id: null }]} people={[]} userName="Fixture" currentUserId="u1" onStarted={vi.fn()} onOpenRoom={vi.fn()} />)
  type("See the numbers")
  expect(screen.queryByText(/isn't in a crew/)).toBeNull()
  fireEvent.change(screen.getByTestId("file-input"), { target: { files: [new File(["a"], "q3.csv")] } })
  expect(screen.getByText(/isn't in a crew, so it can't run or read files/)).toBeInTheDocument()
})

it("keeps the text and the file, and sends nothing, when a sign-in page answers the upload", async () => {
  const messages: unknown[] = []
  vi.mocked(apiFetch).mockImplementation(async (_url, init) => {
    const body = (init as RequestInit | undefined)?.body
    if (body instanceof FormData) return new Response("<html>Sign in</html>", { status: 200 })
    if (body) messages.push(body)
    return new Response(JSON.stringify({ chat_id: "c1", message_id: "m1", state: "sent", attachments: [] }), { status: 201 })
  })
  render(page())
  fireEvent.change(screen.getByTestId("file-input"), { target: { files: [new File(["a"], "q3.csv")] } })
  expect(await fail()).toHaveTextContent("q3.csv is not attached (the answer didn't come from Crewship; sign in again or check your proxy)")
  expect(messages).toEqual([])
  expect(box()).toHaveValue("Plan the offsite")
  expect(screen.getByRole("button", { name: "Remove q3.csv" })).toBeInTheDocument()
})
