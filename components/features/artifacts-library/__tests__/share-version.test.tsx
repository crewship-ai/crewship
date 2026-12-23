import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { afterEach, expect, it, vi } from "vitest"

const api = vi.hoisted(() => ({ share: vi.fn() }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "me" } }, status: "authenticated" }) }))
vi.mock("@/components/features/chat/artifact-context/projects/client", async original => ({ ...await original<object>(), shareArtifactVersion: api.share }))
vi.mock("../sharing/share-files", () => ({ ShareVersionConfirm: ({ version, onShare }: { version: number; onShare: () => void }) => <div role="group" aria-label={`Share v${version} with readers?`}><p>added.csv</p><button type="button" onClick={onShare}>Confirm</button></div> }))

import { ArtifactRequestError } from "@/components/features/chat/artifact-context/projects/client"
import { artifactProjectKeys } from "@/components/features/chat/artifact-context/projects/use-artifact-project-data"
import { ShareVersion } from "../sharing/share-version"

afterEach(() => { cleanup(); api.share.mockReset() })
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
