import { beforeEach, describe, expect, it, vi } from "vitest"
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react"

vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "ws-test", loading: false }) }))
vi.mock("@/hooks/use-auth", async (orig) => ({
  ...(await orig<typeof import("@/hooks/use-auth")>()),
  useSessionSafe: () => ({ data: { user: { id: "user-test", name: "t", email: "" } }, status: "authenticated" }),
}))

import { AttachmentButton, AttachmentZone } from "../attachment-zone"
import * as audience from "../attachment-audience"
import { useComposerStore } from "@/stores/composer-store"

const { AttachmentAudienceContext, useAttachmentAudience } = audience
const K = "user-test::ws-test::sess-1"
const list = () => useComposerStore.getState().attachments[K] ?? []
const crew = { crewId: "c1", crewName: "Finance" }

const html = (status: number) => new Response("<html>Sign in</html>", { status, headers: { "Content-Type": "text/html" } })
const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status })
const stored = () => json(201, { path: "attachments/sess-1/a.csv", agent_path: "" })

let shares: unknown[] = []
let crews: unknown[] = []
function answer(...answers: Array<() => Response | Promise<Response>>) {
  let n = 0
  global.fetch = vi.fn((url: unknown, init?: RequestInit) => {
    if (String(url).includes("/token/refresh")) return Promise.resolve(json(200, {}))
    shares.push((init?.body as FormData).get("share"))
    crews.push((init?.body as FormData).get("share_crew_id"))
    return Promise.resolve(answers[Math.min(n++, answers.length - 1)]())
  }) as unknown as typeof fetch
}

const tree = (value: audience.AgentCrew | null) => (
  <AttachmentAudienceContext.Provider value={value}>
    <AttachmentZone agentId="agent-1" sessionId="sess-1"><AttachmentButton agentId="agent-1" sessionId="sess-1" /></AttachmentZone>
  </AttachmentAudienceContext.Provider>
)

function pick(...names: string[]) {
  const input = document.querySelector<HTMLInputElement>('input[type="file"]')!
  Object.defineProperty(input, "files", { value: names.map((n) => new File(["x"], n)), configurable: true })
  fireEvent.change(input)
}

beforeEach(() => {
  shares = []
  crews = []
  useComposerStore.setState({ attachments: {}, drafts: {} })
  useAttachmentAudience.setState({ keepInChat: {}, shareRefused: {} } as never)
})

describe("a refused upload says why in fixed words", () => {
  it.each([
    ["a role that may not attach", () => json(403, { title: "Forbidden", detail: "SECRET /srv" }), /your role or access doesn't allow attaching files/],
    ["an unknown conversation", () => json(404, { error: "SECRET /srv" }), /conversation not found, or you don't have access/],
    ["an agent without a crew", () => json(409, { code: "agent_without_crew", error: "SECRET /srv" }), /isn't in a crew, so it can't read files; add it to a crew/],
    ["someone outside the workspace", () => json(403, { code: "not_workspace_member", error: "SECRET /srv" }), /not a member of this workspace/],
    ["a sign-in page with 200", () => html(200), /didn't come from Crewship; sign in again or check your proxy/],
    ["a proxy with 401", () => html(401), /didn't come from Crewship/],
    ["a proxy with 403", () => html(403), /didn't come from Crewship/],
    ["a proxy with 502", () => html(502), /didn't come from Crewship/],
    ["a proxy size limit", () => html(413), /too large for the proxy/],
    ["the server's size limit", () => json(413, { error: "SECRET /srv" }), /too large \(file limit/],
    ["any other server error", () => json(500, { error: "SECRET /srv" }), /server refused/],
  ])("%s", async (_name, response, label) => {
    answer(response)
    render(tree(null))
    pick("a.csv")
    await waitFor(() => expect(list()[0]?.status).toBe("error"))
    expect(document.querySelector("[data-status='error']")!.textContent).toMatch(label)
    expect(document.body.innerHTML).not.toContain("SECRET")
  })
})

describe("sharing refused while the person was writing", () => {
  it("says so, and uploads to the chat only when asked", async () => {
    answer(() => json(403, { code: "crew_members_only", error: "x" }), () => json(403, { code: "crew_members_only", error: "x" }), stored)
    render(tree(crew))
    expect(screen.getByTestId("attachment-audience")).toHaveTextContent("shared with crew Finance")
    pick("a.csv", "b.csv")
    await waitFor(() => expect(list().map((a) => a.status)).toEqual(["error", "error"]))
    expect(screen.queryByTestId("attachment-audience")).toBeNull()
    // One file may still have been queued as "crew" when the first was refused; it then goes to the chat alone.
    expect(shares[0]).toBe("crew")
    expect(screen.getByTestId("attachment-share-refused")).toHaveTextContent("you can't share files with that crew from this chat")
    shares = []
    await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Upload to this chat only" })) })
    await waitFor(() => expect(list().every((a) => a.status === "ready")).toBe(true))
    expect(new Set(shares)).toEqual(new Set(["chat"]))
    // Nothing offers the crew again.
    expect(screen.queryByTestId("attachment-share-refused")).toBeNull()
    expect(screen.queryByTestId("attachment-audience")).toBeNull()
  })

  it("names the crew the person saw, and keeps the file in the chat once the agent is in another", async () => {
    let release!: () => void
    const held = new Promise<Response>((resolve) => { release = () => resolve(stored()) })
    answer(() => held, stored)
    const { rerender } = render(tree(crew))
    pick("a.csv", "b.csv")
    await waitFor(() => expect(crews).toEqual(["c1"]))
    rerender(tree({ crewId: "c2", crewName: "Legal" }))
    await act(async () => release())
    await waitFor(() => expect(list().every((a) => a.status === "ready")).toBe(true))
    expect(shares).toEqual(["crew", "chat"])
    expect(crews).toEqual(["c1", null])
  })

  it("never shares wider than the person saw when they attached the file", async () => {
    let release!: () => void
    const held = new Promise<Response>((resolve) => { release = () => resolve(stored()) })
    answer(() => held, stored)
    const { rerender } = render(tree(null))
    pick("a.csv", "b.csv")
    await waitFor(() => expect(shares).toEqual(["chat"]))
    rerender(tree(crew))
    await act(async () => release())
    await waitFor(() => expect(list().every((a) => a.status === "ready")).toBe(true))
    expect(shares).toEqual(["chat", "chat"])
  })
})

it("says up front that an agent without a crew can't read files", () => {
  render(
    <audience.AgentWithoutCrewContext.Provider value={true}>{tree(null)}</audience.AgentWithoutCrewContext.Provider>,
  )
  expect(screen.getByTestId("attachment-no-crew")).toHaveTextContent("Add it to a crew first")
})
