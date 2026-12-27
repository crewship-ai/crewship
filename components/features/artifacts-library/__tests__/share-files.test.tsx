// Nobody shares files they were not told about.
import { cleanup, fireEvent, render, screen } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { afterEach, expect, it, vi } from "vitest"
import { ShareVersionConfirm } from "../sharing/share-files"

const request = vi.hoisted(() => vi.fn())
vi.mock("@/lib/api-fetch", () => ({ apiFetch: request }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "me" } }, status: "authenticated" }) }))
afterEach(() => { cleanup(); request.mockReset() })

const file = (path: string, size: number) => ({ path, sha256: "a".repeat(64), size, media_type: "application/pdf", inline: true })
const text = (path: string, content = "<h1>x</h1>", media_type = "text/html") => ({ path, content, media_type })
const source = (files: unknown = [text("index.html")], version = 3) => ({ version, entrypoint: "index.html", files })
const answer = (attached_files: unknown, version = 3) => async () => Response.json({ manifest: source(undefined, version), attached_files })
const shared = { ends_private: false, version: 3, latest_version: 3, subjects: [], withheld_crews: false, withheld_can_edit: false, folder_agents: "none", public_links: [], client_links: [], keep_public_links: false, keep_client_links: false }
const ask = () => {
  const onShare = vi.fn(), files = request.getMockImplementation()!
  // Who gets in is asked of the server on its own; these tests are about the files.
  request.mockImplementation((url: string, ...more: unknown[]) => String(url).includes("/artifact/share") ? Promise.resolve(Response.json(shared)) : files(url, ...more))
  render(<QueryClientProvider client={new QueryClient()}>
    <ShareVersionConfirm workspaceId="w" slug="site" base={3} version={3} pending={false} stale={false} onShare={onShare} onCancel={() => {}} />
  </QueryClientProvider>)
  return onShare
}
const share = () => screen.getByRole("button", { name: "Share v3" })

it("names the version's files with their sizes and who can download them", async () => {
  request.mockImplementation(answer([file("docs/plan.pdf", 2048), file("a.pdf", 10), file("b.pdf", 20)]))
  const onShare = ask()
  expect(share()).toBeDisabled()
  expect(await screen.findByText("Includes 3 attached files")).toBeInTheDocument()
  expect(screen.getByText("Everyone who can open this artifact can download them.")).toBeInTheDocument()
  expect(screen.getByText("docs/plan.pdf").closest("li")).toHaveTextContent("2")
  expect(screen.getByText("docs/plan.pdf").closest("details")).toBeNull()
  expect(request.mock.calls.map(call => call[0])).toContain("/api/v1/pages/site/artifact?workspace_id=w&version=3")
  fireEvent.click(share()); fireEvent.click(share())
  expect(onShare.mock.calls).toEqual([[{ base_version: 3, version: 3 }]])
})

it("names the first five files at once and counts the rest", async () => {
  request.mockImplementation(answer(Array.from({ length: 7 }, (_, i) => file(`photo-${i + 1}.jpg`, 10))))
  ask()
  expect(await screen.findByText("and 2 more")).toBeInTheDocument()
  expect(screen.getByText("photo-5.jpg").closest("details")).toBeNull()
  expect(screen.getByText("photo-6.jpg").closest("details")).not.toHaveAttribute("open")
})

it("says what readers can download even when nothing is attached and nothing is live", async () => {
  request.mockImplementation(answer([]))
  ask()
  await vi.waitFor(() => expect(share()).toBeEnabled())
  expect(screen.getByText("Readers can download the entire source of v3, including files the app never opens.")).toBeInTheDocument()
  expect(screen.getByText("1 code file, which can contain data too")).toBeInTheDocument()
  expect(screen.getByText("index.html")).toBeInTheDocument()
  expect(screen.queryByText(/attached|Data and other files|live data/)).toBeNull()
})

it.each([
  ["the server fails", async () => new Response("{}", { status: 500 })],
  ["the list is missing", answer(undefined)],
  ["an entry cannot be read", answer([file("a.pdf", 1), { path: "b.pdf" }])],
  ["it is another version's list", answer([], 2)],
  ["the source is missing", async () => Response.json({ manifest: { version: 3, entrypoint: "index.html" }, attached_files: [] })],
  ["a source file cannot be read", async () => Response.json({ manifest: source([text("index.html"), { path: "ceny.csv" }]), attached_files: [] })],
  ["the file that opens first is not in the list", async () => Response.json({ manifest: source([text("ceny.csv")]), attached_files: [] })],
  ["one file is listed twice", async () => Response.json({ manifest: source([text("index.html"), text("ceny.csv"), text("ceny.csv")]), attached_files: [] })],
])("does not share when %s, until a new try lists the files", async (_, broken) => {
  request.mockImplementation(broken)
  ask()
  expect(await screen.findByRole("alert")).toHaveTextContent("could not be listed")
  expect(share()).toBeDisabled()
  const files = answer([file("a.pdf", 1)])
  request.mockImplementation((url: string) => String(url).includes("/artifact/share") ? Promise.resolve(Response.json(shared)) : files())
  fireEvent.click(screen.getByRole("button", { name: "Try again" }))
  expect(await screen.findByText("Includes 1 attached file")).toBeInTheDocument()
  expect(share()).toBeEnabled()
})

