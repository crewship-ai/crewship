import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { afterEach, beforeEach, expect, it, vi } from "vitest"

const state = vi.hoisted(() => ({ data: {} as object, fetch: vi.fn(), proposals: {} as object, answer: 200, refused: vi.fn() }))
vi.mock("next/navigation", () => ({ useRouter: () => ({ push: vi.fn() }) }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "me" } }, status: "authenticated" }) }))
vi.mock("@/components/features/chat/artifact-context/projects/use-artifact-dashboard-data", () => ({ useArtifactDashboardData: () => state.data }))
vi.mock("@/lib/api-fetch", async original => ({ ...await original<object>(), apiFetch: state.fetch }))

import { checkApp } from "@/lib/pages/app-kit/check"
import { parseDashboardCollection } from "@/lib/pages/artifact-dashboard"
import { parseProposals } from "@/lib/pages/artifact-proposals"
import AppKitView from "../app-kit-view"

const digest = (n: number) => n.toString(16).padStart(64, "0")
const photo = (n: number, alt: string) => ({ alt, media_type: "image/jpeg", large: { sha256: digest(n), width: 2048, height: 1536 }, small: { sha256: digest(n + 100), width: 480, height: 360 } })
const text = (over: object = {}) => ({ id: "aep_text", collection: "diary", document: "2026-12-22", kind: "text", value: { title: "Nový text" }, proposed_at: "2026-12-22T00:00:00Z", stale: false, can_accept: true, can_show: true, ...over })
const picture = (n: number, over: object = {}) => ({ id: `aep_${n}`, collection: "diary", document: "2026-12-22", kind: "photo", photo: photo(n, `Fotka ${n}`), proposed_at: "2026-12-22T00:00:00Z", stale: false, can_accept: false, can_show: true, ...over })
const row = (id: string, over: object = {}) => ({ id, version: 4, value: { title: `Zápis ${id}` }, updated_at: "2026-12-22T00:00:00Z", source_label: "Agent", source_kind: "agent", ...over })
const rows = (...documents: object[]) => { state.data = { pending: false, collections: [{ collection: "diary", code_version: 3, can_show_photos: true, has_clients: true, documents }] } }

const cards = { type: "cards", photos: true, fields: { title: "title" } }
const queries = new QueryClient()
function tree(block: object) {
  const files = [
    { path: "app.json", media_type: "application/json", content: JSON.stringify({ schema_version: 1, title: "T", lang: "cs", screens: [{ id: "s", title: "S", blocks: [{ id: "d", source: { collection: "diary" }, ...block }] }] }) },
    { path: "dashboard.json", media_type: "application/json", content: `{"schema_version":1,"collections":["diary"]}` },
  ]
  return <QueryClientProvider client={queries}><AppKitView check={checkApp(files)} pageId="p1" files={files} screen="" onScreen={() => {}} access={{ forms: "open", remove: true }}
    source={{ workspaceId: "w", slug: "@p1", version: 3, files: [], onRefused: state.refused }} /></QueryClientProvider>
}
const open = (block: object = cards) => { queries.clear(); return render(tree(block)) }
const sent = () => state.fetch.mock.calls.filter(([, init]) => init?.method === "POST").map(([url, init]) => [String(url), JSON.parse(init.body)])
const box = (name: string | RegExp) => screen.findByRole("region", { name })

beforeEach(() => {
  rows(row("2026-12-22")); state.answer = 200
  state.fetch.mockReset().mockImplementation(async (url: string, init?: RequestInit) => {
    if (init?.method === "POST") return new Response(state.answer === 200 ? JSON.stringify(url.includes("/proposals/") ? { decided: true } : url.includes("/data/diary/show") ? { shown: JSON.parse(String(init.body)).shown } : { photos_shown: JSON.parse(String(init.body)).shown }) : `{"code":"x"}`, { status: state.answer })
    if (url.includes("/photos/")) return new Response("jpeg")
    return new Response(JSON.stringify(state.proposals))
  })
  vi.stubGlobal("IntersectionObserver", undefined)
  vi.stubGlobal("URL", Object.assign(URL, { createObjectURL: vi.fn(() => "blob:photo"), revokeObjectURL: vi.fn() }))
})
afterEach(() => { cleanup(); vi.unstubAllGlobals() })

