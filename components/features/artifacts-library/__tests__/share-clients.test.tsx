import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"

const mocks = vi.hoisted(() => ({ fetch: vi.fn(), role: "MEMBER", entry: "app.json", app: null as unknown, copy: vi.fn(async (_: string) => true) }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: mocks.fetch }))
vi.mock("@/lib/clipboard", () => ({ copyToClipboard: mocks.copy }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "me" } }, status: "authenticated" }) }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ role: mocks.role }) }))

vi.mock("@/components/features/chat/artifact-context/projects/client", () => ({ fetchArtifactProject: async () => { if (!mocks.app) throw new Error("no"); return { manifest: { entrypoint: mocks.entry, files: [{ path: "app.json", media_type: "application/json", content: JSON.stringify(mocks.app) }, { path: "dashboard.json", media_type: "application/json", content: '{"schema_version":1,"collections":["tasks"]}' }] } } } }))

import { shownLink } from "@/lib/pages/client-links"
import { ClientAnswers } from "../sharing/clients/client-answers"
import { ShareClients } from "../sharing/clients/share-clients"

const OFFER = { version: 4, supported: true, collections: { tasks: ["title", "price"] }, forms: [{ id: "wishes", title: "Your wishes" }], files: [{ path: "a.jpg", size: 2048, media_type: "image/jpeg", used: true }] }
const CURRENT = { release: 2, version: 3, collections: { tasks: ["title"] }, forms: [], files: ["a.jpg"], approved_at: "2026-12-20T10:00:00Z", in_use: true }
const JANA = { id: "c1", name: "Jana", email: "jana@example.com", state: "active", expires_at: "2027-01-21T00:00:00Z", answers_closed: false, has_code: true, devices: 1, link_issued_at: "2026-12-22T00:00:00Z" }
type Reply = [number, unknown]
let server: Record<string, Reply | Reply[]>
const calls: { route: string; body: unknown }[] = []
beforeEach(() => {
  calls.length = 0
  mocks.role = "MEMBER"
  mocks.app = null
  mocks.entry = "app.json"
  server = { "GET client-release": [200, { current: CURRENT, shared: OFFER }], "GET client-links": [200, { email_configured: true, clients: [JANA] }] }
  mocks.fetch.mockImplementation(async (url: string, init: RequestInit = {}) => {
    const route = `${init.method ?? "GET"} ${url.split("/artifact/")[1].split("?")[0]}`
    calls.push({ route, body: init.body ? JSON.parse(String(init.body)) : undefined })
    const found = server[route]
    const [status, body] = (Array.isArray(found?.[0]) ? (found as Reply[]).shift() : found as Reply | undefined) ?? [500, {}]
    return new Response(JSON.stringify(body), { status })
  })
})
afterEach(cleanup)
const show = (over: Partial<Parameters<typeof ShareClients>[0]> = {}) => render(<QueryClientProvider client={new QueryClient()}><ShareClients workspaceId="ws" slug="@p1" shared={4} privateApp={false} mine {...over} /></QueryClientProvider>)
const sent = (route: string) => calls.filter(call => call.route === route).map(call => call.body)
const click = (name: string | RegExp) => fireEvent.click(screen.getByRole("button", { name }))
const box = (name: RegExp) => screen.getByRole("checkbox", { name }) as HTMLInputElement

