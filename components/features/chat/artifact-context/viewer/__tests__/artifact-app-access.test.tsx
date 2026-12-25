import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { useRunningAppPublish } from "../../projects/app-activity"
import type { TurnPart } from "@/hooks/use-chat"
import { act, cleanup, render, renderHook, screen } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"
import { ArtifactViewerProvider } from "../../projects/artifact-viewer-context"
import { artifactProjectKeys } from "../../projects/use-artifact-project-data"
import { ArtifactViewerPanel } from "../artifact-viewer-panel"

const request = vi.hoisted(() => vi.fn())
vi.mock("@/lib/api-fetch", async original => ({ ...await original<object>(), apiFetch: request }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "reader" } }, status: "authenticated" }) }))
vi.mock("@/hooks/use-artifact-agent-dispatch", () => ({ useArtifactAgentDispatch: () => ({ ready: false }) }))
afterEach(() => { cleanup(); request.mockReset(); vi.restoreAllMocks() })

it("updates the open App from Read to Edit and clears its form and snapshot on revocation", async () => {
  vi.spyOn(navigator, "userAgent", "get").mockReturnValue("Chrome/130.0")
  const app = { schema_version: 1, title: "Work", screens: [{ id: "week", title: "Week", blocks: [
    { id: "intro", type: "text", content: [{ paragraph: "Visit schedule" }] },
    { id: "visit", type: "form", title: "New visit", collection: "rows", submit: "Save visit", fields: [{ name: "house", label: "House", kind: "text" }] },
  ] }] }
  let access: "read" | "edit" | "revoked" = "read"
  request.mockImplementation(async (url: string) => {
    if (url.includes("/artifacts/availability?")) return Response.json({ enabled: true, dashboards: true })
    if (url.includes("/artifact/data/rows?")) return Response.json({ collection: "rows", code_version: 2, documents: [] })
    if (!url.startsWith("/api/v1/pages/weekly/artifact?")) return Response.json({}, { status: 404 })
    if (access === "revoked") return Response.json({ error: "Forbidden" }, { status: 403 })
    return Response.json({
      page_id: "weekly-id", slug: "weekly", name: "Weekly", latest_version: 2, shared_version: 2,
      can_write: access === "edit", can_share: false, can_restore: false, comments: [], versions: [],
      manifest: { version: 2, entrypoint: "app.json", files: [
        { path: "app.json", media_type: "application/json", content: JSON.stringify(app) },
        { path: "dashboard.json", media_type: "application/json", content: JSON.stringify({ schema_version: 1, collections: ["rows"] }) },
      ] },
    })
  })
  const client = new QueryClient()
  const queryKey = artifactProjectKeys.snapshots("team", "reader", "weekly")
  const refresh = () => act(async () => { await client.invalidateQueries({ queryKey }) })
  render(<QueryClientProvider client={client}>
    <ArtifactViewerProvider workspaceId="team" target={{ slug: "weekly" }}>
      <ArtifactViewerPanel variant="library" />
    </ArtifactViewerProvider>
  </QueryClientProvider>)
  expect(await screen.findByText("Visit schedule", {}, { timeout: 5000 })).toBeVisible()
  expect(screen.queryByLabelText("House")).toBeNull()
  expect(screen.queryByRole("button", { name: "Save visit" })).toBeNull()
  const call = { type: "tool_call", id: "c1", content: "artifact_publish",
    metadata: { input: { slug: "weekly", base_version: 2, files: [
      { path: "app.json", content: JSON.stringify({ ...app, screens: [{ ...app.screens[0], title: "PRIVATE" }] }) },
    ] } } } as unknown as TurnPart
  const publishing = renderHook(({ workspace, live }) => useRunningAppPublish([{ call }], workspace, live),
    { initialProps: { workspace: "team", live: true } })
  expect(document.body.innerHTML).not.toMatch(/PRIVATE|updating Week|saving the app/)
  expect(screen.getByTestId("agent-working")).toHaveTextContent("Showing version 2")
  access = "edit"
  await refresh()
  expect(await screen.findByLabelText("House")).toBeEnabled()
  expect(screen.getByRole("button", { name: "Save visit" })).toBeEnabled()
  const input = screen.getByLabelText("House")
  const viewport = input.closest<HTMLElement>(".overflow-auto")!
  viewport.scrollTop = 73
  const count = request.mock.calls.length
  expect(screen.getByTestId("agent-working")).toHaveTextContent("The agent is updating Week…")
  publishing.rerender({ workspace: "other", live: true })
  expect(document.body.innerHTML).not.toMatch(/PRIVATE|updating Week|saving the app/)
  expect(screen.getByLabelText("House")).toBe(input)
  expect(viewport.scrollTop).toBe(73)
  publishing.rerender({ workspace: "team", live: false })
  expect(document.body.innerHTML).not.toMatch(/PRIVATE|updating Week|saving the app/)
  publishing.rerender({ workspace: "team", live: true })
  expect(input.closest(".overflow-auto")).toBe(viewport)
  expect(viewport.scrollTop).toBe(73)
  expect(document.body.innerHTML).not.toContain("PRIVATE")
  expect(request.mock.calls).toHaveLength(count)
  access = "revoked"
  await refresh()
  expect(await screen.findByText("You can't open this artifact")).toBeVisible()
  expect(screen.queryByLabelText("House")).toBeNull()
  expect(screen.queryByText("Visit schedule")).toBeNull()
  expect(document.body.innerHTML).not.toMatch(/PRIVATE|updating Week|saving the app|Showing version/)
  expect(client.getQueriesData({ queryKey }).some(([, data]) => data !== undefined)).toBe(false)
  // Opening the editor can request a local draft key by POST. No App mutation is needed.
  const writes = request.mock.calls.filter(([, init]) => init?.method && init.method !== "GET")
  for (const [url, init] of writes) {
    expect(init.method).toBe("POST")
    expect(url).toBe("/api/v1/pages/@weekly-id/draft-key?workspace_id=team")
  }
})
