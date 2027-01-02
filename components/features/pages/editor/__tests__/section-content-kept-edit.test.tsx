import React from "react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { cleanup, fireEvent, render, screen } from "@testing-library/react"

const session = vi.hoisted(() => ({ human: "alice" }))
vi.mock("@/hooks/use-auth", async (original) => ({ ...(await original<typeof import("@/hooks/use-auth")>()), useSessionSafe: () => ({ data: { user: { id: session.human } }, status: "authenticated" }) }))
import { EditorContentSection } from "@/components/features/pages/editor/section-content"
import { derivePageCapabilities } from "@/components/features/pages/editor/use-page-capabilities"
import type { WirePageDetail } from "@/hooks/use-page-grants"
import { setRequestSessionTag } from "@/lib/workspace-availability"

const PAGE = { id: "p1", slug: "sales", name: "Sales", description: "As saved", owner: "crew/a", has_application: false, has_project: false, created_at: "2026-07-01T08:00:00Z", updated_at: "2026-07-01T08:00:00Z", panels: [] } as unknown as WirePageDetail
const show = (page: WirePageDetail = PAGE, workspaceId = "w1") => render(
  <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
    <EditorContentSection workspaceId={workspaceId} slug={page.slug!} page={page} capabilities={derivePageCapabilities(page)} onNavigate={vi.fn()} pane="section" onPaneChange={vi.fn()} onLeaveEditor={vi.fn()} onPageDeleted={vi.fn()} onDirtyChange={vi.fn()} />
  </QueryClientProvider>)
const about = () => (screen.getByLabelText("Description") as HTMLTextAreaElement).value
const type = (value: string) => fireEvent.change(screen.getByLabelText("Description"), { target: { value } })
/** The auth provider changes the tag and draws the page anew in one step. */
const become = (human: string, tag: string) => { setRequestSessionTag(human, tag); cleanup(); session.human = human }

beforeEach(() => { vi.stubGlobal("fetch", vi.fn(async () => new Response("{}", { status: 404 }))); session.human = "alice"; setRequestSessionTag("alice", "a1") })
afterEach(() => { cleanup(); vi.unstubAllGlobals(); setRequestSessionTag(null, null) })

it("gives the unsaved text back to the person who typed it and shows another nothing", () => {
  show(); type("words of alice")
  become("bob", "b1"); show()
  expect(about()).toBe("As saved")
  expect(document.body.innerHTML).not.toContain("words of alice")
  become("alice", "a2"); show(PAGE, "w2")
  expect(about()).toBe("As saved")
  cleanup(); show()
  expect(about()).toBe("words of alice")
  // Taken once: leaving on purpose afterwards drops it, as everywhere else.
  cleanup(); show()
  expect(about()).toBe("As saved")
})

it("gives the text back when the same person is signed in again and the form is replaced in one step", () => {
  const form = (key: string) => <QueryClientProvider client={client}><EditorContentSection key={key} workspaceId="w1" slug="sales" page={PAGE} capabilities={derivePageCapabilities(PAGE)} onNavigate={vi.fn()} pane="section" onPaneChange={vi.fn()} onLeaveEditor={vi.fn()} onPageDeleted={vi.fn()} onDirtyChange={vi.fn()} /></QueryClientProvider>
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } }), { rerender } = render(form("a1"))
  type("words of alice")
  setRequestSessionTag("alice", "a2"); rerender(form("a2"))
  expect(about()).toBe("words of alice")
})

it("offers the text when the page was saved by somebody meanwhile, and overwrites nothing by itself", () => {
  show(); type("words of alice")
  become("bob", "b1"); show()
  become("alice", "a2"); show({ ...PAGE, description: "Newer" })
  expect(about()).toBe("Newer")
  expect(screen.getByText(/words of alice/)).toBeTruthy()
  fireEvent.click(screen.getByRole("button", { name: "Use my edit" }))
  expect(about()).toBe("words of alice")
  expect(screen.queryByRole("button", { name: "Use my edit" })).toBeNull()
})

it("forgets the text when the person discards it", () => {
  show(); type("words of alice")
  become("bob", "b1"); show()
  become("alice", "a2"); show({ ...PAGE, description: "Newer" })
  fireEvent.click(screen.getByRole("button", { name: "Discard it" }))
  expect(about()).toBe("Newer")
  cleanup(); show()
  expect(about()).toBe("As saved")
})

it("drops the text when the person leaves the form themselves", () => {
  show(); type("words of alice"); cleanup(); show()
  expect(about()).toBe("As saved")
})