describe("anyone with the link", () => {
  const SHOWS = { release: 2, version: 3, lists: 2, pictures: 14, documents: ["docs/offer.pdf", "docs/plan.pdf"] }
  const OFF = { enabled: true, state: "off", shows: SHOWS }
  const ON = { enabled: true, state: "on", url: "https://crew.example/c/abcdefghijklmnopqrstuvwxyz", turned_on_at: "2026-12-22T10:00:00Z", shows: SHOWS }
  const turn = () => screen.findByRole("switch", { name: "Anyone with the link" })

  it("asks first and names every document", async () => {
    server["GET public-link"] = [200, OFF]
    server["PUT public-link"] = [200, ON]
    show()
    fireEvent.click(await turn())
    const question = screen.getByRole("group", { name: "Make this App public" })
    expect(question).toHaveTextContent("They see version 3: 2 lists and 14 pictures, and these documents:")
    expect(within(question).getAllByRole("listitem").map(item => item.textContent)).toEqual(["docs/offer.pdf", "docs/plan.pdf"])
    expect(sent("PUT public-link")).toEqual([])
    click("Make public")
    expect(await screen.findByText("Public")).toBeInTheDocument()
    expect(sent("PUT public-link")).toEqual([{ release: 2 }])
    expect(screen.getByRole("textbox", { name: "Public link" })).toHaveValue(ON.url)
    click("Copy the public link")
    await screen.findByText("Copied")
    expect(mocks.copy).toHaveBeenCalledWith(ON.url)
  })

  it("says before it is on what later approvals and entries of agents mean", async () => {
    server["GET public-link"] = [200, { ...OFF, shows: { ...SHOWS, agent_entries: 3 } }]
    show()
    fireEvent.click(await turn())
    const question = screen.getByRole("group", { name: "Make this App public" })
    expect(question).toHaveTextContent("3 entries were written by an agent. Only clients could see them so far.")
    expect(question).toHaveTextContent("Each version you approve for clients later is shown to everyone too")
    expect(question).not.toHaveTextContent("may be incomplete")
  })

  it("says before it is on that the data of a chart may be incomplete", async () => {
    server["GET public-link"] = [200, { ...OFF, shows: { ...SHOWS, incomplete_data: true } }]
    show()
    fireEvent.click(await turn())
    expect(screen.getByRole("group", { name: "Make this App public" })).toHaveTextContent("The last refresh of a chart in this App did not finish, so its data may be incomplete.")
  })

  it("asks by name about files that were accepted for clients only", async () => {
    server["GET public-link"] = [200, OFF]
    server["PUT public-link"] = [[409, { error: "x", code: "public_link_pictures", pictures: [{ path: "walk.mp4", can_clean: false, can_accept: true, message: "A video." }] }], [200, ON]] as Reply[]
    show()
    fireEvent.click(await turn())
    click("Make public")
    const box = await screen.findByRole("checkbox", { name: /I have checked walk\.mp4\. Anyone with the link/ })
    expect(screen.getByRole("alert")).not.toHaveTextContent("remove the location")
    expect(screen.getByRole("button", { name: "Make public" })).toBeDisabled()
    fireEvent.click(box)
    click("Make public")
    await screen.findByText("Public")
    expect(sent("PUT public-link")).toEqual([{ release: 2 }, { release: 2, accept_location: ["walk.mp4"] }])
  })

  it("does not offer a confirmation for a picture that has to be cleaned or left out", async () => {
    server["GET public-link"] = [200, OFF]
    server["PUT public-link"] = [409, { error: "x", code: "public_link_pictures", pictures: [{ path: "a.jpg", can_clean: true, can_accept: false }, { path: "b.jxl", can_clean: false, can_accept: false, message: "This kind of picture can't be checked for a location. Save it as a JPEG or PNG." }] }]
    show()
    fireEvent.click(await turn())
    click("Make public")
    const alert = await screen.findByRole("alert")
    expect(alert).toHaveTextContent("remove the location of a.jpg there")
    expect(alert).toHaveTextContent("b.jxl: This kind of picture can't be checked for a location. Save it as a JPEG or PNG. Approve what clients see again without that, or replace it in the App.")
    expect(screen.queryByRole("checkbox")).toBeNull()
    expect(screen.getByRole("button", { name: "Make public" })).toBeDisabled()
  })

  it("shows files that wait after a later approval, and says there that everyone sees it", async () => {
    server["GET public-link"] = [200, { ...ON, release: 2, unconfirmed: ["walk.mp4"] }]
    server["PUT public-link"] = [200, ON]
    show()
    const files = await screen.findByRole("group", { name: "Files that wait for you" })
    expect(within(files).getByRole("button", { name: "Show to everyone" })).toBeDisabled()
    fireEvent.click(within(files).getByRole("checkbox", { name: /walk\.mp4/ }))
    click("Show to everyone")
    await waitFor(() => expect(screen.queryByRole("group", { name: "Files that wait for you" })).toBeNull())
    expect(sent("PUT public-link")).toEqual([{ release: 2, accept_location: ["walk.mp4"] }])
    click("Review and approve")
    expect(await screen.findByText(/This App is public\. Anyone with the link sees what you approve here too/)).toBeInTheDocument()
  })

  it("reads again what would be public when another version was approved", async () => {
    server["GET public-link"] = [[200, OFF], [200, { ...OFF, shows: { ...SHOWS, release: 3, documents: [] } }]] as Reply[]
    server["PUT public-link"] = [409, { error: "x", code: "public_link_changed" }]
    show()
    fireEvent.click(await turn())
    click("Make public")
    expect(await screen.findByRole("alert")).toHaveTextContent("Nothing was made public. Another version was approved")
    expect(screen.queryByRole("group", { name: "Make this App public" })).toBeNull()
    await waitFor(() => expect(sent("GET public-link")).toHaveLength(2))
  })

  it("lets an administrator turn it off, also without any client, and nothing else", async () => {
    mocks.role = "ADMIN"
    server["GET client-release"] = [403, {}]
    server["GET client-links"] = [200, { email_configured: true, standing: "admin", clients: [] }]
    server["GET public-link"] = [200, ON]
    server["DELETE public-link"] = [200, OFF]
    show({ mine: false })
    fireEvent.click(await turn())
    await waitFor(() => expect(screen.queryByRole("switch")).toBeNull())
    expect(calls.some(call => call.route === "DELETE public-link")).toBe(true)
  })

  it("is not offered before an approval, where it is off, or to people with Edit", async () => {
    server["GET public-link"] = [200, { enabled: true, state: "off" }]
    server["GET client-release"] = [200, { current: null, shared: OFFER }]
    show()
    expect(await turn()).toBeDisabled()
    cleanup()
    server["GET public-link"] = [200, { ...OFF, enabled: false }]
    show()
    await screen.findByText("Clients see nothing yet.")
    expect(await screen.findByText(/Public links are turned off in this workspace/)).toHaveTextContent("An owner or admin of the workspace can turn them on")
    expect(screen.queryByRole("switch")).toBeNull()
    cleanup()
    server["GET public-link"] = [200, ON]
    server["GET client-release"] = [403, {}]
    show({ mine: false })
    expect(await turn()).toBeDisabled()
  })

  it("says why a link that is on opens nothing, and that localhost is no address for others", async () => {
    server["GET public-link"] = [200, { ...ON, state: "paused", url: "/c/abcdefghijklmnopqrstuvwxyz" }]
    show()
    expect(await screen.findByText(/because the App is archived/)).toBeInTheDocument()
    expect(screen.getByText("This link works only on this computer.")).toBeInTheDocument()
  })
})