it("lets the owner decide about one photo and leaves the others", async () => {
  state.proposals = { can_decide: true, proposals: [text(), picture(1), picture(2)] }
  open()
  const list = await box("Čeká na vás: 3")
  expect(within(list).getByText("title: Nový text")).toBeInTheDocument()
  const show = within(list).getByRole("button", { name: "Ukázat klientovi: 2026-12-22, Fotka 2" })
  // Not before the photo is on screen.
  expect(show).toHaveAttribute("aria-disabled", "true")
  fireEvent.click(show)
  expect(sent()).toEqual([])
  fireEvent.load(await within(list).findByAltText("Fotka 2"))
  expect(within(list).getByRole("button", { name: "Ukázat klientovi: 2026-12-22, Fotka 1" })).toHaveAttribute("aria-disabled", "true")
  state.proposals = { can_decide: true, proposals: [text(), picture(1)] }
  fireEvent.click(show)
  expect(await box("Čeká na vás: 2")).toBeInTheDocument()
  expect(sent()).toEqual([["/api/v1/pages/%40p1/artifact/proposals/aep_2?workspace_id=w", { decision: "show" }]])
  // The bytes come from the proposal, not from the row.
  expect(state.fetch.mock.calls.map(([url]) => String(url)).filter(url => url.includes("/photos/"))).toContain(`/api/v1/pages/%40p1/artifact/proposals/aep_2/photos/${digest(102)}?workspace_id=w&version=3`)
})

it("offers only the decisions that are open and has none about all of them", async () => {
  state.proposals = { can_decide: true, proposals: [text({ can_show: false }), picture(1), text({ id: "aep_old", document: "2026-12-20", stale: true, can_accept: false, can_show: false })] }
  open()
  const items = within(await box("Čeká na vás: 3")).getAllByRole("listitem")
  const names = (item: HTMLElement) => within(item).getAllByRole("button").map(button => button.textContent).filter(Boolean)
  expect(items.map(names)).toEqual([["Přijmout pro tým", "Zahodit"], ["Ukázat klientovi", "Zahodit"], ["Zahodit"]])
  expect(within(items[0]).getByText(/Klient tento zápis nevidí/)).toBeInTheDocument()
  expect(within(items[2]).getByText(/od té doby změnil/)).toBeInTheDocument()
  fireEvent.click(within(items[0]).getByRole("button", { name: /Přijmout/ }))
  await waitFor(() => expect(sent()).toEqual([[expect.stringContaining("/aep_text?"), { decision: "accept" }]]))
})

it.each([[409, /Mezitím/], [403, /nemůžete/], [500, /Není jisté/]])("on %i says that it was not saved", async (status, said) => {
  state.proposals = { can_decide: true, proposals: [text()] }; state.answer = status
  open()
  fireEvent.click(await screen.findByRole("button", { name: /Zahodit/ }))
  expect(await screen.findByText(said)).toBeInTheDocument()
})

it("only shows somebody else what came from their agent", async () => {
  state.proposals = { can_decide: false, proposals: [text({ can_accept: false, can_show: false })] }
  open()
  const list = await box("Čeká na majitele: 1")
  expect(within(list).getByText("title: Nový text")).toBeInTheDocument()
  expect(within(list).queryByRole("button")).toBeNull()
})

it("lists a few and the rest on request", async () => {
  state.proposals = { can_decide: true, proposals: Array.from({ length: 7 }, (_, n) => text({ id: `aep_${n}`, document: `2026-12-0${n + 1}` })) }
  open()
  const list = await box("Čeká na vás: 7")
  expect(within(list).getAllByRole("listitem")).toHaveLength(5)
  fireEvent.click(within(list).getByRole("button", { name: "Zobrazit vše (7)" }))
  expect(within(list).getAllByRole("listitem")).toHaveLength(7)
})

it("says nothing where nothing waits, or the server does not know", async () => {
  for (const answer of [{ can_decide: true, proposals: [] }, { error: "not found" }]) {
    state.proposals = answer
    open()
    await waitFor(() => expect(state.fetch).toHaveBeenCalled())
    expect(screen.queryByText(/Čeká na/)).toBeNull()
    cleanup(); state.fetch.mockClear()
  }
})

it("counts older entries and decides about each on its own", async () => {
  state.proposals = { can_decide: true, proposals: [] }
  rows(row("2026-12-01", { photos_shown: false, older_waiting: true }), row("2026-12-02", { photos_shown: false, older_waiting: true }), row("2026-12-03", { photos_shown: false }))
  open()
  const list = await box("Starší zápisy k rozhodnutí: 2")
  expect(within(list).queryByRole("listitem")).toBeNull()
  fireEvent.click(within(list).getByRole("button"))
  const items = within(list).getAllByRole("listitem")
  expect(items).toHaveLength(2)
  fireEvent.click(within(items[1]).getByRole("button", { name: "Nechat skryté" }))
  await waitFor(() => expect(sent()).toEqual([[expect.stringContaining("/data/diary/2026-12-02/photos/show?"), { version: 4, shown: false }]]))
})

