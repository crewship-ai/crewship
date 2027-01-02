import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { afterEach, beforeEach, expect, it, vi } from "vitest"

const state = vi.hoisted(() => ({ data: {} as object, fetch: vi.fn(), refused: vi.fn(), ask: vi.fn(), push: vi.fn() }))
vi.mock("next/navigation", () => ({ useRouter: () => ({ push: state.push }) }))
vi.mock("@/components/ui/confirm-host", () => ({ askConfirm: state.ask, confirmHostMounted: () => true }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "me" } }, status: "authenticated" }) }))
vi.mock("@/components/features/chat/artifact-context/projects/use-artifact-dashboard-data", () => ({ useArtifactDashboardData: () => state.data }))
vi.mock("@/components/features/chat/artifact-context/projects/use-artifact-proposals", () => ({ useArtifactProposals: () => null }))
vi.mock("@/lib/api-fetch", async original => ({ ...await original<object>(), apiFetch: state.fetch }))

import { navigationAllowed } from "@/hooks/use-navigation-guard"
import { checkApp } from "@/lib/pages/app-kit/check"
import AppKitView from "../app-kit-view"

const digest = (n: number) => n.toString(16).padStart(64, "0")
const photo = (n: number, alt = "") => ({ alt, media_type: "image/jpeg", large: { sha256: digest(n), width: 2048, height: 1536 }, small: { sha256: digest(n + 100), width: 480, height: 360 } })
const photos = (count: number) => Array.from({ length: count }, (_, index) => photo(index + 1))
const rows = (row: object, collection: object = {}) => { state.data = { pending: false, collections: [{ collection: "diary", code_version: 3, ...collection, documents: [{ id: "2026-12-22", version: 4, value: { title: "Výsadba bříz" }, updated_at: "2026-12-22T00:00:00Z", source_label: "Agent", source_kind: "agent", ...row }] }] } }
const waiting = (count = 1) => rows({ photos: photos(count), photos_shown: false }, { can_show_photos: true })

function open({ block = { photos: true } as object, mayChange = false } = {}) {
  const client = new QueryClient(), reload = vi.spyOn(client, "invalidateQueries")
  const files = [
    { path: "app.json", media_type: "application/json", content: JSON.stringify({ schema_version: 1, title: "T", lang: "cs", screens: [{ id: "s", title: "S", blocks: [{ id: "d", type: "cards", source: { collection: "diary" }, fields: { title: "title" }, ...block }] }] }) },
    { path: "dashboard.json", media_type: "application/json", content: `{"schema_version":1,"collections":["diary"]}` },
  ]
  const shown = checkApp(files), off = checkApp([{ ...files[0], content: files[0].content.replace('"photos":true', '"photos":false') }, files[1]])
  const tree = (old = false, photosOff = false) => <QueryClientProvider client={client}><AppKitView check={photosOff ? off : shown} pageId="p1" files={files} screen="" onScreen={() => {}} access={{ forms: !mayChange ? "closed" : old ? "old" : "open", remove: mayChange && !old }}
    source={{ workspaceId: "w", slug: "@p1", version: 3, files: [], onRefused: state.refused }} /></QueryClientProvider>
  return { ...render(tree()), tree, reload }
}
const asked = () => state.fetch.mock.calls.map(([url]) => String(url))

beforeEach(() => {
  state.fetch.mockReset().mockImplementation(async () => new Response("jpeg")); state.refused.mockReset(); state.ask.mockReset(); state.push.mockReset()
  vi.stubGlobal("IntersectionObserver", undefined)
  vi.stubGlobal("URL", Object.assign(URL, { createObjectURL: vi.fn(() => "blob:photo"), revokeObjectURL: vi.fn() }))
})
afterEach(() => { cleanup(); vi.unstubAllGlobals() })

it("shows nothing for a row without photos, or where the App does not ask for them", () => {
  rows({})
  open()
  expect(document.querySelector(".app-photos")).toBeNull()
  cleanup()
  waiting()
  open({ block: {}, mayChange: true })
  expect(document.querySelector(".app-photos")).toBeNull()
  expect(state.fetch).not.toHaveBeenCalled()
})