describe("what clients don’t see", () => {
  const left = (over: object = {}) => ({ app: { name: "Garden", release: 3, version: 4, files: [{ path: "app.json", media_type: "application/json", content: JSON.stringify({ schema_version: 1, title: "Garden", screens: [{ id: "a", title: "Home", blocks: [{ id: "h", type: "heading", text: "Welcome", level: 1 }] }] }) }], attachments: [], drawings: [], forms: [], viewer: { kind: "client", name: "Client", can_answer: true } },
    data: { release: 3, collections: [] }, not_seen: { blocks: [{ title: "Costs", type: "table", screen: "Money", reason: "no_approved_field" }, { title: "", type: "gallery", screen: "Home", reason: "no_approved_field" }], files: ["offer.pdf"], ...over } })

  it("lists what the server leaves out, for the choice on the screen", async () => {
    server["POST client-preview"] = [[200, left()], [200, left({ blocks: [], files: [] })]] as Reply[]
    show()
    fireEvent.click(await screen.findByRole("button", { name: "Review and approve" }))
    const blocks = await screen.findByRole("list", { name: "Blocks clients don’t see" })
    expect(within(blocks).getAllByRole("listitem").map(item => item.textContent)).toEqual(["Costs on “Money” · no approved field", "Gallery on “Home” · no approved field"])
    expect(screen.getByRole("list", { name: "Files clients can’t open" })).toHaveTextContent("offer.pdf")
    expect(screen.queryByText(/Everything written in the App/)).toBeNull()
    fireEvent.click(box(/^price/))
    expect(screen.queryByRole("list", { name: "Blocks clients don’t see" })).toBeNull()
    await waitFor(() => expect(sent("POST client-preview")).toHaveLength(2))
    expect(sent("POST client-preview")[1]).toMatchObject({ version: 4, collections: { tasks: ["title", "price"] } })
    await waitFor(() => expect(screen.queryByText("Checking what clients don’t see…")).toBeNull())
    expect(screen.queryByRole("region", { name: "What clients don’t see" })).toBeNull()
  })

  it("lists it in the preview too", async () => {
    server["POST client-preview"] = [200, left()]
    show()
    fireEvent.click(await screen.findByRole("button", { name: "Review and approve" }))
    fireEvent.click(await screen.findByRole("button", { name: "Preview as client" }))
    const preview = await screen.findByRole("dialog", { name: "Preview as client" })
    expect(await within(preview).findByText("Welcome")).toBeInTheDocument()
    expect(within(preview).getByRole("list", { name: "Blocks clients don’t see" })).toHaveTextContent("Costs on “Money” · no approved field")
    expect(within(preview).getByRole("list", { name: "Files clients can’t open" })).toHaveTextContent("offer.pdf")
  })
})

