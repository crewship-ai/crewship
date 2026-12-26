/**
 * The Pages editor saves through the page's one floating Save bar, like
 * Settings and Admin (components/ui/page-save-bar). The Content card's name,
 * description and icon are a draft until the bar's Save; nothing is written
 * as it is typed, and leaving the editor with edits asks exactly once.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import * as React from "react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"

vi.mock("next/navigation", () => ({
  useRouter: () => ({ push: vi.fn(), replace: vi.fn(), prefetch: vi.fn(), back: vi.fn() }),
  usePathname: () => "/pages/fleet-overview",
  useSearchParams: () => new URLSearchParams(),
  useParams: () => ({}),
}))
vi.mock("@/components/features/pages/editor/application-review", () => ({
  EditorApplicationReview: () => <div data-slot="application-review" />,
}))
vi.mock("@/components/features/pages/page-editor", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/components/features/pages/page-editor")>()),
  PageEditor: () => <div data-slot="page-document-editor" />,
}))
vi.mock("@/components/features/pages/editor/section-data-actions", () => ({
  EditorDataActionsSection: () => <div data-testid="section-data" />,
}))
vi.mock("@/components/features/pages/editor/section-access", () => ({
  EditorAccessSection: () => <div data-testid="section-access" />,
}))
vi.mock("@/components/features/pages/editor/section-history", () => ({
  EditorHistorySection: () => <div data-testid="section-history" />,
}))

vi.mock("@/hooks/use-pages", async original => ({
  ...await original<object>(),
  usePage: () => ({ page: detail.raw, ...detail }),
}))
vi.mock("@/hooks/use-page-grants", async original => ({
  ...await original<object>(),
  usePageGrants: () => ({ refusal: null }),
}))

import { FramePageEditor } from "@/components/features/artifacts-library/edit/frame-page-editor"
import { PageEditorShell } from "@/components/features/pages/editor/page-editor-shell"
import { useEditorRoute, type EditorNavigation } from "@/components/features/pages/editor/use-editor-route"
import { derivePageCapabilities } from "@/components/features/pages/editor/use-page-capabilities"
import type { WirePageDetail } from "@/hooks/use-page-grants"

const PAGE = {
  id: "cpage1", slug: "fleet-overview", name: "Fleet overview", description: "Services and container memory",
  owner: "crew/lookout", has_application: false, has_project: false, panels: [],
  created_at: "2026-07-01T08:00:00Z", updated_at: "2026-08-10T08:00:00Z",
} as unknown as WirePageDetail

function json(status: number, body: unknown): Response {
  return { ok: status >= 200 && status < 300, status, headers: { get: () => null }, json: async () => body, text: async () => JSON.stringify(body) } as unknown as Response
}

let calls: Array<{ method: string; body: unknown }> = []
let detail: { raw: WirePageDetail; error?: string; accessDenied?: boolean }
let nav: EditorNavigation | null = null

function Harness() {
  const n = useEditorRoute("fleet-overview")
  nav = n
  const opened = React.useRef(false)
  React.useEffect(() => {
    if (opened.current) return
    opened.current = true
    n.openEditor()
  }, [n])
  if (n.mode !== "edit") return null
  return (
    <PageEditorShell workspaceId="ws-1" slug="fleet-overview" page={PAGE} loading={false}
      capabilities={derivePageCapabilities(PAGE)} navigation={n} />
  )
}

function mount() {
  render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><Harness /></QueryClientProvider>)
}
const bar = () => screen.queryByRole("region", { name: "Unsaved changes" })
const name = () => screen.getByLabelText("Name") as HTMLInputElement
const description = () => screen.getByLabelText("Description") as HTMLTextAreaElement

beforeEach(() => {
  calls = []
  window.history.replaceState(null, "", "/pages/fleet-overview")
  vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const method = (init?.method ?? "GET").toUpperCase()
    if (method !== "GET") calls.push({ method, body: init?.body ? JSON.parse(String(init.body)) : null })
    if (method === "PATCH") return json(200, { slug: "fleet-overview" })
    return json(404, { error: `unrouted ${method} ${String(input)}` })
  }))
})
afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

describe("the Pages editor saves through the page bar", () => {
  it("holds name and description as a draft: the bar counts them and nothing is written yet", () => {
    mount()
    fireEvent.change(name(), { target: { value: "Fleet" } })
    fireEvent.change(description(), { target: { value: "Services" } })
    expect(bar()).toHaveTextContent("2 unsaved changes")
    expect(calls).toEqual([])
    // The card's own Save gave way to the bar.
    expect(screen.queryByRole("button", { name: "Save changes" })).toBeNull()
  })

  it("the bar's Save sends one PATCH with both fields", async () => {
    mount()
    fireEvent.change(name(), { target: { value: "Fleet" } })
    fireEvent.change(description(), { target: { value: "Services" } })
    fireEvent.click(screen.getByRole("button", { name: "Save" }))
    await waitFor(() => expect(calls).toHaveLength(1))
    expect(calls[0]).toMatchObject({ method: "PATCH", body: { name: "Fleet", description: "Services" } })
  })

  it("the bar's Discard puts the saved values back", () => {
    mount()
    fireEvent.change(name(), { target: { value: "Fleet" } })
    fireEvent.click(screen.getByRole("button", { name: "Discard" }))
    expect(name().value).toBe("Fleet overview")
    expect(bar()).toBeNull()
  })

  it("leaving for another section with edits asks once, and Discard reverts them", () => {
    mount()
    fireEvent.change(name(), { target: { value: "Fleet" } })
    act(() => nav!.setSection("access"))
    expect(screen.getAllByRole("alertdialog")).toHaveLength(1)
    fireEvent.click(screen.getByRole("button", { name: "Discard changes" }))
    expect(screen.queryByRole("alertdialog")).toBeNull()
    expect(name().value).toBe("Fleet overview")
    expect(bar()).toBeNull()
  })
})

function editInFrame() {
  const onLeave = vi.fn()
  const doneRef = React.createRef<() => void>()
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  detail = { raw: PAGE }
  const editor = () => <QueryClientProvider client={client}>
    <FramePageEditor workspaceId="ws-1" pageId="cpage1" onLeave={onLeave} doneRef={doneRef} />
  </QueryClientProvider>
  const view = render(editor())
  fireEvent.change(name(), { target: { value: "Fleet draft" } })
  fireEvent.change(description(), { target: { value: "Pending description" } })
  return { onLeave, doneRef, refresh: () => view.rerender(editor()) }
}

it("asks before Done editing, keeps both fields on Stay and closes only on Discard", async () => {
  const { doneRef, onLeave } = editInFrame()
  act(() => doneRef.current!())
  fireEvent.click(await screen.findByRole("button", { name: "Stay here" }))
  expect(onLeave).not.toHaveBeenCalled()
  expect(name()).toHaveValue("Fleet draft")
  expect(description()).toHaveValue("Pending description")
  act(() => doneRef.current!())
  fireEvent.click(await screen.findByRole("button", { name: "Discard changes" }))
  expect(onLeave).toHaveBeenCalledWith("done")
  expect(calls).toEqual([])
})

it("keeps a Page draft through a failed refresh and a later successful read", () => {
  const { refresh } = editInFrame()
  detail.error = "503"
  refresh()
  expect(name()).toHaveValue("Fleet draft")
  expect(screen.getByText(/could not refresh/i)).toBeInTheDocument()
  detail = { raw: PAGE }
  refresh()
  expect(screen.queryByText(/could not refresh/i)).toBeNull()
  expect(description()).toHaveValue("Pending description")
  expect(bar()).toHaveTextContent("2 unsaved changes")
})

it("keeps the typed text selectable without Save when Edit becomes Read", () => {
  const { refresh } = editInFrame()
  detail = { raw: { ...PAGE, can_edit: false } }
  refresh()
  for (const field of [name(), description()]) {
    expect(field).toBeEnabled()
    expect(field).toHaveAttribute("readonly")
  }
  expect(name()).toHaveValue("Fleet draft")
  expect(description()).toHaveValue("Pending description")
  expect(screen.queryByRole("button", { name: "Save" })).toBeNull()
  fireEvent.submit(name().form!)
  expect(calls).toEqual([])
})

it("withdraws the Page and its form when read access is explicitly denied", () => {
  const { refresh } = editInFrame()
  detail.accessDenied = true
  refresh()
  expect(screen.queryByDisplayValue("Fleet draft")).toBeNull()
  expect(screen.queryByDisplayValue("Pending description")).toBeNull()
  expect(bar()).toBeNull()
})

it("saves only the name after a 503 when another window saved the description", async () => {
  const { refresh } = editInFrame()
  fireEvent.change(description(), { target: { value: PAGE.description } })
  expect(bar()).toHaveTextContent("1 unsaved change")
  detail.error = "503"
  refresh()
  detail = { raw: { ...PAGE, description: "Second window saved", updated_at: "2026-10-10T00:00:00Z" } }
  refresh()
  expect(name()).toHaveValue("Fleet draft")
  expect(description()).toHaveValue("Second window saved")
  fireEvent.click(screen.getByRole("button", { name: "Save" }))
  await waitFor(() => expect(calls).toHaveLength(1))
  expect(calls[0].body).toEqual({ name: "Fleet draft" })
})

it("Discard goes back to what another window saved, not to the older value", () => {
  const { refresh } = editInFrame()
  detail = { raw: { ...PAGE, name: "Second window name" } }
  refresh()
  expect(name()).toHaveValue("Fleet draft")
  fireEvent.click(screen.getByRole("button", { name: "Discard" }))
  expect(name()).toHaveValue("Second window name")
  expect(description()).toHaveValue(PAGE.description)
  expect(bar()).toBeNull()
})

/** The next PATCH waits until the answer is released. */
function holdPatch() {
  let release!: (response: Response) => void
  const answer = new Promise<Response>((resolve) => { release = resolve })
  const others = fetch
  vi.stubGlobal("fetch", vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
    if (init?.method !== "PATCH") return others(input, init)
    calls.push({ method: "PATCH", body: JSON.parse(String(init.body)) })
    return answer
  }))
  return (status = 200) => act(async () => {
    release(json(status, status < 400 ? { slug: "fleet-overview" } : { error: "not saved" }))
    await new Promise((resolve) => setTimeout(resolve, 25))
  })
}