it("shows small copies and reads the large one only when it is opened", async () => {
  rows({ photos: [photo(1, "Dvě břízy u plotu"), photo(2)], photos_shown: true })
  open()
  expect(await screen.findByRole("button", { name: "Zvětšit: Dvě břízy u plotu" })).toBeInTheDocument()
  const second = await screen.findByRole("button", { name: "Zvětšit: Fotka 2 z 2, Výsadba bříz" })
  const at = (sha: string) => `/api/v1/pages/%40p1/artifact/data/diary/2026-12-22/photos/${sha}?workspace_id=w&version=3`
  expect(asked().sort()).toEqual([at(digest(101)), at(digest(102))])
  fireEvent.click(second)
  expect(await screen.findByRole("dialog", { name: "Výsadba bříz" })).toBeInTheDocument()
  await waitFor(() => expect(asked()).toContain(at(digest(2))))
  expect(asked()).not.toContain(at(digest(1)))
  // A reader is told nothing about what clients see.
  expect(screen.queryByText(/Klient/)).toBeNull()
})

it("counts the photos that do not fit and has all of them in the viewer", async () => {
  rows({ photos: photos(10), photos_shown: true })
  open()
  fireEvent.click(await screen.findByRole("button", { name: "Zvětšit: Fotka 6 z 10, Výsadba bříz, další fotky: 4" }))
  expect(document.querySelectorAll(".app-photos li")).toHaveLength(6)
  expect(await screen.findByText("6 z 10")).toBeInTheDocument()
})

it("reads nothing until the card comes near the screen", async () => {
  let near: (entries: { isIntersecting: boolean }[]) => void = () => {}
  const margins: unknown[] = []
  vi.stubGlobal("IntersectionObserver", class { constructor(call: typeof near, options: { rootMargin: string }) { near = call; margins.push(options.rootMargin) } observe() {} disconnect() {} })
  rows({ photos: photos(1), photos_shown: true })
  open()
  act(() => near([{ isIntersecting: false }]))
  expect(state.fetch).not.toHaveBeenCalled()
  act(() => near([{ isIntersecting: true }]))
  expect(await screen.findByRole("button", { name: /Zvětšit/ })).toBeInTheDocument()
  expect(asked()).toHaveLength(1)
  expect(margins).toEqual(["600px"])
})

it.each([[404, 0, true], [403, 1, false], [401, 1, false]])("on %i closes the App %i times", async (status, closed, reads) => {
  rows({ photos: photos(1), photos_shown: true })
  state.fetch.mockImplementation(async () => new Response("{}", { status }))
  const { reload } = open()
  expect(await screen.findByText("Fotku se nepodařilo načíst.")).toBeInTheDocument()
  await waitFor(() => expect(state.refused).toHaveBeenCalledTimes(closed))
  expect(reload.mock.calls.length > 0).toBe(reads)
  expect(state.fetch).toHaveBeenCalledTimes(1)
})

it("closes the viewer when another photo takes the place of the open one", async () => {
  rows({ photos: photos(1), photos_shown: true })
  const { rerender, tree } = open()
  fireEvent.click(await screen.findByRole("button", { name: /Zvětšit/ }))
  expect(await screen.findByRole("dialog")).toBeInTheDocument()
  rows({ photos: [photo(7)], photos_shown: true })
  rerender(tree())
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull())
})

const answers = (respond: () => Response) => state.fetch.mockImplementation(async (_url: string, init?: { method?: string }) => init?.method === "POST" ? respond() : new Response("jpeg"))
const sent = () => state.fetch.mock.calls.filter(([, init]) => init?.method === "POST")

