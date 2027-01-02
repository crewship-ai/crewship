// A project keeps a draft until Save: another place in the panel, its ✕ and an
// issue opened from it ask before the draft goes.
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"

const h = vi.hoisted(() => ({ push: vi.fn() }))
const PROJECTS = [{ id: "p1", name: "Files" }, { id: "p2", name: "Other" }]
vi.mock("next/navigation", () => ({
  useRouter: () => ({ push: h.push, replace: vi.fn() }),
  useSearchParams: () => new URLSearchParams(window.location.search),
  usePathname: () => "/issues",
}))
vi.mock("@/lib/api-fetch", async (original) => ({
  ...(await original<typeof import("@/lib/api-fetch")>()),
  apiFetch: vi.fn(async (url: string) => Response.json(String(url).startsWith("/api/v1/projects?") ? PROJECTS : [])),
}))
vi.mock("@/hooks/use-realtime", async (original) => ({ ...(await original<object>()), useRealtimeEvent: () => {}, useRealtimeEventSafe: () => {} }))
vi.mock("@/hooks/use-abilities", () => ({ useAbilities: () => ({ role: "OWNER", capabilities: [], loading: false, abilities: { can: () => true }, hasCapability: () => true }) }))
vi.mock("../issues-panel", async (original) => ({
  ...(await original<object>()),
  IssuesPanel: ({ onSelect }: { onSelect: (s: { kind: string; id: string }) => void }) => (
    <>
      <button type="button" onClick={() => onSelect({ kind: "project", id: "p2" })}>other project</button>
      <button type="button" onClick={() => onSelect({ kind: "quick", id: "mine" })}>quick view</button>
    </>
  ),
}))
vi.mock("@/components/features/issues/project-detail-surface", async () => {
  const { useState } = await import("react")
  const { PageSaveBar, PageSaveProvider, usePageSave } = await import("@/components/ui/page-save-bar")
  function Edited() {
    const [text, setText] = useState("")
    usePageSave({ label: "Project", count: text ? 1 : 0, save: async () => {}, discard: () => setText("") })
    return <input aria-label="Project name" value={text} onChange={(e) => setText(e.target.value)} />
  }
  return {
    ProjectDetailSkeleton: () => null,
    ProjectDetailSurface: ({ onOpenIssue }: { onOpenIssue: (i: { id: string; identifier: string }) => void }) => (
      <PageSaveProvider>
        <Edited />
        <button type="button" onClick={() => onOpenIssue({ id: "i1", identifier: "ENG-1" })}>its issue</button>
        <PageSaveBar />
      </PageSaveProvider>
    ),
  }
})

import { OrchestrationLayout } from "../orchestration-layout"

const project = () => new URLSearchParams(window.location.search).get("project")

beforeEach(() => {
  h.push.mockClear()
  vi.stubGlobal("matchMedia", (media: string) => ({ matches: false, media, addEventListener() {}, removeEventListener() {} }))
  window.history.replaceState(null, "", "/issues?project=p1")
})
afterEach(() => { cleanup(); vi.unstubAllGlobals(); window.history.replaceState(null, "", "/") })

describe("leaving a project with unsaved edits", () => {
  it.each([
    ["other project", () => expect(project()).toBe("p2")],
    ["quick view", () => expect(project()).toBeNull()],
    ["Close project", () => expect(project()).toBeNull()],
    ["its issue", () => expect(h.push).toHaveBeenCalledTimes(1)],
  ])("%s asks; Stay keeps the text, Discard goes", async (button, landed) => {
    render(<OrchestrationLayout crews={[]} workspaceId="ws" onRefresh={vi.fn()} />)
    fireEvent.change(await screen.findByLabelText("Project name"), { target: { value: "typed" } })
    fireEvent.click(screen.getByRole("button", { name: button }))
    expect(screen.getByRole("alertdialog")).toHaveTextContent("Leave with 1 unsaved change?")
    fireEvent.click(screen.getByRole("button", { name: "Stay" }))
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull())
    expect(project()).toBe("p1")
    expect(h.push).not.toHaveBeenCalled()
    expect(screen.getByLabelText("Project name")).toHaveValue("typed")
    fireEvent.click(screen.getByRole("button", { name: button }))
    fireEvent.click(screen.getByRole("button", { name: "Discard" }))
    await waitFor(landed)
  })
})