describe("what clients see", () => {
  it("prefills the last choice and marks what it did not have", async () => {
    server["PUT client-release"] = [200, { current: { ...CURRENT, release: 3, version: 4 }, shared: OFFER }]
    show()
    await screen.findByText("Clients see version 3. Version 4 is shared with your team.")
    click("Review and approve")
    await screen.findByText(/so you see technical names/)
    expect([box(/^title/).checked, box(/^price/).checked, box(/Your wishes/).checked, box(/a\.jpg/).checked]).toEqual([true, false, false, true])
    expect(screen.getAllByText("New")).toHaveLength(2)
    fireEvent.click(box(/Your wishes/))
    click("Approve version 4")
    await waitFor(() => expect(sent("PUT client-release")).toEqual([{ base_release: 2, version: 4, collections: { tasks: ["title"] }, forms: ["wishes"], files: ["a.jpg"] }]))
  })

  it("ticks nothing the first time and offers no links before an approval", async () => {
    server["GET client-release"] = [200, { current: null, shared: OFFER }]
    server["GET client-links"] = [200, { email_configured: true, clients: [] }]
    show()
    await screen.findByText("You can send links once you have approved what clients see.")
    click("Review and approve")
    for (const item of await screen.findAllByRole("checkbox")) expect((item as HTMLInputElement).checked).toBe(false)
    expect(screen.queryByText("New")).toBeNull()
  })

  it("says when the App changed while it was reviewed", async () => {
    server["PUT client-release"] = [409, { error: "x", code: "client_release_changed" }]
    show()
    fireEvent.click(await screen.findByRole("button", { name: "Review and approve" }))
    fireEvent.click(await screen.findByRole("button", { name: "Approve version 4" }))
    expect((await screen.findByRole("alert")).textContent).toMatch(/nothing was approved/)
  })
})

describe("the choice in the words of the App", () => {
  const app = { schema_version: 1, title: "House", screens: [{ id: "a", title: "Overview", blocks: [
    { id: "t", type: "table", title: "Site diary", source: { collection: "tasks", sort: "-day" }, columns: [{ field: "title", label: "What was done" }] },
    { id: "f", type: "file", file: "a.jpg", title: "Front of the house" }, { id: "wishes", type: "form", title: "Your wishes", answers: true, fields: [{ name: "x", label: "X", kind: "text" }] },
  ] }] }
  const offer = { ...OFFER, collections: { tasks: ["day", "title"] }, files: [...OFFER.files, { path: "spare.pdf", size: 10, media_type: "application/pdf", used: false }, { path: "plan.dxf", size: 10, media_type: "image/vnd.dxf", used: false }] }

  it("names data and files as the App does and selects only what it shows", async () => {
    mocks.app = app
    server["GET client-release"] = [200, { current: null, shared: offer }]
    server["PUT client-release"] = [200, { current: CURRENT, shared: offer }]
    show()
    fireEvent.click(await screen.findByRole("button", { name: "Review and approve" }))
    await screen.findByRole("group", { name: "Site diary" })
    expect(screen.getByText("On the screen “Overview”")).toBeTruthy()
    expect(screen.getByText(/^a\.jpg · /)).toBeTruthy()
    expect(screen.getByText(/^original drawing · /)).toBeTruthy()
    expect(document.body.textContent).not.toContain("Data: tasks")
    for (const item of screen.getAllByRole("checkbox")) expect((item as HTMLInputElement).checked).toBe(false)
    click("Select everything the App shows")
    expect([box(/What was done/).checked, box(/Front of the house/).checked, box(/Your wishes/).checked]).toEqual([true, true, true])
    // The App has no label for it: words first, the technical name beside.
    expect(screen.getByText("day · not shown, only puts the rows in order")).toBeTruthy()
    expect([box(/^Day/).checked, box(/spare\.pdf/).checked, box(/plan\.dxf/).checked]).toEqual([false, false, false])
    click("Approve version 4")
    await waitFor(() => expect(sent("PUT client-release")).toMatchObject([{ collections: { tasks: ["title"] }, forms: ["wishes"], files: ["a.jpg"] }]))
  })
})