it("lets the owner show an entry to the client once, and hide it again", async () => {
  waiting()
  answers(() => Response.json({ photos_shown: true }))
  const { rerender, tree } = open({ mayChange: true })
  expect(screen.getByText("Klient tento zápis ještě nevidí.")).toBeInTheDocument()
  const button = screen.getByRole("button", { name: "Ukázat klientovi" })
  fireEvent.click(button); fireEvent.click(button)
  await waitFor(() => expect(button).toHaveAttribute("aria-disabled", "false"))
  expect(sent()).toHaveLength(1)
  expect(sent()[0][0]).toBe("/api/v1/pages/%40p1/artifact/data/diary/2026-12-22/photos/show?workspace_id=w")
  expect(JSON.parse(sent()[0][1].body)).toEqual({ version: 4, shown: true })

  rows({ photos: photos(1), photos_shown: true }, { can_show_photos: true })
  rerender(tree())
  answers(() => Response.json({ photos_shown: false }))
  expect(screen.getByText("Klient tento zápis vidí.")).toBeInTheDocument()
  fireEvent.click(screen.getByRole("button", { name: "Skrýt klientovi" }))
  await waitFor(() => expect(sent()).toHaveLength(2))
  expect(JSON.parse(sent()[1][1].body)).toEqual({ version: 4, shown: false })
})

it.each([[409, /Zápis se změnil/], [404, /Zápis se změnil/], [403, /už rozhodovat nemůžete/], [500, /Není jisté/]])("says what a refusal with %i means and reads the rows again", async (status, text) => {
  waiting()
  answers(() => new Response("{}", { status }))
  const { reload } = open({ mayChange: true })
  fireEvent.click(screen.getByRole("button", { name: "Ukázat klientovi" }))
  await waitFor(() => expect(document.querySelector(".app-client [role=alert]")).toHaveTextContent(text))
  expect(reload).toHaveBeenCalledWith({ queryKey: ["artifact-dashboard-data"] })
  expect(state.refused).not.toHaveBeenCalled()
})

it.each([
  ["the answer cannot be read", [photo(1), { ...photo(2), large: null }], 200],
  ["a small copy does not load", [photo(1), photo(2)], 404],
])("does not let the owner show an entry when %s", async (_, list, status) => {
  rows({ photos: list.map(item => item.large ? item : null), photos_shown: false }, { can_show_photos: true })
  state.fetch.mockImplementation(async (url: string) => String(url).includes(digest(102)) ? new Response("{}", { status }) : new Response("jpeg"))
  const { rerender, tree } = open({ mayChange: true })
  expect(await screen.findByText("Fotku se nepodařilo načíst.")).toBeInTheDocument()
  const button = screen.getByRole("button", { name: "Ukázat klientovi" })
  await waitFor(() => expect(button).toHaveAttribute("aria-disabled", "true"))
  expect(button).toHaveAccessibleDescription(/Některou fotku se nepodařilo načíst/)
  fireEvent.click(button)
  expect(sent()).toHaveLength(0)
  // Hiding never waits for a photo.
  rows({ photos: list.map(item => item.large ? item : null), photos_shown: true }, { can_show_photos: true })
  rerender(tree())
  expect(screen.getByRole("button", { name: "Skrýt klientovi" })).toHaveAttribute("aria-disabled", "false")
  // Another photo in its place can be shown again.
  rows({ photos: [photo(1), photo(3)], photos_shown: false }, { can_show_photos: true })
  rerender(tree())
  await waitFor(() => expect(screen.getByRole("button", { name: "Ukázat klientovi" })).toHaveAttribute("aria-disabled", "false"))
})

it("keeps asking the owner about an entry whose last photo is gone", () => {
  rows({ photos_shown: false }, { can_show_photos: true })
  open({ mayChange: true })
  expect(document.querySelector(".app-photos")).toBeNull()
  expect(screen.getByText("Klient tento zápis ještě nevidí.")).toBeInTheDocument()
  expect(screen.getByRole("button", { name: "Ukázat klientovi" })).toHaveAttribute("aria-disabled", "false")
})

it("finds the card of an entry inside a section", () => {
  rows({ photos_shown: false }, { can_show_photos: true })
  open({ block: { type: "section", title: "Deník", source: undefined, fields: undefined, blocks: [{ id: "e", type: "cards", source: { collection: "diary" }, fields: { title: "title" } }] }, mayChange: true })
  expect(screen.getAllByRole("button", { name: "Ukázat klientovi" })).toHaveLength(1)
  expect(screen.queryByText("Klient tyto zápisy ještě nevidí.")).toBeNull()
})