const app = (...more: object[]) => ({ version: 3, entrypoint: "app.json", files: [{ path: "app.json", media_type: "application/json",
  content: `{"schema_version":1,"title":"T","screens":[{"id":"s","title":"S","blocks":[{"id":"h","type":"section","blocks":[{"id":"i","type":"hero","title":"H","image":{"file":"a.png","alt":"A"}},{"id":"j","type":"file","title":"F","file":"b.png"}]}]}]}` }, ...more] })

it("says that an App made of blocks shows live data, and that guests do not get it", async () => {
  const data = { path: "dashboard.json", media_type: "application/json", content: `{"schema_version":1,"collections":["rows"]}` }
  request.mockImplementation(async () => Response.json({ manifest: app(data), attached_files: [] }))
  ask()
  expect(await screen.findByText(/members always see the current numbers.*Guests see v3 without the live data. Data written in the files of v3 reaches guests too/)).toBeInTheDocument()
  expect(share()).toBeEnabled()
})

it("names a picture that is none, and still lets it be shared", async () => {
  const other = (path: string) => ({ ...file(path, 5), media_type: "application/octet-stream", inline: false })
  request.mockImplementation(async () => Response.json({ manifest: app(), attached_files: [other("a.png"), other("b.png")] }))
  ask()
  const notice = (await screen.findByText(/This file is not a picture inside/)).parentElement!
  expect(notice).toHaveTextContent("a.png")
  expect(notice).not.toHaveTextContent("b.png")
  expect(screen.queryByText(/live data/)).toBeNull()
  expect(share()).toBeEnabled()
})

const names = (label: string) => Array.from(screen.getByLabelText(label).querySelectorAll("li"), row => row.textContent)

it("names a data file that the app never opens, apart from the code and the attached files", async () => {
  request.mockImplementation(async () => Response.json({ manifest: source([text("index.html"), text("app.js", "1", "text/javascript"), text("ceny.csv", "zboží;1\n", "text/csv")]), attached_files: [file("plan.pdf", 5)] }))
  ask()
  expect(await screen.findByText("Data and other files (1):")).toBeInTheDocument()
  expect(names("Data and other files of v3")).toEqual(["ceny.csv10 B"])
  expect(screen.getByText("ceny.csv").closest("details")).toBeNull()
  expect(screen.getByText("2 code files, which can contain data too").closest("details")).not.toHaveAttribute("open")
  expect(names("Code files of v3")).toEqual(["index.htmlopens first10 B", "app.js1.0 B"])
  expect(names("Files attached to v3")).toEqual(["plan.pdf5.0 B"])
})

it("lists the version that is shared, not the latest one", async () => {
  request.mockImplementation(async (url: string) => String(url).includes("/artifact/share") ? Response.json({ ...shared, version: 2 })
    : Response.json({ manifest: source(url.includes("version=2") ? [text("index.html"), text("ceny.csv")] : [text("index.html")], url.includes("version=2") ? 2 : 3), attached_files: [] }))
  render(<QueryClientProvider client={new QueryClient()}><ShareVersionConfirm workspaceId="w" slug="site" base={3} version={2} pending={false} stale={false} onShare={() => {}} onCancel={() => {}} /></QueryClientProvider>)
  expect(await screen.findByText(/entire source of v2/)).toBeInTheDocument()
  expect(names("Data and other files of v2")).toHaveLength(1)
})

it("names the files of a presentation in the same way", async () => {
  request.mockImplementation(async () => Response.json({ artifact_kind: "slides", manifest: { version: 3, entrypoint: "slides/intro.html", files: [text("deck.json", "{}"), text("slides/intro.html"), text("notes/ceny.csv")] }, attached_files: [] }))
  ask()
  await screen.findByText("Data and other files (2):")
  expect(names("Data and other files of v3").join()).toMatch(/deck\.json.*notes\/ceny\.csv/)
  expect(names("Code files of v3").join()).toContain("slides/intro.htmlopens first")
})

it("shows characters that could disguise a name", async () => {
  request.mockImplementation(async () => Response.json({ manifest: source([text("index.html"), text("a\u202Evsc.js")]), attached_files: [] }))
  ask()
  expect(await screen.findByText("a\\u{202e}vsc.js")).toBeInTheDocument()
})