describe("pictures with a location", () => {
  const stopped = (...pictures: object[]): Reply => [409, { error: "x", code: "client_pictures_location", pictures }]
  const review = async () => { show(); fireEvent.click(await screen.findByRole("button", { name: "Review and approve" })); fireEvent.click(await screen.findByRole("button", { name: "Approve version 4" })) }

  it("offers to remove it and approves the same choice", async () => {
    server["PUT client-release"] = [stopped({ path: "a.jpg", can_clean: true }), [200, { current: { ...CURRENT, release: 3, version: 5 }, shared: { ...OFFER, version: 5 } }]]
    await review()
    expect((await screen.findByRole("alert")).textContent).toMatch(/where they were made.*a\.jpg.*2560 pixels.*Earlier versions keep the originals/)
    click("Remove location and continue")
    const choice = { base_release: 2, version: 4, collections: { tasks: ["title"] }, forms: [], files: ["a.jpg"] }
    await waitFor(() => expect(sent("PUT client-release")).toEqual([choice, { ...choice, remove_location: true }]))
    await waitFor(() => expect(screen.queryByRole("button", { name: "Remove location and continue" })).toBeNull())
  })

  const twoFiles = { ...OFFER, files: [...OFFER.files, { path: "b.gif", size: 10, media_type: "image/gif", used: true }] }
  const choice = { base_release: 2, version: 4, collections: { tasks: ["title"] }, forms: [] }

  it("leaves out one that can’t be cleaned and cleans the rest", async () => {
    server["GET client-release"] = [200, { current: { ...CURRENT, files: ["a.jpg", "b.gif"] }, shared: twoFiles }]
    server["PUT client-release"] = [stopped({ path: "a.jpg", can_clean: true }, { path: "b.gif", can_clean: false, message: "Save it as a PNG." }), [200, { current: CURRENT, shared: twoFiles }]]
    await review()
    expect((await screen.findByRole("alert")).textContent).toMatch(/a\.jpg.*b\.gif.*Save it as a PNG\..*One file can’t be cleaned.*replace it in the App/)
    expect(screen.queryByRole("button", { name: "Remove location and continue" })).toBeNull()
    click("Leave out, remove other locations and continue")
    await waitFor(() => expect(sent("PUT client-release")).toEqual([{ ...choice, files: ["a.jpg", "b.gif"] }, { ...choice, files: ["a.jpg"], remove_location: true }]))
  })

  it("agrees to no new version when only a GIF stops it, and forgets the refusal after a change", async () => {
    server["GET client-release"] = [200, { current: { ...CURRENT, files: ["a.jpg", "b.gif"] }, shared: twoFiles }]
    server["PUT client-release"] = [stopped({ path: "b.gif", can_clean: false, message: "Save it as a PNG." }), [500, {}]]
    await review()
    expect((await screen.findByRole("alert")).textContent).not.toContain("2560")
    click("Leave out and continue")
    await waitFor(() => expect(sent("PUT client-release")[1]).toEqual({ ...choice, files: ["a.jpg"] }))
    // What failed later leaves the new choice on screen.
    await screen.findByText(/^Nothing was approved\. Try again/)
    expect([box(/a\.jpg/).checked, box(/b\.gif/).checked]).toEqual([true, false])
    fireEvent.click(box(/a\.jpg/))
    expect(screen.queryByRole("alert")).toBeNull()
  })

  const video = { path: "walk.mp4", can_clean: false, can_accept: true, message: "This is a video." }
  const withVideo = { ...OFFER, files: [...OFFER.files, { path: "walk.mp4", size: 10, media_type: "application/octet-stream", used: false }] }
  const offerVideo = () => { server["GET client-release"] = [200, { current: { ...CURRENT, files: ["a.jpg", "walk.mp4"] }, shared: withVideo }] }

  it("gives clients a video only when the owner confirms it", async () => {
    offerVideo()
    server["PUT client-release"] = [stopped({ path: "a.jpg", can_clean: true }, video), [200, { current: CURRENT, shared: withVideo }]]
    await review()
    expect((await screen.findByRole("alert")).textContent).toMatch(/walk\.mp4.*This is a video\..*One file can’t be cleaned/)
    fireEvent.click(box(/I have checked walk\.mp4/))
    click("Remove location and continue")
    await waitFor(() => expect(sent("PUT client-release")[1]).toEqual({ ...choice, files: ["a.jpg", "walk.mp4"], remove_location: true, accept_location: ["walk.mp4"] }))
  })

  it("leaves out a video that is not confirmed and remembers one that is", async () => {
    offerVideo()
    server["PUT client-release"] = [stopped(video), stopped({ path: "a.jpg", can_clean: true }), [200, { current: CURRENT, shared: withVideo }]]
    await review()
    await screen.findByRole("button", { name: "Leave out and continue" })
    fireEvent.click(box(/I have checked walk\.mp4/))
    click("Continue")
    fireEvent.click(await screen.findByRole("button", { name: "Remove location and continue" }))
    await waitFor(() => expect(sent("PUT client-release").slice(1)).toEqual([
      { ...choice, files: ["a.jpg", "walk.mp4"], accept_location: ["walk.mp4"] }, { ...choice, files: ["a.jpg", "walk.mp4"], remove_location: true, accept_location: ["walk.mp4"] }]))
  })

  it("says that a newer version is in the way and keeps the choice", async () => {
    server["PUT client-release"] = [stopped({ path: "a.jpg", can_clean: true }), [409, { error: "x", code: "client_newer_version" }]]
    await review()
    fireEvent.click(await screen.findByRole("button", { name: "Remove location and continue" }))
    await screen.findByText(/^Nothing was approved: the App has a newer version that is not shared yet/)
    expect(screen.queryByRole("button", { name: "Remove location and continue" })).toBeNull()
    expect(box(/a\.jpg/).checked).toBe(true)
  })
})