it("asks about an entry without photos on a card that shows none", async () => {
  rows({ photos_shown: false }, { can_show_photos: true })
  answers(() => Response.json({ photos_shown: true }))
  open({ block: {}, mayChange: true })
  expect(screen.getAllByRole("button", { name: "Ukázat klientovi" })).toHaveLength(1)
  fireEvent.click(screen.getByRole("button", { name: "Ukázat klientovi" }))
  await waitFor(() => expect(sent()).toHaveLength(1))
})

const table = { type: "table", title: "Deník", fields: undefined, columns: [{ field: "title", label: "Název" }] }

it("lists entries that have no card, with everything they say, and shows them together", async () => {
  const row = (id: string, version: number, more: object = {}) => ({ id, version, value: { title: `Zápis ${id}`, hidden: "Tajné" }, updated_at: "2026-12-22T00:00:00Z", source_label: "Agent", source_kind: "agent", photos_shown: false, ...more })
  state.data = { pending: false, collections: [{ collection: "diary", code_version: 3, can_show_photos: true, documents: [row("a", 1), row("b", 2), row("c", 3, { photos_shown: true }), row("d", 4, { photos: photos(1) })] }] }
  answers(() => Response.json({ photos_shown: true }))
  open({ block: table, mayChange: true })
  const notice = screen.getByRole("region", { name: "Klient tyto zápisy ještě nevidí." })
  expect([...notice.querySelectorAll("li")].map(item => item.textContent)).toEqual(["a title: Zápis a · hidden: Tajné", "b title: Zápis b · hidden: Tajné"])
  fireEvent.click(screen.getByRole("button", { name: "Ukázat klientovi" }))
  await waitFor(() => expect(sent()).toHaveLength(2))
  expect(sent().map(([, init]) => JSON.parse(init.body))).toEqual([{ version: 1, shown: true }, { version: 2, shown: true }])
})

it("tells nobody but the owner about entries that have no card", () => {
  rows({ photos_shown: false })
  open({ block: table, mayChange: true })
  expect(screen.queryByText(/Klient/)).toBeNull()
})

it("says nothing about clients in an App that has none", () => {
  rows({ photos: photos(1) }, { can_show_photos: true })
  open({ mayChange: true })
  expect(document.querySelector(".app-photos")).not.toBeNull()
  expect(screen.queryByText(/Klient/)).toBeNull()
  expect(screen.queryByRole("button", { name: /klientovi/ })).toBeNull()
})

it("gives the decision to nobody but the owner on the latest version", () => {
  rows({ photos: photos(1), photos_shown: false })
  open({ mayChange: true })
  expect(screen.getByText("Klient tento zápis ještě nevidí.")).toBeInTheDocument()
  expect(screen.queryByRole("button", { name: "Ukázat klientovi" })).toBeNull()
  cleanup()
  waiting()
  open({ mayChange: false })
  expect(screen.queryByText(/Klient/)).toBeNull()
  expect(screen.queryByRole("button", { name: "Ukázat klientovi" })).toBeNull()
})

const pick = (...names: string[]) => fireEvent.change(document.querySelector("input[type=file]")!, { target: { files: names.map(name => new File([name], name, { type: "image/jpeg" })) } })
const added = () => state.fetch.mock.calls.filter(([url]) => String(url).includes("/photos/add"))

it("adds photos to an entry that has none, one request for each", async () => {
  rows({})
  answers(() => Response.json({}))
  const { reload } = open({ mayChange: true })
  // Nobody is told about clients in an App this person does not own.
  expect(await screen.findByRole("button", { name: "Přidat fotky: Výsadba bříz" })).toBeInTheDocument()
  pick("a.jpg", "b.jpg")
  expect(await screen.findByText("Přidané fotky: 2.")).toBeInTheDocument()
  expect(added()).toHaveLength(2)
  const [url, { body }] = added()[0]
  expect(url).toBe("/api/v1/pages/%40p1/artifact/data/diary/2026-12-22/photos/add?workspace_id=w")
  expect([...body.keys()]).toEqual(["change", "file"])
  expect(JSON.parse(body.get("change"))).toEqual({ version: 3, alt: "" })
  expect(reload).toHaveBeenCalledWith({ queryKey: ["artifact-dashboard-data"] })
})

