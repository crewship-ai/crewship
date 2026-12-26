import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { apiFetch } from "@/lib/api-fetch"
import { RoutinesLayout } from "../routines-layout"

vi.mock("next/navigation", () => ({
  useSearchParams: () => new URLSearchParams(window.location.search),
  usePathname: () => "/routines",
  useRouter: () => ({ push: vi.fn(), replace: vi.fn() }),
}))
vi.mock("@/hooks/use-abilities", () => ({ useAbilities: () => ({ role: "MANAGER", capabilities: [], loading: false }) }))
vi.mock("@/hooks/use-realtime", () => ({ useRealtimeEvent: () => {}, useRealtimeEventSafe: () => {} }))
vi.mock("@/lib/api-fetch", async (original) => ({ ...await original<typeof import("@/lib/api-fetch")>(), apiFetch: vi.fn() }))

const routine = { id: "p1", slug: "daily", name: "Daily", description: "Original", definition: {}, definition_hash: "original", head_version: 1, status: "active" }
const save = vi.fn<(description: string) => Promise<Response>>()
const refresh = vi.fn<() => Promise<void | Response>>()

beforeEach(() => {
  vi.stubGlobal("matchMedia", () => ({ matches: false, addEventListener() {}, removeEventListener() {} }))
  window.history.replaceState(null, "", "/routines?slug=daily&tab=settings")
  save.mockReset()
  refresh.mockReset()
  let current = routine
  vi.mocked(apiFetch).mockImplementation(async (url, init) => {
    const path = String(url).split("?")[0]
    if (path.endsWith("/pipelines/save") && init?.method === "POST") {
      const { description } = JSON.parse(String(init.body))
      const response = await save(description)
      if (response.ok) current = { ...routine, description, definition_hash: "saved" }
      return response
    }
    if (path.endsWith("/other/pipelines/daily")) return Response.json({}, { status: 503 })
    if (path.endsWith("/pipelines/daily")) {
      if (current !== routine) {
        const failure = await refresh()
        if (failure) return failure
      }
      return Response.json(current)
    }
    if (path.endsWith("/pipelines/daily/draft")) return Response.json({ slug: "daily", revision: 0, document: {} })
    if (path.endsWith("/pipelines")) return Response.json([routine])
    return Response.json([])
  })
})
afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  window.history.replaceState(null, "", "/")
})

async function editAndGoBack() {
  render(<RoutinesLayout workspaceId="ws" />)
  const purpose = await screen.findByLabelText("Purpose")
  await waitFor(() => expect(purpose).toBeEnabled())
  fireEvent.change(purpose, { target: { value: "Edited" } })
  fireEvent.click(screen.getByRole("button", { name: "Back to Routines" }))
  return within(screen.getByRole("alertdialog"))
}

it("returns directly to the list when there are no edits", async () => {
  render(<RoutinesLayout workspaceId="ws" />)
  await screen.findByLabelText("Purpose")
  fireEvent.click(screen.getByRole("button", { name: "Back to Routines" }))
  expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument()
  expect(window.location.search).not.toContain("slug=")
  expect(save).not.toHaveBeenCalled()
})

it.each(["Stay", "Discard"])("%s on panel Back respects the pending routine edit", async (choice) => {
  const dialog = await editAndGoBack()
  fireEvent.click(dialog.getByRole("button", { name: choice }))
  expect(save).not.toHaveBeenCalled()
  if (choice === "Stay") {
    expect(window.location.search).toContain("slug=daily")
    expect(screen.getByLabelText("Purpose")).toHaveValue("Edited")
  } else {
    expect(window.location.search).not.toContain("slug=")
  }
})

it.each([true, false])("panel Back waits for Save and leave (success: %s)", async (success) => {
  let finish!: (response: Response) => void
  let refreshed!: () => void
  refresh.mockReturnValue(new Promise<void>((resolve) => { refreshed = resolve }))
  save.mockReturnValue(new Promise<Response>((resolve) => { finish = resolve }))
  const dialog = await editAndGoBack()
  fireEvent.click(dialog.getByRole("button", { name: "Save and leave" }))
  await waitFor(() => expect(save).toHaveBeenCalledTimes(1))
  expect(window.location.search).toContain("slug=daily")
  expect(save).toHaveBeenCalledWith("Edited")
  await act(async () => finish(success ? Response.json({}) : Response.json({ error: "Save refused" }, { status: 409 })))
  if (success) {
    expect(refresh).toHaveBeenCalledTimes(1)
    expect(window.location.search).toContain("slug=daily")
    await act(async () => refreshed())
    await waitFor(() => expect(window.location.search).not.toContain("slug="))
  } else {
    expect(refresh).not.toHaveBeenCalled()
    expect(window.location.search).toContain("slug=daily")
    expect(screen.getByLabelText("Purpose")).toHaveValue("Edited")
  }
})