it("says that the App has no place for it and lets the owner discard it", async () => {
  state.proposals = { can_decide: true, proposals: [text({ can_accept: false, can_show: false, no_place: true }), text({ id: "aep_other" })] }
  open()
  const [item, other] = within(await box("Čeká na vás: 2")).getAllByRole("listitem")
  expect(within(item).getByText(/už pro to není místo/)).toBeInTheDocument()
  expect(within(item).getAllByRole("button").map(button => button.textContent)).toEqual(["Zahodit"])
  expect(within(other).queryByText(/není místo/)).toBeNull()
})

it("reaches every older entry of a table without deciding about the others", async () => {
  state.proposals = { can_decide: true, proposals: [] }
  const day = (n: number) => `2026-11-${String(n + 1).padStart(2, "0")}`
  rows(...Array.from({ length: 21 }, (_, n) => row(day(n), { photos_shown: false, older_waiting: true })), row("2026-12-03", { photos_shown: false }))
  open({ type: "table", columns: [{ field: "title", label: "Název" }] })
  const list = await box("Starší zápisy k rozhodnutí: 21")
  // Only the row that waits for another reason is shown together with others.
  expect(within(await box("Klient tyto zápisy ještě nevidí.")).getAllByRole("listitem")).toHaveLength(1)
  fireEvent.click(within(list).getByRole("button"))
  expect(within(list).getAllByRole("listitem")).toHaveLength(20)
  fireEvent.click(within(list).getByRole("button", { name: "Zobrazit další" }))
  const last = within(list).getAllByRole("listitem")[20]
  expect(within(last).getByText(day(20))).toBeInTheDocument()
  expect(within(last).getByRole("button", { name: "Ukázat klientovi" })).toBeInTheDocument()
  fireEvent.click(within(last).getByRole("button", { name: "Nechat skryté" }))
  await waitFor(() => expect(sent()).toEqual([[expect.stringContaining(`/data/diary/${day(20)}/photos/show?`), { version: 4, shown: false }]]))
})

it("refuses an answer it cannot read, and never offers a photo it could not", () => {
  expect(parseProposals({ can_decide: true, proposals: [{ ...text(), id: "../x" }] })).toBeNull()
  expect(parseProposals({ can_decide: true, proposals: [{ ...text(), value: "x" }] })).toBeNull()
  expect(parseProposals({ can_decide: true, proposals: [picture(1, { photo: { alt: "x" }, can_accept: true })] })?.proposals[0]).toMatchObject({ content: { photo: null }, can_accept: false, can_show: false })
})

const chart = { type: "chart", title: "Práce", kind: "bar", label: "title", series: [{ field: "hours", name: "Hodiny" }] }
const set = (over: object, ...documents: object[]) => { rows(...documents); Object.assign((state.data as { collections: object[] }).collections[0], { waiting_set: { digest: digest(9), waiting: documents.length, hidden: false, earlier_shown: true, ...over } }) }
const many = Array.from({ length: 12 }, (_, n) => row(`r${n + 10}`, { photos_shown: false }))

it("shows the data of a chart as a whole, with the rows the owner decides about", async () => {
  state.proposals = { can_decide: true, proposals: [] }
  set({}, row("same", { photos_shown: true }), row("private", { photos_shown: false, kept_hidden: true }), ...many)
  open(chart)
  const list = await box("Čeká na vás: Práce")
  expect(within(list).getByText(/zatím vidí data/)).toBeInTheDocument()
  expect(within(list).getByText("Změněné nebo nové řádky: 12")).toBeInTheDocument()
  expect(within(list).getAllByRole("listitem")).toHaveLength(10)
  expect(within(list).getByText("title: Zápis r10")).toBeInTheDocument()
  fireEvent.click(within(list).getByRole("button", { name: "Zobrazit další" }))
  expect(within(list).getAllByRole("listitem")).toHaveLength(12)
  // No row of it is offered by itself.
  expect(screen.queryByText("Klient tyto zápisy ještě nevidí.")).toBeNull()
  const show = within(list).getByRole("button", { name: "Ukázat vše klientovi" })
  fireEvent.click(show)
  expect(sent()).toEqual([])
  const confirm = within(list).getByRole("button", { name: "Ukázat" })
  expect(confirm).toHaveFocus()
  expect(confirm).toHaveAccessibleDescription("Ukázat tato data klientovi? Změněné nebo nové řádky: 12.")
  fireEvent.click(confirm); fireEvent.click(confirm)
  await waitFor(() => expect(within(list).getByRole("button", { name: "Ukázat vše klientovi" })).toHaveAttribute("aria-disabled", "false"))
  fireEvent.click(within(list).getByRole("button", { name: "Skrýt vše klientovi" }))
  await waitFor(() => expect(sent()).toEqual([true, false].map(shown => ["/api/v1/pages/%40p1/artifact/data/diary/show?workspace_id=w", { digest: digest(9), shown }])))
})

