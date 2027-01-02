import { afterEach, describe, expect, it, vi } from "vitest"
import type { ClientMessage } from "../api"
import { ClientThread } from "../thread"

const said = (id: string, author_kind: ClientMessage["author_kind"]): ClientMessage => ({ id, author_kind, author_name: "Petr", body: id, created_at: "2026-12-22T10:00:00Z" })
const reply = (body: unknown, status = 200) => () => new Response(JSON.stringify(body), { status })
function serve(...replies: (() => Response)[]) {
  const asked = vi.fn(async (_: string, init: RequestInit = {}) => { void init; return (replies.shift() ?? reply({ messages: [] }))() })
  vi.stubGlobal("fetch", asked)
  return asked
}
const lost = () => { throw new TypeError("network") }
const gone = vi.fn()
afterEach(() => { vi.unstubAllGlobals(); gone.mockReset() })

describe("the messages of a client", () => {
  it("counts as new what the team wrote after the client's last message, until somebody looks", async () => {
    serve(reply({ messages: [said("a", "member"), said("b", "client"), said("c", "member")] }), reply({ messages: [said("c", "member"), said("d", "member")] }))
    const thread = new ClientThread("c1", gone)
    await thread.refresh()
    expect(thread.read().unseen).toBe(1)
    await thread.refresh()
    expect(thread.read().unseen).toBe(2)
    thread.look(true)
    expect(thread.read().unseen).toBe(0)
  })

  it("keeps the text and the key when the reply was lost", async () => {
    const asked = serve(lost, reply({ sent: true, repeated: true }))
    const thread = new ClientThread("c1", gone)
    thread.write(" Hello ")
    await thread.send()
    expect(thread.read()).toMatchObject({ said: "offline", text: " Hello ", busy: false })
    await thread.send()
    const [first, second] = asked.mock.calls.map(call => JSON.parse(String(call[1]?.body ?? "{}")))
    expect(first).toEqual(second)
    expect(first.body).toBe("Hello")
    expect(thread.read()).toMatchObject({ said: "", text: "" })
  })

  it.each([[409, "client_messages_full", "full"], [429, "client_limit", "wait"], [400, "form_invalid", "long"], [500, "x", "failed"]])("says why a message was not sent: %s %s", async (status, code, why) => {
    serve(reply({ code }, status))
    const thread = new ClientThread("c1", gone)
    thread.write("Hello")
    await thread.send()
    expect(thread.read()).toMatchObject({ said: why, text: "Hello" })
  })

  it("ends the page when the link is gone", async () => {
    serve(reply({ code: "client_link_unavailable" }, 404))
    await new ClientThread("c1", gone).refresh()
    expect(gone).toHaveBeenCalledOnce()
  })
})