it.each(["clean", "edited", "reverted", "delayed success"])("preserves the editor across a post-save refresh: %s", async (scenario) => {
  let finish!: (response?: Response) => void
  refresh.mockReturnValueOnce(new Promise<void | Response>((resolve) => { finish = resolve }))
  save.mockResolvedValue(Response.json({}, { status: 201 }))
  const dialog = await editAndGoBack()
  fireEvent.click(dialog.getByRole("button", { name: "Save and leave" }))
  await waitFor(() => expect(refresh).toHaveBeenCalledTimes(1))
  const value = scenario === "reverted" ? "Original" : scenario === "clean" ? "Edited" : "Newer"
  if (scenario !== "clean") fireEvent.change(screen.getByLabelText("Purpose"), { target: { value } })
  if (scenario === "delayed success") {
    await act(async () => finish())
  } else {
    await act(async () => finish(Response.json({}, { status: 503 })))
    expect(screen.getByText(/Changes saved, but the routine could not be refreshed/)).toBeVisible()
    expect(screen.getByLabelText("Purpose")).toHaveValue(value)
    fireEvent.click(screen.getByRole("button", { name: "Retry" }))
    await waitFor(() => expect(refresh).toHaveBeenCalledTimes(2))
    await waitFor(() => expect(screen.queryByText(/Changes saved, but/)).toBeNull())
  }
  expect(window.location.search).toContain("slug=daily")
  expect(screen.getByLabelText("Purpose")).toHaveValue(value)
  expect(save).toHaveBeenCalledTimes(1)
  fireEvent.click(screen.getByRole("button", { name: "Back to Routines" }))
  if (scenario === "clean") expect(window.location.search).not.toContain("slug=")
  else expect(screen.getByRole("alertdialog")).toBeVisible()
})

it("removes the editor when access is revoked after saving", async () => {
  save.mockResolvedValue(Response.json({}))
  refresh.mockResolvedValue(Response.json({}, { status: 403 }))
  const dialog = await editAndGoBack()
  fireEvent.click(dialog.getByRole("button", { name: "Save and leave" }))
  expect(await screen.findByText(/You can’t open this routine/)).toBeVisible()
  expect(screen.queryByLabelText("Purpose")).toBeNull()
  expect(screen.queryByText(/Changes saved, but/)).toBeNull()
  expect(save).toHaveBeenCalledTimes(1)
})

it("does not keep a saved routine across workspaces when the same slug fails to load", async () => {
  save.mockResolvedValue(Response.json({}))
  refresh.mockResolvedValue(Response.json({}, { status: 503 }))
  const view = render(<RoutinesLayout workspaceId="ws" />)
  const purpose = await screen.findByLabelText("Purpose")
  await waitFor(() => expect(purpose).toBeEnabled())
  fireEvent.change(purpose, { target: { value: "Edited" } })
  fireEvent.click(screen.getByRole("button", { name: "Save" }))
  await screen.findByText(/Changes saved, but/)
  view.rerender(<RoutinesLayout workspaceId="other" />)
  expect(await screen.findByText("This routine could not load")).toBeVisible()
  expect(screen.queryByLabelText("Purpose")).toBeNull()
  expect(screen.queryByText(/Changes saved, but/)).toBeNull()
})

// An unpublished routine always returns 404 on the published route. Its
// identity, definition and revision come from the separate draft read.
function draftOnly() {
  const draft = (revision: number, description: string) => ({
    id: "draft-1", slug: "daily", revision, base_pipeline_id: "", base_revision: 0,
    document: { name: "Daily", description, definition: { description } },
  })
  const writes = vi.fn<(body: ReturnType<typeof draft>) => Promise<Response>>()
    .mockResolvedValueOnce(Response.json(draft(2, "Edited")))
  const read = vi.fn<() => Promise<Response>>()
  vi.mocked(apiFetch).mockImplementation(async (url, init) => {
    const path = String(url).split("?")[0]
    if (path.endsWith("/pipelines/daily")) return Response.json({}, { status: 404 })
    if (path.endsWith("/pipelines/daily/draft")) {
      return writes.mock.calls.length ? read() : Response.json(draft(1, "Original"))
    }
    if (path.endsWith("/pipelines/drafts") && init?.method === "POST") return writes(JSON.parse(String(init.body)))
    return Response.json([])
  })
  return { draft, writes, read }
}

