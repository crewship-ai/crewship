import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest"
import { ClientPage } from "../client-page"
import { takeLink } from "../link"

const TOKEN = "t0ken-Secret_43"
const APP = { name: "Garden Novak", shared_by: "Acme", release: 1, version: 3, files: [{ path: "app.json", media_type: "application/json", content: JSON.stringify({ schema_version: 1, title: "Garden", screens: [{ id: "a", title: "A", blocks: [
  { id: "h", type: "heading", text: "Garden Novak", level: 1 }, { id: "wishes", type: "form", title: "Wishes", answers: true, fields: [{ name: "style", label: "Style", kind: "text" }] }] }] }) }], attachments: [], forms: ["wishes"], viewer: { kind: "client", name: "Jana", can_answer: true }, expires_at: "2027-01-21T00:00:00Z" }

type Reply = { status: number; body?: unknown } | "down"
let replies: Record<string, Reply[]>
const FORM = "/api/v1/client/c1/forms/wishes"
const calls: { url: string; init: RequestInit }[] = []
const refused = (status: number, code: string, byEmail?: boolean): Reply => ({ status, body: { error: "x", code, ...(byEmail !== undefined && { new_link_by_email: byEmail }) } })

// The page loads these when a link is opened. The first time takes as long as findBy waits.
beforeAll(() => Promise.all([import("../session"), import("../client-app")]))

beforeEach(() => {
  calls.length = 0
  replies = {}
  vi.stubGlobal("fetch", vi.fn(async (url: string, init: RequestInit) => {
    const reply = replies[`${init.method ?? "GET"} ${url}`]?.shift()
    // The App reads these by itself.
    if (!reply && url.endsWith("/data")) return new Response(JSON.stringify({ release: 1, collections: [] }))
    if (!reply && url.endsWith("/messages") && !init.method) return new Response(JSON.stringify({ messages: [] }))
    if (!reply && url === FORM && !init.method) return new Response(JSON.stringify({ revision: 0, draft: null, sent: null }))
    calls.push({ url, init })
    if (!reply) throw new Error(`not expected: ${url}`)
    if (reply === "down") throw new TypeError("network")
    return new Response(JSON.stringify(reply.body ?? {}), { status: reply.status })
  }))
  vi.spyOn(navigator, "languages", "get").mockReturnValue(["en-US"])
})
afterEach(() => { cleanup(); vi.unstubAllGlobals(); vi.restoreAllMocks(); window.history.replaceState(null, "", "/") })

function visit(address: string, state: unknown = null) {
  window.history.replaceState(state, "", address)
  return render(<ClientPage link={takeLink()} />)
}
const OPEN = "POST /api/v1/client/c1/open", READ = "GET /api/v1/client/c1/app", CLOSE = "POST /api/v1/client/c1/close", LINKS = "POST /api/v1/client/links"

