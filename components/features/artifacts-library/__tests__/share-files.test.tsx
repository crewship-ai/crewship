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
const answer = (attached_files: unknown, version = 3) => async () => Response.json({ manifest: { version }, attached_files })
const ask = () => {
  const onShare = vi.fn()
  render(<QueryClientProvider client={new QueryClient()}>
    <ShareVersionConfirm workspaceId="w" slug="site" version={3} pending={false} onShare={onShare} onCancel={() => {}} />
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
  expect(request.mock.calls[0][0]).toBe("/api/v1/pages/site/artifact?workspace_id=w&version=3")
  fireEvent.click(share()); fireEvent.click(share())
  expect(onShare).toHaveBeenCalledTimes(1)
})

it("names the first five files at once and counts the rest", async () => {
  request.mockImplementation(answer(Array.from({ length: 7 }, (_, i) => file(`photo-${i + 1}.jpg`, 10))))
  ask()
  expect(await screen.findByText("and 2 more")).toBeInTheDocument()
  expect(screen.getByText("photo-5.jpg").closest("details")).toBeNull()
  expect(screen.getByText("photo-6.jpg").closest("details")).not.toHaveAttribute("open")
})

it("says nothing about files when the version has none", async () => {
  request.mockImplementation(answer([]))
  ask()
  await vi.waitFor(() => expect(share()).toBeEnabled())
  expect(screen.queryByText(/attached/)).toBeNull()
})

it.each([
  ["the server fails", async () => new Response("{}", { status: 500 })],
  ["the list is missing", answer(undefined)],
  ["an entry cannot be read", answer([file("a.pdf", 1), { path: "b.pdf" }])],
  ["it is another version's list", answer([], 2)],
])("does not share when %s, until a new try lists the files", async (_, broken) => {
  request.mockImplementation(broken)
  ask()
  expect(await screen.findByRole("alert")).toHaveTextContent("could not be listed")
  expect(share()).toBeDisabled()
  request.mockImplementation(answer([file("a.pdf", 1)]))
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
  expect(await screen.findByText(/members always see the current numbers.*Guests see v3 without its data/)).toBeInTheDocument()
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

it.each([[true, "This artifact stops being private. Everyone with access"], [null, "If this artifact is private, it stops being private. Everyone with access"], [false, null]])("says that sharing ends the privacy (private: %s)", async (audience, text) => {
  const files = answer([])
  request.mockImplementation((url: string) => String(url).includes("/artifact?") ? files() : Promise.resolve(Response.json(audience === null ? {} : { private_audience: audience })))
  ask()
  await vi.waitFor(() => expect(share()).toBeEnabled())
  const said = document.querySelector("[data-share-ends-private]")
  if (text) expect(said).toHaveTextContent(text)
  else expect(said).toBeNull()
})
it("waits until it is known whether the artifact is private", async () => {
  const files = answer([]); let say!: (value: Response) => void
  request.mockImplementation((url: string) => String(url).includes("/artifact?") ? files() : new Promise<Response>(resolve => { say = resolve }))
  ask()
  await vi.waitFor(() => expect(screen.queryByText(/Checking for attached files/)).toBeNull())
  expect(share()).toBeDisabled()
  say(Response.json({ private_audience: false }))
  await vi.waitFor(() => expect(share()).toBeEnabled())
})