describe("drawings", () => {
  const drawing = { path: "plans/a.dxf", title: "Ground floor", state: "ready", unchecked_dimensions: 2, missing: { image: 3, solid: 0 } }
  it("warns before the approval and names what stops it", async () => {
    server["GET client-release"] = [200, { current: CURRENT, shared: { ...OFFER, drawings: [drawing] } }]
    server["PUT client-release"] = [409, { error: "x", code: "client_drawings_not_ready", drawings: [{ path: "plans/b.dxf", title: "Roof", state: "pending", unchecked_dimensions: 0, missing: {} }, { path: "plans/c.dxf", title: "Cellar", state: "refused", reason: "dimension", dimensions: [{ kind: "length", value: "4200", layer: "WALLS" }], unchecked_dimensions: 0, missing: {} }] }]
    show()
    fireEvent.click(await screen.findByRole("button", { name: "Review and approve" }))
    const listed = (await screen.findByRole("list", { name: "Drawings" })).textContent
    expect(listed).toContain("2 dimensions could not be checked")
    expect(listed).toContain("inserted pictures (3).")
    expect(listed).not.toContain("3D bodies")
    click("Approve version 4")
    const alert = (await screen.findByRole("alert")).textContent
    expect(alert).toMatch(/Roof.*Still being prepared.*Cellar.*another number than the drawing.*Dimensions: length 4200 \(layer WALLS\)\./)
  })

  it.each([
    ["is made", { state: "pending" }, /still being prepared/],
    ["can be made again", { state: "refused", reason: "server" }, /can’t be approved until every drawing/],
  ])("waits until the drawing %s, reads its state again and only then can be approved", async (_name, first, said) => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    try {
      const offered = (state: object): Reply => [200, { current: CURRENT, shared: { ...OFFER, drawings: [{ ...drawing, ...state }] } }]
      server["GET client-release"] = [offered({ ...first, unchecked_dimensions: 0, missing: {} }), offered({})]
      show()
      fireEvent.click(await screen.findByRole("button", { name: "Review and approve" }))
      const approve = await screen.findByRole("button", { name: "Approve version 4" })
      expect(approve).toBeDisabled()
      expect(screen.getByRole("status").textContent).toMatch(said)
      fireEvent.click(box(/Your wishes/))
      await vi.advanceTimersByTimeAsync(4000)
      await waitFor(() => expect(approve).toBeEnabled())
      expect(screen.getByRole("list", { name: "Drawings" }).textContent).toContain("2 dimensions could not be checked")
      expect(box(/Your wishes/).checked).toBe(true)
      await vi.advanceTimersByTimeAsync(20_000)
      expect(sent("GET client-release")).toHaveLength(2)
    } finally { vi.useRealTimers() }
  })

  it("cannot approve a version with a drawing clients can’t get", async () => {
    server["GET client-release"] = [200, { current: CURRENT, shared: { ...OFFER, drawings: [{ ...drawing, state: "unavailable" }] } }]
    show()
    fireEvent.click(await screen.findByRole("button", { name: "Review and approve" }))
    expect(await screen.findByRole("button", { name: "Approve version 4" })).toBeDisabled()
    expect(screen.getByRole("list", { name: "Drawings" }).textContent).toContain("no CAD application")
  })
})