it("says why a photo was not taken and why the rest was not sent", async () => {
  rows({})
  let turn = 0
  answers(() => ++turn === 1 ? Response.json({ code: "photo_damaged" }, { status: 422 }) : Response.json({ code: "entry_photos_full" }, { status: 409 }))
  open({ mayChange: true })
  await screen.findByRole("button", { name: /Přidat fotky/ })
  pick("a.jpg", "b.jpg", "c.jpg")
  expect(await screen.findByText("a.jpg: Fotka je poškozená nebo neúplná.")).toBeInTheDocument()
  expect(await screen.findByText("Nepřidané fotky: 2. Zápis může mít nejvýš 10 fotek.")).toBeInTheDocument()
  expect(added()).toHaveLength(2)
  fireEvent.click(screen.getByRole("button", { name: "Odebrat: a.jpg" }))
  expect(screen.queryByText(/a\.jpg/)).toBeNull()
})

it.each([
  ["the owner of a shown entry", { photos_shown: true }, { can_show_photos: true }, "Klient fotky uvidí hned po nahrání."],
  ["the owner of an entry that never had a photo", {}, { can_show_photos: true }, "Klient fotky uvidí hned po nahrání."],
  ["an editor of an entry that never had a photo, in an App with clients", {}, { has_clients: true }, "Klient bude dál vidět zápis tak, jak je teď. O nových fotkách rozhodne majitel."],
  ["an editor of a shown entry", { photos_shown: true }, {}, "Klient bude dál vidět zápis tak, jak je teď. O nových fotkách rozhodne majitel."],
])("tells %s what the client will see before a photo is chosen", async (_, row, collection, says) => {
  rows(row, collection)
  open({ mayChange: true })
  fireEvent.click(await screen.findByRole("button", { name: /Přidat fotky/ }))
  expect(screen.getByText(says)).toBeInTheDocument()
  expect(screen.getByRole("button", { name: "Vybrat fotky" })).toHaveFocus()
})

it("has no way to add or delete photos for a reader", async () => {
  rows({ photos: photos(1) })
  open()
  fireEvent.click(await screen.findByRole("button", { name: /Zvětšit/ }))
  expect(await screen.findByRole("dialog")).toBeInTheDocument()
  expect(screen.queryByRole("button", { name: "Smazat fotku" })).toBeNull()
  expect(document.querySelector("input[type=file]")).toBeNull()
})

it("deletes a photo only after a question, from the row as it was seen", async () => {
  rows({ photos: photos(2) })
  state.fetch.mockImplementation(async (_url: string, init?: { method?: string }) => init?.method === "DELETE" ? new Response("{}", { status: 409 }) : new Response("jpeg"))
  const { reload } = open({ mayChange: true })
  const deleted = () => state.fetch.mock.calls.filter(([, init]) => init?.method === "DELETE")
  fireEvent.click(await screen.findByRole("button", { name: /Zvětšit: Fotka 2/ }))
  fireEvent.click(await screen.findByRole("button", { name: "Smazat fotku" }))
  expect(screen.getByRole("button", { name: "Nechat" })).toHaveFocus()
  expect(deleted()).toHaveLength(0)
  fireEvent.click(screen.getByRole("button", { name: "Smazat" }))
  expect(await screen.findByText(/Zápis se změnil\. Nic se nesmazalo/)).toBeInTheDocument()
  expect(deleted()[0][0]).toBe(`/api/v1/pages/%40p1/artifact/data/diary/2026-12-22/photos/${digest(2)}?workspace_id=w&row_version=4`)
  expect(reload).toHaveBeenCalled()
})