it("keeps what was typed while the Save was on its way, still unsaved", async () => {
  editInFrame()
  const release = holdPatch()
  fireEvent.click(screen.getByRole("button", { name: "Save" }))
  await waitFor(() => expect(calls).toHaveLength(1))
  fireEvent.change(description(), { target: { value: "new while waiting" } })
  await release()
  expect(name()).toHaveValue("Fleet draft")
  expect(description()).toHaveValue("new while waiting")
  expect(bar()).toHaveTextContent("1 unsaved change")
  fireEvent.click(screen.getByRole("button", { name: "Save" }))
  await waitFor(() => expect(calls).toHaveLength(2))
  expect(calls[1].body).toEqual({ description: "new while waiting" })
})

it("shows what another window saved while the Save was on its way", async () => {
  const { refresh } = editInFrame()
  fireEvent.change(description(), { target: { value: PAGE.description } })
  const release = holdPatch()
  fireEvent.click(screen.getByRole("button", { name: "Save" }))
  await waitFor(() => expect(calls).toHaveLength(1))
  detail = { raw: { ...PAGE, description: "Second window saved" } }
  refresh()
  await release()
  expect(name()).toHaveValue("Fleet draft")
  expect(description()).toHaveValue("Second window saved")
  expect(bar()).toHaveTextContent("Saved")
})