describe("the page of a client link", () => {
  it("takes the token out of the address and asks for nothing before Open", () => {
    visit(`/c/c1#${TOKEN}`)
    expect(window.location.href).not.toContain(TOKEN)
    expect(JSON.stringify(window.history.state)).not.toContain(TOKEN)
    expect(document.body.innerHTML).not.toContain(TOKEN)
    expect(screen.getByRole("heading").textContent).toBe("An App has been shared with you.")
    expect(calls).toEqual([])
  })

  it("gives the token only in the body of open, and keeps it nowhere", async () => {
    replies = { [OPEN]: [{ status: 200, body: { opened: true } }], [READ]: [{ status: 200, body: APP }], [CLOSE]: [{ status: 200, body: { closed: true } }] }
    visit(`/c/c1#${TOKEN}`)
    fireEvent.click(screen.getByRole("button", { name: "Open" }))
    await screen.findByText("Garden Novak")
    expect(screen.getByText(/^Jana · Link works until/)).toBeTruthy()
    expect(calls.map(call => call.url)).toEqual(["/api/v1/client/c1/open", "/api/v1/client/c1/app"])
    expect(JSON.parse(String(calls[0].init.body))).toEqual({ token: TOKEN, code: "" })
    expect(calls[0].init.headers).toEqual({ "Content-Type": "application/json", "X-Crewship-Client": "1" })
    for (const call of calls) expect(call.init).toMatchObject({ cache: "no-store", redirect: "error", referrerPolicy: "no-referrer" })
    expect(JSON.stringify([{ ...localStorage }, { ...sessionStorage }, window.history.state])).not.toContain(TOKEN)
    expect(window.history.state).toBeNull()

    fireEvent.click(screen.getByRole("button", { name: "Sign out on this device" }))
    await screen.findByText("You are signed out on this device.")
    expect(screen.queryByText("Garden Novak")).toBeNull()
  })

  it("opens a public link without a sign-in, a name or messages", async () => {
    const { shared_by: _, expires_at: __, ...open } = APP
    const source = { schema_version: 1, title: "Garden", screens: [{ id: "a", title: "A", blocks: [{ id: "h", type: "heading", text: "Garden Novak", level: 1 }] }] }
    replies = { [READ]: [{ status: 200, body: { ...open, files: [{ ...APP.files[0], content: JSON.stringify(source) }], forms: [], viewer: { kind: "public", name: "", can_answer: false } } }] }
    visit("/c/c1")
    await screen.findByText("Garden Novak")
    expect(screen.queryByRole("banner")).toBeNull()
    expect(screen.queryByRole("button")).toBeNull()
    await waitFor(() => {
      const asked = vi.mocked(fetch).mock.calls.map(([url]) => String(url))
      expect(new Set(asked)).toEqual(new Set(["/api/v1/client/c1/app", "/api/v1/client/c1/data"]))
    })
  })

  it("asks for the access code only when the server wants one", async () => {
    replies = { [OPEN]: [refused(401, "client_code_required"), refused(401, "client_code_wrong"), refused(429, "client_limit"), { status: 200, body: {} }], [READ]: [{ status: 200, body: APP }] }
    visit(`/c/c1#${TOKEN}`)
    expect(screen.queryByRole("textbox")).toBeNull()
    fireEvent.click(screen.getByRole("button", { name: "Open" }))
    const code = await screen.findByLabelText("Enter the access code you were given.")
    expect(screen.getByRole("alert").textContent).toBe("")
    fireEvent.change(code, { target: { value: "wrong1" } })
    fireEvent.click(screen.getByRole("button", { name: "Open" }))
    await screen.findByText("This access code is not right.")
    fireEvent.click(screen.getByRole("button", { name: "Open" }))
    await screen.findByText("Too many tries. Wait a moment and try again.")
    fireEvent.change(screen.getByRole("textbox"), { target: { value: "right1" } })
    fireEvent.click(screen.getByRole("button", { name: "Open" }))
    await screen.findByText("Garden Novak")
    expect(JSON.parse(String(calls[3].init.body))).toEqual({ token: TOKEN, code: "right1" })
  })

  it("keeps the link after a lost connection", async () => {
    replies = { [OPEN]: ["down", { status: 200, body: {} }], [READ]: ["down", { status: 200, body: APP }] }
    visit(`/c/c1#${TOKEN}`)
    fireEvent.click(screen.getByRole("button", { name: "Open" }))
    await screen.findByText("The page could not be loaded. Check your connection.")
    fireEvent.click(screen.getByRole("button", { name: "Open" }))
    fireEvent.click(await screen.findByRole("button", { name: "Try again" }))
    await screen.findByText("Garden Novak")
  })

  it("comes back without a token on a device that is signed in", async () => {
    replies = { [READ]: [{ status: 200, body: APP }] }
    visit("/c/c1")
    await screen.findByText("Garden Novak")
    expect(calls).toHaveLength(1)
  })

  it("offers a new link and says the same for every address", async () => {
    const gone = refused(404, "client_link_unavailable", true)
    replies = { [READ]: [gone, gone], [LINKS]: [refused(400, "client_email_invalid"), { status: 202, body: { accepted: true } }] }
    visit("/c/c1")
    await screen.findByText("This link is not available.")
    fireEvent.change(await screen.findByLabelText("Your e-mail address"), { target: { value: "jana" } })
    fireEvent.click(screen.getByRole("button", { name: "Email me a new link" }))
    await screen.findByText("Enter your e-mail address.")
    fireEvent.change(screen.getByLabelText("Your e-mail address"), { target: { value: "jana@example.com" } })
    fireEvent.click(screen.getByRole("button", { name: "Email me a new link" }))
    await screen.findByText("If this address was invited, a new link is on its way.")
    expect(JSON.parse(String(calls.at(-1)!.init.body))).toEqual({ id: "c1", email: "jana@example.com" })
  })

  // Revoked, unknown and no link at all look the same.
  it.each([["/c/c1", READ], ["/c/not/a/link", "GET /api/v1/client/-/app"]])("only says whom to ask at %s when the server cannot send e-mail", async (address, read) => {
    const gone = refused(404, "client_link_unavailable", false)
    replies = { [read]: [gone, gone] }
    visit(address)
    await screen.findByText("Ask the person who sent you the link for a new one.")
    expect(screen.getByRole("heading").textContent).toBe("This link is not available.")
    expect(screen.queryByRole("textbox")).toBeNull()
    expect(screen.queryByRole("button")).toBeNull()
  })

  it("asks to open the e-mail again when the page was loaded again before Open", async () => {
    visit(`/c/c1#${TOKEN}`)
    const { state } = window.history
    cleanup()
    replies = { [READ]: [refused(404, "client_link_unavailable")] }
    visit("/c/c1", state)
    await screen.findByText("Open the link you were sent again.")
  })

  it("takes a new link followed in the same tab", async () => {
    replies = { [READ]: [{ status: 200, body: APP }] }
    visit("/c/c1")
    await screen.findByText("Garden Novak")
    act(() => {
      window.history.replaceState(null, "", "/c/c1#newer-token")
      window.dispatchEvent(new Event("hashchange"))
    })
    expect(screen.getByRole("button", { name: "Open" })).toBeTruthy()
    expect(screen.queryByText("Garden Novak")).toBeNull()
    expect(window.location.hash).toBe("")
  })

  it("leaves only the client's own words when the link ends under their hands", async () => {
    replies = { [READ]: [{ status: 200, body: APP }], [`PUT ${FORM}`]: [refused(404, "client_link_unavailable")] }
    visit("/c/c1")
    fireEvent.change(await screen.findByLabelText("Style"), { target: { value: "Wild and simple" } })
    fireEvent.click(screen.getByRole("button", { name: "Sign out on this device" }))
    await screen.findByText("This link is not available.")
    expect((screen.getByLabelText("What was not sent") as HTMLTextAreaElement).value).toBe("Wild and simple")
    expect(document.body.textContent).not.toContain("Garden")
    expect(document.title).not.toContain("Garden")
  })

  it("signs out without answers that could not be saved only when asked again", async () => {
    replies = { [READ]: [{ status: 200, body: APP }], [`PUT ${FORM}`]: ["down", "down"], [CLOSE]: [{ status: 200, body: { closed: true } }] }
    visit("/c/c1")
    fireEvent.change(await screen.findByLabelText("Style"), { target: { value: "Wild" } })
    fireEvent.click(screen.getByRole("button", { name: "Sign out on this device" }))
    await screen.findByText(/^Something you wrote is not saved/)
    fireEvent.click(screen.getByRole("button", { name: "Sign out on this device" }))
    await screen.findByText("You are signed out on this device.")
  })

  it("speaks Czech to a Czech browser", async () => {
    vi.spyOn(navigator, "languages", "get").mockReturnValue(["cs-CZ", "en"])
    visit(`/c/c1#${TOKEN}`)
    expect(screen.getByRole("heading").textContent).toBe("Někdo s vámi sdílí App.")
    await waitFor(() => expect(document.documentElement.lang).toBe("cs"))
  })
})
