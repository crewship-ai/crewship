import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { QueryClient, QueryClientProvider, QueryObserver } from "@tanstack/react-query"
import { afterEach, expect, it, vi } from "vitest"

const api = vi.hoisted(() => ({ share: vi.fn(), fetch: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: api.fetch }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "me" } }, status: "authenticated" }) }))
vi.mock("@/components/features/chat/artifact-context/projects/client", async original => ({ ...await original<object>(), shareArtifactVersion: api.share }))
vi.mock("../sharing/share-files", () => ({ ShareVersionConfirm: ({ base, version, stale, onShare }: { base: number; version: number; stale: boolean; onShare: (body: object) => void }) => <div role="group" aria-label={`Share v${version} with readers?`}><p>added.csv</p>{stale && <p>New list</p>}<button type="button" onClick={() => onShare({ base_version: base, version })}>Confirm</button></div> }))

import { ArtifactRequestError } from "@/components/features/chat/artifact-context/projects/client"
import { artifactProjectKeys } from "@/components/features/chat/artifact-context/projects/use-artifact-project-data"
import { ShareVersion } from "../sharing/share-version"

afterEach(() => { cleanup(); api.share.mockReset(); api.fetch.mockReset() })
const mount = (versions = { latest: 5, shared: 3, shown: 5 }, client = new QueryClient()) => render(<QueryClientProvider client={client}><ShareVersion workspaceId="w" slug="@p1" versions={versions} /></QueryClientProvider>)

it("says what readers see and shows the added files before a newer version is shared", async () => {
  api.share.mockResolvedValue({ shared_version: 5 })
  mount()
  expect(screen.getByText("Readers see v3, latest is v5.")).toBeInTheDocument()
  fireEvent.click(screen.getByRole("button", { name: "Share v5…" }))
  expect(screen.getByText("added.csv")).toBeInTheDocument()
  expect(api.share).not.toHaveBeenCalled()
  fireEvent.click(screen.getByRole("button", { name: "Confirm" }))
  await waitFor(() => expect(api.share).toHaveBeenCalledWith("w", "@p1", { base_version: 5, version: 5 }))
})

it("refreshes the open artifact, whichever name it was opened under", async () => {
  api.share.mockResolvedValue({ shared_version: 5 })
  const client = new QueryClient(), open = artifactProjectKeys.snapshot("w", "me", "launch")
  client.setQueryData(open, { shared_version: 3 })
  mount(undefined, client)
  fireEvent.click(screen.getByRole("button", { name: "Share v5…" }))
  fireEvent.click(screen.getByRole("button", { name: "Confirm" }))
  await waitFor(() => expect(client.getQueryState(open)?.isInvalidated).toBe(true))
})

it("offers nothing when readers already see the latest", () => {
  mount({ latest: 5, shared: 5, shown: 5 })
  expect(screen.getByText("Readers see v5, the latest version.")).toBeInTheDocument()
  expect(screen.queryByRole("button")).toBeNull()
})

it("names the files an App misses instead of blaming a newer version", async () => {
  api.share.mockRejectedValue(new ArtifactRequestError(409, "app_files_missing", "This version shows files that are not attached to it: photos/a.jpg."))
  mount()
  fireEvent.click(screen.getByRole("button", { name: "Share v5…" }))
  fireEvent.click(screen.getByRole("button", { name: "Confirm" }))
  expect(await screen.findByRole("alert")).toHaveTextContent("not attached to it: photos/a.jpg")
})

it("keeps the question open with the new list when who gets in changed", async () => {
  api.share.mockRejectedValue(new ArtifactRequestError(409, "stale_review", "Changed"))
  mount()
  fireEvent.click(screen.getByRole("button", { name: "Share v5…" }))
  fireEvent.click(screen.getByRole("button", { name: "Confirm" }))
  expect(await screen.findByText("New list")).toBeInTheDocument()
  expect(screen.queryByRole("alert")).toBeNull()
})

