import { act, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { beforeEach, describe, expect, it, vi } from "vitest"
import { apiFetch } from "@/lib/api-fetch"
import { clearStaleCache } from "@/lib/stale-cache"
import { useAgentReach } from "@/hooks/use-agent-reach"
import { AgentChannelsCard } from "../agent-channels-card"

vi.mock("@/lib/api-fetch", () => ({ apiFetch: vi.fn() }))
vi.mock("@/lib/toast", () => ({ toast: { success: vi.fn(), error: vi.fn() } }))
vi.mock("@/hooks/use-abilities", () => ({ useAbilities: () => ({ abilities: { can: () => true } }) }))
const slack = { id: "slack", type: "shoutrrr", provider: "slack", enabled: true, events: [], workspace_id: "ws" }
const email = { id: "mail", type: "email", enabled: true, events: [], workspace_id: "ws" }
vi.mock("@/hooks/use-notification-channels", () => ({
  useNotificationChannels: () => ({ channels: [slack, email], loading: false }),
}))

const reply = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status })
// What the server holds, and what it answers when asked.
let granted: { id: string; type: string; enabled: boolean }[]
let read: () => Response | Promise<Response>
beforeEach(() => {
  clearStaleCache()
  granted = [slack]
  read = () => reply({ channels: granted })
  vi.mocked(apiFetch).mockReset().mockImplementation(async (url, init) => {
    if (init?.method) return reply({})
    return String(url).includes("/bind?") ? reply({ bindings: [] }) : read()
  })
})

// The agent's overview stays mounted behind the card, with its own reader.
function Overview() {
  const { channels } = useAgentReach("ws", "agent")
  return <output>{channels.map((c) => c.id).join(",")}</output>
}
async function open() {
  render(<><Overview /><AgentChannelsCard agentId="agent" agentName="Casey" workspaceId="ws" /></>)
  await waitFor(() => expect(screen.getByRole("status")).toHaveTextContent("slack"))
  fireEvent.click(screen.getByRole("button", { name: "Manage access" }))
}
const names = () => screen.queryAllByRole("switch").map((s) => s.getAttribute("aria-label"))

describe("an agent's channels after a confirmed change", () => {
  it("shows the change before the check answers", async () => {
    await open()
    read = () => new Promise<Response>(() => {})
    fireEvent.click(screen.getByRole("switch", { name: /Revoke Casey access to this slack/ }))
    await waitFor(() => expect(names()[0]).toMatch(/^Grant/))
    expect(screen.getByRole("switch", { name: /slack/ })).not.toBeDisabled()
    expect(screen.getByRole("status")).toBeEmptyDOMElement()
  })

  it("revoke, then a failed check: revoked, with an error and a Retry that works", async () => {
    await open()
    read = () => reply({}, 500)
    fireEvent.click(screen.getByRole("switch", { name: /Revoke Casey access to this slack/ }))
    expect(await screen.findByRole("alert")).toHaveTextContent("The channels could not be loaded.")
    expect(names()).toEqual([expect.stringMatching(/^Grant/), expect.stringMatching(/^Grant/)])
    expect(screen.getByRole("status")).toBeEmptyDOMElement()
    granted = [email]
    read = () => reply({ channels: granted })
    fireEvent.click(screen.getByRole("button", { name: "Retry" }))
    await waitFor(() => expect(names()[1]).toMatch(/^Revoke/))
    expect(screen.queryByRole("alert")).not.toBeInTheDocument()
    expect(screen.getByRole("status")).toHaveTextContent("mail")
  })

  it("revoke, then a refused check: nothing is claimed about any channel", async () => {
    granted = [slack, email]
    await open()
    read = () => reply({}, 403)
    fireEvent.click(screen.getByRole("switch", { name: /Revoke Casey access to this slack/ }))
    expect(await screen.findByRole("alert")).toHaveTextContent("The channels could not be loaded.")
    expect(names()).toEqual([])
    expect(screen.getByRole("status")).toBeEmptyDOMElement()
    fireEvent.click(screen.getByRole("button", { name: "Done" }))
    expect(screen.queryByText(/cannot send a notification/)).not.toBeInTheDocument()
  })

  it("grant, then a failed check: granted, with an error", async () => {
    await open()
    read = () => reply({}, 500)
    fireEvent.click(screen.getByRole("switch", { name: /Grant Casey access to this email/ }))
    expect(await screen.findByRole("alert")).toBeInTheDocument()
    expect(names()).toEqual([expect.stringMatching(/^Revoke/), expect.stringMatching(/^Revoke/)])
    expect(screen.getByRole("status")).toHaveTextContent("slack,mail")
  })

  it("a read from before the change does not bring the old state back", async () => {
    await open()
    let late!: (r: Response) => void
    read = () => new Promise<Response>((resolve) => { late = resolve })
    fireEvent.click(screen.getByRole("switch", { name: /Revoke Casey access to this slack/ }))
    await waitFor(() => expect(names()[0]).toMatch(/^Grant/))
    const stale = late
    read = () => reply({ channels: [email] })
    fireEvent.click(screen.getByRole("switch", { name: /Grant Casey access to this email/ }))
    await waitFor(() => expect(names()[1]).toMatch(/^Revoke/))
    await act(async () => { stale(reply({ channels: [slack] })) })
    expect(names()).toEqual([expect.stringMatching(/^Grant/), expect.stringMatching(/^Revoke/)])
  })
})