it("asks before the App is left with photos that are not uploaded", async () => {
  rows({})
  const signals: AbortSignal[] = []
  state.fetch.mockImplementation((_url: string, init: { signal: AbortSignal }) => { signals.push(init.signal); return new Promise(() => {}) })
  open({ mayChange: true })
  await screen.findByRole("button", { name: /Přidat fotky/ })
  const leave = vi.fn()
  expect(navigationAllowed(leave)).toBe(true)
  pick("a.jpg", "b.jpg")
  await waitFor(() => expect(signals).toHaveLength(1))
  state.ask.mockResolvedValueOnce(false)
  expect(navigationAllowed(leave)).toBe(false)
  expect(state.ask.mock.calls[0][0]).toMatchObject({ description: "2 photos are not uploaded yet." })
  await act(async () => {})
  expect(leave).not.toHaveBeenCalled()
  expect(signals[0].aborted).toBe(false)

  state.ask.mockResolvedValueOnce(true)
  expect(navigationAllowed(leave)).toBe(false)
  await waitFor(() => expect(leave).toHaveBeenCalledTimes(1))
  expect(signals[0].aborted).toBe(true)
  // Nothing is left to ask about.
  expect(navigationAllowed(leave)).toBe(true)
})

it("keeps the chosen photos when the App does not show photos, also after its new version opens", async () => {
  rows({})
  let on = false
  answers(() => on ? Response.json({}) : Response.json({ code: "entry_photos_not_shown" }, { status: 409 }))
  const { rerender, tree, reload } = open({ mayChange: true })
  await screen.findByRole("button", { name: /Přidat fotky/ })
  pick("a.jpg", "b.jpg")
  expect(await screen.findByText(/^Nepřidané fotky: 2\. App u těchto zápisů fotky nezobrazuje\./)).toBeInTheDocument()
  expect(added()).toHaveLength(1)
  expect(reload).not.toHaveBeenCalled()
  rerender(tree(false, true))
  expect(screen.queryByRole("button", { name: /Přidat fotky/ })).toBeNull()
  expect(screen.getByText("b.jpg: Neuložila se. Zůstává vybraná.")).toBeInTheDocument()
  on = true
  rerender(tree())
  fireEvent.click(screen.getByRole("button", { name: "Zkusit znovu: a.jpg" }))
  expect(await screen.findByText("Přidané fotky: 2.")).toBeInTheDocument()
})

it("adds nothing on an older version, but still says how the chosen photos end", async () => {
  rows({})
  let arrive = () => {}
  state.fetch.mockImplementation(() => new Promise(done => { arrive = () => done(Response.json({})) }))
  const { rerender, tree } = open({ mayChange: true })
  await screen.findByRole("button", { name: /Přidat fotky/ })
  pick("a.jpg")
  await waitFor(() => expect(added()).toHaveLength(1))
  rerender(tree(true))
  expect(screen.queryByRole("button", { name: /Přidat fotky/ })).toBeNull()
  expect(screen.getByText("Nahráno 0 z 1. Nechte stránku otevřenou.")).toBeInTheDocument()
  act(() => arrive())
  expect(await screen.findByText("Přidané fotky: 1.")).toBeInTheDocument()
})

it("says that the client sees the earlier form, and lets the owner show the new one or hide it all", async () => {
  rows({ photos: photos(1), photos_shown: false, earlier_shown: true }, { can_show_photos: true })
  answers(() => Response.json({ photos_shown: false }))
  open({ mayChange: true })
  expect(screen.getByText(/zatím vidí zápis v podobě/)).toBeInTheDocument()
  expect(screen.getByRole("button", { name: "Ukázat klientovi" })).toBeInTheDocument()
  fireEvent.click(screen.getByRole("button", { name: "Skrýt klientovi" }))
  await waitFor(() => expect(sent()).toHaveLength(1))
  expect(JSON.parse(sent()[0][1].body)).toEqual({ version: 4, shown: false })
})

it("tells the others the same, without a decision", () => {
  rows({ photos_shown: false, earlier_shown: true })
  open({ mayChange: true })
  expect(screen.getByText(/zatím vidí zápis v podobě/)).toBeInTheDocument()
  expect(screen.queryByRole("button", { name: /klientovi/ })).toBeNull()
})