it("does not show a chart that is being refreshed, but hides it", async () => {
  state.proposals = { can_decide: true, proposals: [] }
  set({ refresh: "running" }, ...many)
  open(chart)
  const list = await box("Čeká na vás: Práce")
  const show = within(list).getByRole("button", { name: "Ukázat vše klientovi" })
  expect(show).toHaveAttribute("aria-disabled", "true")
  fireEvent.click(show)
  expect(sent()).toEqual([])
  expect(within(list).getByText(/právě obnovují/)).toBeInTheDocument()
  fireEvent.click(within(list).getByRole("button", { name: "Skrýt vše klientovi" }))
  await waitFor(() => expect(sent()).toHaveLength(1))
})

it("says that a chart is hidden or may be incomplete, and why nothing was saved", async () => {
  state.proposals = { can_decide: true, proposals: [] }; state.answer = 409
  set({ hidden: true, earlier_shown: false, refresh: "failed" }, ...many)
  open(chart)
  const list = await box("Čeká na vás: Práce")
  expect(within(list).getByText(/jste klientovi skryli\. Poslední obnova se nedokončila/)).toBeInTheDocument()
  expect(within(list).queryByRole("button", { name: "Skrýt vše klientovi" })).toBeNull()
  fireEvent.click(within(list).getByRole("button", { name: "Ukázat vše klientovi" }))
  expect(within(list).getByRole("button", { name: "Ukázat" })).toHaveAccessibleDescription(/řádky: 12\. Poslední obnova se nedokončila\. Data můžou být neúplná\./)
  fireEvent.click(within(list).getByRole("button", { name: "Ukázat" }))
  expect(await within(list).findByText("Data se změnila. Prohlédněte si je a potvrďte znovu.")).toBeInTheDocument()
})

it("offers no row of such data on a card either", async () => {
  state.proposals = { can_decide: true, proposals: [] }
  set({}, row("2026-12-22", { photos_shown: false }))
  open()
  await box("Čeká na vás: diary")
  expect(screen.queryByRole("button", { name: "Ukázat klientovi" })).toBeNull()
})

it("reads what waits as a whole from the answer of the server", () => {
  const read = (over: object) => parseDashboardCollection({ collection: "diary", code_version: 3, documents: [row("a", { photos_shown: false, earlier_shown: true, kept_hidden: true })], ...over }, "diary", 3)
  expect(read({ waiting_set: { digest: "d", waiting: 1, hidden: false, earlier_shown: true, refresh: "failed", other: 1 } })).toMatchObject({ documents: [{ earlier_shown: true, kept_hidden: true }], waiting_set: { digest: "d", waiting: 1, hidden: false, earlier_shown: true, refresh: "failed" } })
  expect(read({})).not.toHaveProperty("waiting_set")
})

it("asks again when the data has changed under the question", async () => {
  state.proposals = { can_decide: true, proposals: [] }
  set({}, ...many)
  const { rerender } = open(chart)
  const list = await box("Čeká na vás: Práce")
  fireEvent.click(within(list).getByRole("button", { name: "Ukázat vše klientovi" }))
  fireEvent.click(within(list).getByRole("button", { name: "Zrušit" }))
  fireEvent.click(within(list).getByRole("button", { name: "Ukázat vše klientovi" }))
  expect(within(list).getByRole("button", { name: "Ukázat" })).toBeInTheDocument()
  set({ digest: digest(10) }, ...many)
  rerender(tree(chart))
  expect(within(await box("Čeká na vás: Práce")).queryByRole("button", { name: "Ukázat" })).toBeNull()
  expect(sent()).toEqual([])
})