it.each([false, true])("draft retry retains edits and the acknowledged revision (concurrent write: %s)", async (concurrent) => {
  const { draft, writes, read } = draftOnly()
  let finish!: (response: Response) => void
  read.mockReturnValueOnce(new Promise<Response>((resolve) => { finish = resolve }))
    .mockImplementation(async () => Response.json(concurrent ? draft(3, "Remote") : draft(2, "Edited")))
  const dialog = await editAndGoBack()
  fireEvent.click(dialog.getByRole("button", { name: "Save and leave" }))
  await waitFor(() => expect(read).toHaveBeenCalledTimes(1))
  expect(writes).toHaveBeenCalledWith(expect.objectContaining({ revision: 1, document: expect.objectContaining({ description: "Edited" }) }))
  fireEvent.change(screen.getByLabelText("Purpose"), { target: { value: "Newer" } })
  await act(async () => finish(Response.json({}, { status: 503 })))
  expect(screen.getByText(/Changes saved, but/)).toBeVisible()
  expect(screen.getByLabelText("Purpose")).toHaveValue("Newer")
  const beforeRetry = vi.mocked(apiFetch).mock.calls.length
  fireEvent.click(screen.getByRole("button", { name: "Retry" }))
  await waitFor(() => expect(read).toHaveBeenCalledTimes(2))
  const retryCalls = vi.mocked(apiFetch).mock.calls.slice(beforeRetry)
  expect(retryCalls.map(([url, init]) => [String(url), init?.method ?? "GET"])).toEqual([
    ["/api/v1/workspaces/ws/pipelines/daily", "GET"],
    ["/api/v1/workspaces/ws/pipelines/daily/draft", "GET"],
  ])
  expect(writes).toHaveBeenCalledTimes(1)
  expect(window.location.search).toContain("slug=daily")
  expect(screen.getByLabelText("Purpose")).toHaveValue("Newer")

  writes.mockResolvedValueOnce(concurrent ? Response.json({}, { status: 409 }) : Response.json(draft(3, "Newer")))
  if (!concurrent) read.mockImplementation(async () => Response.json(draft(3, "Newer")))
  fireEvent.click(screen.getByRole("button", { name: "Back to Routines" }))
  fireEvent.click(within(screen.getByRole("alertdialog")).getByRole("button", { name: "Save and leave" }))
  await waitFor(() => expect(writes).toHaveBeenCalledTimes(2))
  expect(writes.mock.calls[1][0]).toMatchObject({ id: "draft-1", slug: "daily", revision: 2, document: { description: "Newer" } })
  if (concurrent) {
    expect(await screen.findByText(/Someone saved a newer draft/)).toBeVisible()
    expect(screen.getByLabelText("Purpose")).toHaveValue("Newer")
    expect(window.location.search).toContain("slug=daily")
    expect(read).toHaveBeenCalledTimes(2)
  } else {
    await waitFor(() => expect(window.location.search).not.toContain("slug="))
  }
})

it.each([401, 403, 404])("removes the saved draft editor after a draft GET %i", async (status) => {
  const { read, writes } = draftOnly()
  read.mockResolvedValueOnce(Response.json({}, { status }))
  const dialog = await editAndGoBack()
  fireEvent.click(dialog.getByRole("button", { name: "Save and leave" }))
  await waitFor(() => expect(screen.queryByLabelText("Purpose")).toBeNull())
  expect(screen.queryByText(/Changes saved, but/)).toBeNull()
  expect(writes).toHaveBeenCalledTimes(1)
  expect(read).toHaveBeenCalledTimes(1)
})

async function edited() {
  render(<RoutinesLayout workspaceId="ws" />)
  const purpose = await screen.findByLabelText("Purpose")
  await waitFor(() => expect(purpose).toBeEnabled())
  fireEvent.change(purpose, { target: { value: "Edited" } })
}
function browserBack(url: string) {
  window.history.replaceState(null, "", url)
  act(() => { window.dispatchEvent(new PopStateEvent("popstate")) })
}

it("a view chosen from the keyboard asks before it closes the routine", async () => {
  await edited()
  fireEvent.keyDown(window, { key: "2" })
  fireEvent.click(within(screen.getByRole("alertdialog")).getByRole("button", { name: "Stay" }))
  expect(window.location.search).toContain("slug=daily")
  expect(screen.getByLabelText("Purpose")).toHaveValue("Edited")
  await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull())
  fireEvent.keyDown(window, { key: "2" })
  fireEvent.click(within(screen.getByRole("alertdialog")).getByRole("button", { name: "Discard" }))
  await waitFor(() => expect(window.location.search).not.toContain("slug="))
})

it("browser Back asks when it leaves the routine, not between its tabs", async () => {
  await edited()
  browserBack("/routines?slug=daily")
  expect(screen.queryByRole("alertdialog")).toBeNull()
  browserBack("/routines?slug=daily&tab=settings")
  expect(await screen.findByLabelText("Purpose")).toHaveValue("Edited")
  browserBack("/routines")
  expect(screen.getByRole("alertdialog")).toHaveTextContent("Leave with 1 unsaved change?")
  fireEvent.click(screen.getByRole("button", { name: "Stay" }))
  expect(screen.getByLabelText("Purpose")).toHaveValue("Edited")
})

it("browser Back asks for a routine opened by an older ?routine= link too", async () => {
  window.history.replaceState(null, "", "/routines?routine=daily&tab=settings")
  await edited()
  browserBack("/routines?routine=daily")
  expect(screen.queryByRole("alertdialog")).toBeNull()
  browserBack("/routines?routine=daily&tab=settings")
  expect(await screen.findByLabelText("Purpose")).toHaveValue("Edited")
  browserBack("/routines")
  expect(screen.getByRole("alertdialog")).toHaveTextContent("Leave with 1 unsaved change?")
  fireEvent.click(screen.getByRole("button", { name: "Stay" }))
  expect(screen.getByLabelText("Purpose")).toHaveValue("Edited")
})