it("offers only the version on screen while the latest one waits behind it", () => {
  const names = () => screen.getAllByRole("button").map(button => button.textContent)
  const versions = { latest: 5, shared: 3, shown: 4 }
  mount({ ...versions, waiting: true } as typeof versions)
  expect(names()).toEqual(["Share v4…"])
  cleanup()
  mount(versions)
  expect(names()).toEqual(["Share v5…", "Share v4…"])
})

it.each([0, 200, 408, 502])("checks what readers see after an unconfirmed share (%s)", async status => {
  if (status === 200) {
    const client = await vi.importActual<typeof import("@/components/features/chat/artifact-context/projects/client")>("@/components/features/chat/artifact-context/projects/client")
    api.share.mockImplementation(client.shareArtifactVersion)
    const body = new ReadableStream<Uint8Array>({
      pull(controller) { controller.error(new TypeError("Connection lost after headers")) },
    }, { highWaterMark: 0 })
    api.fetch.mockResolvedValue(new Response(body, { status }))
  } else {
    api.share.mockRejectedValue(new ArtifactRequestError(status, "unavailable", "No response"))
  }
  const client = new QueryClient()
  const open = artifactProjectKeys.snapshot("w", "me", "launch")
  client.setQueryData(open, { shared_version: 3 })
  client.setQueryData(["pages", "w"], [])
  const read = vi.fn(async () => ({ shared_version: 4 }))
  const observer = new QueryObserver(client, { queryKey: open, queryFn: read, staleTime: Infinity })
  const unsubscribe = observer.subscribe(() => {})
  const versions = { latest: 5, shared: 3, shown: 4, waiting: true }
  mount(versions, client)
  fireEvent.click(screen.getByRole("button", { name: "Share v4…" }))
  fireEvent.click(screen.getByRole("button", { name: "Confirm" }))
  expect(await screen.findByRole("alert")).toHaveTextContent(/couldn’t confirm/i)
  unsubscribe()
  expect(read).toHaveBeenCalledTimes(1)
  expect(client.getQueryData(open)).toEqual({ shared_version: 4 })
  expect(client.getQueryState(["pages", "w"])?.isInvalidated).toBe(true)
  expect(api.share).toHaveBeenCalledTimes(1)
  if (status === 200) {
    expect(api.fetch.mock.calls.filter(call => String(call[0]).includes("/artifact"))).toHaveLength(1)
    await expect(api.share.mock.results[0].value).rejects.toMatchObject({ status: 200, code: "invalid" })
  }
})

it("keeps a definite conflict for review without refreshing the snapshot", async () => {
  api.share.mockRejectedValue(new ArtifactRequestError(409, "artifact_version_conflict", "Conflict"))
  const client = new QueryClient()
  const open = artifactProjectKeys.snapshot("w", "me", "launch")
  client.setQueryData(open, { shared_version: 3 })
  mount(undefined, client)
  fireEvent.click(screen.getByRole("button", { name: "Share v5…" }))
  fireEvent.click(screen.getByRole("button", { name: "Confirm" }))
  expect(await screen.findByRole("alert")).toHaveTextContent("Nothing was shared")
  expect(client.getQueryState(open)?.isInvalidated).toBe(false)
})

it("offers the version already marked as shared again while the artifact is private, and says nobody else opens it", async () => {
  api.fetch.mockImplementation(async () => Response.json({ private_audience: true }))
  mount({ latest: 5, shared: 5, shown: 5 })
  expect(await screen.findByRole("button", { name: "Share v5…" })).toBeInTheDocument()
  expect(screen.getByText("v5 is marked as shared, but the artifact is private, so readers can’t open it.")).toBeInTheDocument()
})

it("offers nothing for the shared version once the server says that the artifact is not private", async () => {
  api.fetch.mockImplementation(async () => Response.json({ private_audience: false }))
  const client = new QueryClient()
  mount({ latest: 5, shared: 5, shown: 5 }, client)
  await waitFor(() => expect(client.getQueryData(["pages", "w", "private-audience", "me", "@p1"])).toBe(false))
  expect(screen.getByText("Readers see v5, the latest version.")).toBeInTheDocument()
  expect(screen.queryByRole("button")).toBeNull()
})