it("settles only the sent name when a read and more typing arrive before the answer", async () => {
  const { refresh } = editInFrame()
  fireEvent.change(description(), { target: { value: PAGE.description } })
  const release = holdPatch()
  fireEvent.click(screen.getByRole("button", { name: "Save" }))
  await waitFor(() => expect(calls).toHaveLength(1))
  expect(calls[0].body).toEqual({ name: "Fleet draft" })
  detail = { raw: { ...PAGE, description: "Second window saved" } }
  refresh()
  fireEvent.change(name(), { target: { value: "Fleet draft!" } })
  await release()
  expect(name()).toHaveValue("Fleet draft!")
  expect(description()).toHaveValue("Second window saved")
  expect(bar()).toHaveTextContent("1 unsaved change")
  // The read of this Save changes nothing that is typed.
  detail = { raw: { ...PAGE, name: "Fleet draft", description: "Second window saved" } }
  refresh()
  expect(name()).toHaveValue("Fleet draft!")
  fireEvent.click(screen.getByRole("button", { name: "Save" }))
  await waitFor(() => expect(calls).toHaveLength(2))
  expect(calls[1].body).toEqual({ name: "Fleet draft!" })
})

describe("the old description put back while the new one is being saved", () => {
  const READ = { ...PAGE, description: "Pending description" }

  async function putBack() {
    const { refresh } = editInFrame()
    fireEvent.change(name(), { target: { value: PAGE.name } })
    const release = holdPatch()
    fireEvent.click(screen.getByRole("button", { name: "Save" }))
    await waitFor(() => expect(calls).toHaveLength(1))
    expect(calls[0].body).toEqual({ description: "Pending description" })
    fireEvent.change(description(), { target: { value: PAGE.description } })
    return { release, read: () => { detail = { raw: READ }; refresh() } }
  }

  async function savesTheOldOneAgain() {
    expect(description()).toHaveValue(PAGE.description)
    expect(bar()).toHaveTextContent("1 unsaved change")
    fireEvent.click(screen.getByRole("button", { name: "Save" }))
    await waitFor(() => expect(calls).toHaveLength(2))
    expect(calls[1].body).toEqual({ description: PAGE.description })
  }

  it("stays when the saved one is read before the answer", async () => {
    const { release, read } = await putBack()
    read()
    expect(description()).toHaveValue(PAGE.description)
    await release()
    await savesTheOldOneAgain()
  })

  it("stays when the saved one is read after the answer", async () => {
    const { release, read } = await putBack()
    await release()
    read()
    await savesTheOldOneAgain()
  })

  it("stays when the answer is lost and the server had saved it", async () => {
    const { release, read } = await putBack()
    await release(504)
    expect(bar()).toHaveTextContent("1 unsaved change")
    read()
    await savesTheOldOneAgain()
  })

  it("is saved again when the answer is lost and nothing was read since", async () => {
    const { release } = await putBack()
    await release(504)
    await savesTheOldOneAgain()
  })

  it("is no change when the server refused the new one", async () => {
    const { release } = await putBack()
    await release(403)
    expect(description()).toHaveValue(PAGE.description)
    expect(bar()).toBeNull()
  })
})

it("after a lost answer shows what the next reads bring, once nothing is typed", async () => {
  const { refresh } = editInFrame()
  fireEvent.change(name(), { target: { value: PAGE.name } })
  const release = holdPatch()
  fireEvent.click(screen.getByRole("button", { name: "Save" }))
  await waitFor(() => expect(calls).toHaveLength(1))
  await release(504)
  detail = { raw: { ...PAGE, description: "Pending description" } }
  refresh()
  expect(bar()).toBeNull()
  detail = { raw: { ...PAGE, description: "Second window saved" } }
  refresh()
  expect(description()).toHaveValue("Second window saved")
  expect(bar()).toBeNull()
})