describe("links for clients", () => {
  it("shows a link that was not mailed once, with the address in use", async () => {
    server["POST client-links"] = [201, { links: [{ client: { ...JANA, id: "c2", name: "Petr" }, email: "failed", url: "/c/c2#secret" }] }]
    show()
    fireEvent.change(await screen.findByLabelText("E-mail of client 1"), { target: { value: "petr@example.com" } })
    fireEvent.change(screen.getByLabelText("Access code (optional)"), { target: { value: "abc" } })
    click("Send links")
    expect(screen.getByRole("alert").textContent).toBe("An access code has 6 to 72 characters.")
    fireEvent.change(screen.getByLabelText("Access code (optional)"), { target: { value: "garden1" } })
    click("Send links")
    const link = await screen.findByLabelText("Link for Petr") as HTMLInputElement
    expect(link.value).toBe(`${window.location.origin}/c/c2#secret`)
    expect(sent("POST client-links")).toEqual([{ clients: [{ email: "petr@example.com", name: "" }], expires_in_days: 30, code: "garden1", send_email: true }])
    click("Done")
    expect(document.body.innerHTML).not.toContain("secret")
  })

  it("names those who already have a link", async () => {
    server["POST client-links"] = [409, { error: "x", code: "client_exists", emails: ["jana@example.com"] }]
    show()
    fireEvent.change(await screen.findByLabelText("E-mail of client 1"), { target: { value: "jana@example.com" } })
    click("Send links")
    expect((await screen.findByRole("alert")).textContent).toContain("Already on the list: jana@example.com")
  })

  it("asks what happens to the code of a revoked link and keeps it otherwise", async () => {
    server["GET client-links"] = [200, { email_configured: true, clients: [{ ...JANA, state: "revoked", has_code: false }, { ...JANA, id: "c2", name: "Petr" }] }]
    server["POST client-links/c1/renew"] = [200, { links: [{ client: JANA, email: "sent" }] }]
    server["POST client-links/c2/renew"] = [200, { links: [{ client: JANA, email: "sent" }] }]
    show()
    fireEvent.click(await screen.findByRole("button", { name: "New link: Jana" }))
    click("Send new link")
    expect(screen.getByRole("alert").textContent).toBe("Choose whether the new link has an access code.")
    fireEvent.click(screen.getByRole("radio", { name: "No access code" }))
    click("Send new link")
    await waitFor(() => expect(sent("POST client-links/c1/renew")).toEqual([{ expires_in_days: 30, send_email: true, code: "" }]))
    click("New link: Petr")
    click("Send new link")
    await waitFor(() => expect(sent("POST client-links/c2/renew")).toEqual([{ expires_in_days: 30, send_email: true }]))
  })

  it("revokes only after a question", async () => {
    server["DELETE client-links/c1"] = [200, { ...JANA, state: "revoked" }]
    show()
    fireEvent.click(await screen.findByRole("button", { name: "Revoke: Jana" }))
    expect(sent("DELETE client-links/c1")).toEqual([])
    fireEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Revoke" }))
    await waitFor(() => expect(sent("DELETE client-links/c1")).toHaveLength(1))
  })

  it("warns about a link clients may not reach", () => {
    expect(shownLink("https://a.example/c/1#t", "http://10.0.0.1").warning).toBe("")
    expect(shownLink("/c/1#t", "https://in.example").warning).toMatch(/no public address/)
    expect(shownLink("/c/1#t", "http://10.0.0.1").warning).toMatch(/no HTTPS/)
  })
})

describe("who sees it", () => {
  const refused: Reply = [403, { error: "x" }]
  it("lets people with Edit read, and an administrator take a link away", async () => {
    server["GET client-release"] = refused
    show()
    await screen.findByText("Jana")
    expect(screen.getAllByRole("button").map(item => item.getAttribute("aria-label"))).toEqual(["Answers and messages: Jana"])
    cleanup()
    mocks.role = "ADMIN"
    server["GET client-links"] = [200, { email_configured: true, standing: "admin", clients: [JANA] }]
    show()
    await screen.findByText("Jana")
    click("Answers and messages: Jana")
    expect(screen.getByText(/It is recorded/)).toBeTruthy()
    expect(calls.some(call => call.route === "GET answers")).toBe(false)
    expect(screen.getByRole("button", { name: "Revoke: Jana" })).toBeTruthy()
  })

  it("shows nothing to a reader or where the App is no App of blocks", async () => {
    server = { "GET client-release": refused, "GET client-links": refused }
    const { container } = show()
    await waitFor(() => expect(calls).toHaveLength(2))
    await new Promise(resolve => setTimeout(resolve, 20))
    expect(container.innerHTML).toBe("")
  })

  it("says who can turn links on, and nothing about an App that is not of blocks", async () => {
    mocks.app = {}
    server["GET client-links"] = [200, { email_configured: true, links_enabled: false, clients: [] }]
    show()
    expect(await screen.findByText(/An owner or admin of the workspace can turn them on/)).toBeTruthy()
    expect(sent("GET client-release")).toHaveLength(0)
    cleanup()
    mocks.role = "ADMIN"
    show()
    expect((await screen.findByRole("link", { name: "Settings › General" })).getAttribute("href")).toBe("/settings?tab=general&card=client-links")
    cleanup()
    mocks.entry = "index.html"
    const { container } = show()
    await waitFor(() => expect(container.textContent).toBe(""))
    await new Promise(resolve => setTimeout(resolve, 20))
    expect(container.textContent).toBe("")
  })

  it("leaves only taking back and deleting once links are turned off", async () => {
    mocks.role = "ADMIN"
    server["GET client-release"] = [404, { error: "x", code: "client_links_disabled" }]
    show()
    await screen.findByText(/turned off in this workspace/)
    expect(screen.getAllByRole("button").map(item => item.textContent)).toEqual(["Revoke", "Delete client’s data"])
  })

  it("does the same without asking what clients see when the list already says so", async () => {
    mocks.role = "ADMIN"
    server["GET client-links"] = [200, { email_configured: true, links_enabled: false, clients: [JANA] }]
    show()
    await screen.findByText(/turned off in this workspace/)
    expect(screen.getAllByRole("button").map(item => item.textContent)).toEqual(["Revoke", "Delete client’s data"])
    expect(sent("GET client-release")).toHaveLength(0)
  })
})

it("shows answers with the questions as they were asked, and sends a message once", async () => {
  server["GET answers"] = [200, { answers: [{ form: "wishes", sent: { sent_at: "2026-12-22T10:00:00Z", version: 3, values: { kids: true }, questions: [{ name: "kids", label: "Will children play there?" }] } }] }]
  server["GET client-links/c1/messages"] = [200, { messages: [] }]
  server["POST client-links/c1/messages"] = [[500, {}], [200, { sent: true, repeated: true }]]
  show()
  fireEvent.click(await screen.findByRole("button", { name: "Answers and messages: Jana" }))
  expect((await screen.findByText("Will children play there?")).nextSibling?.textContent).toBe("Yes")
  fireEvent.change(screen.getByLabelText("Message to Jana"), { target: { value: "Hello" } })
  click("Send")
  await screen.findByText("Not sent. Try again.")
  click("Send")
  await waitFor(() => expect(sent("POST client-links/c1/messages")).toHaveLength(2))
  const [first, second] = sent("POST client-links/c1/messages")
  expect(first).toEqual(second)
})

describe("what clients sent, for people without Share", () => {
  const { email: _, ...jana } = JANA
  const answers = () => render(<QueryClientProvider client={new QueryClient()}><ClientAnswers workspaceId="ws" slug="@p1" name="Garden" onClose={() => {}} /></QueryClientProvider>)
  const names = () => screen.getAllByRole("button").map(button => button.getAttribute("aria-label") ?? button.textContent)
  beforeEach(() => {
    server["GET client-links"] = [200, { email_configured: true, links_enabled: true, standing: "edit", clients: [jana] }]
    server["GET answers"] = [200, { answers: [{ form: "wishes", sent: { sent_at: "2026-12-22T10:00:00Z", version: 3, values: { x: "Blue" }, questions: [{ name: "x", label: "Colours" }] } }] }]
    server["GET client-links/c1/messages"] = [200, { messages: [] }]
    server["POST client-links/c1/messages"] = [200, { sent: true }]
  })

  it("lets an editor read and answer, and nothing else", async () => {
    answers()
    await screen.findByText("Jana")
    expect(names().filter(name => name !== "Close" && name !== "Done")).toEqual(["Answers and messages: Jana"])
    click("Answers and messages: Jana")
    await screen.findByText("Blue")
    fireEvent.change(screen.getByLabelText("Message to Jana"), { target: { value: "Thank you" } })
    click("Send")
    await waitFor(() => expect(sent("POST client-links/c1/messages")).toMatchObject([{ body: "Thank you" }]))
    expect(calls.map(call => call.route)).not.toContain("GET client-release")
  })

  it("takes the standing from the server: a recorded read asks first, whatever the role here", async () => {
    server["GET client-links"] = [200, { email_configured: true, links_enabled: true, standing: "admin", clients: [jana] }]
    answers()
    fireEvent.click(await screen.findByRole("button", { name: "Answers and messages: Jana" }))
    await screen.findByText("You open this as an administrator. It is recorded.")
    expect(sent("GET answers")).toEqual([])
    click("Show")
    await screen.findByText("Blue")
    expect(screen.queryByLabelText("Message to Jana")).toBeNull()
  })

  it("shows nobody when the server refuses", async () => {
    server["GET client-links"] = [403, { error: "x" }]
    answers()
    expect((await screen.findByRole("alert")).textContent).toMatch(/people with Edit can read them/)
    expect(screen.queryByText("Jana")).toBeNull()
  })
})

it("warns before replacing a client link after a gateway failure", async () => {
  server["POST client-links"] = [502, {}]
  show()
  fireEvent.change(await screen.findByLabelText("E-mail of client 1"), { target: { value: "client@example.com" } })
  click("Send links")
  expect((await screen.findByRole("alert")).textContent).toMatch(/couldn’t confirm.*invalidate the previous link/i)
})

it("warns that renewing again replaces the previous link", async () => {
  server["GET client-links"] = [200, { email_configured: true, clients: [JANA] }]
  server["POST client-links/c1/renew"] = [502, {}]
  show()
  fireEvent.click(await screen.findByRole("button", { name: "New link: Jana" }))
  click("Send new link")
  expect((await screen.findByRole("alert")).textContent).toMatch(/couldn’t confirm.*invalidate the previous link/i)
})
