import { act, cleanup, fireEvent, render, renderHook, screen, waitFor } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import type { ReactNode } from "react"
import { afterEach, expect, it, vi } from "vitest"
import { useArtifactProjectMutations } from "@/components/features/chat/artifact-context/projects/use-artifact-project-data"
import { useArtifactProject } from "@/hooks/use-artifact-project"
import { usePages } from "@/hooks/use-pages"
import { INTERACTIVE_REQUEST } from "@/lib/pages/interactive-artifact"
import { ArtifactProject } from "../artifact-project"

const request = vi.hoisted(() => vi.fn())
vi.mock("@/lib/api-fetch", async original => ({ ...await original<typeof import("@/lib/api-fetch")>(), apiFetch: request, tryRefresh: async () => "ok", AUTH_EVENT: "auth:session-expired" }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ status: "authenticated", data: { user: { id: "owner" } } }) }))
vi.mock("@/hooks/use-artifact-agent-dispatch", () => ({ useArtifactAgentDispatch: () => ({ ready: false }) }))
vi.mock("@/lib/local-draft-seal", () => ({
  createLocalDraftCipher: async () => ({ seal: async (text: string) => text, open: async (text: string) => text, close() {} }),
  forgetLocalDraftPage() {}, isSealedLocalDraft: () => true, LocalDraftReadRevoked: class extends Error {},
}))

afterEach(() => { cleanup(); request.mockReset(); vi.restoreAllMocks(); localStorage.clear() })

function project(version: number, canWrite: boolean) {
  return {
    page_id: "demo", can_write: canWrite, latest_version: 2, shared_version: 1,
    versions: [{ version: 2 }, { version: 1 }], comments: [], quota: { used_bytes: 10, limit_bytes: 100 },
    interactive: { runtime_url: "https://apps.example.net/api/v1/pages/runtime/bootstrap", development_same_origin: false, collections: ["orders"] },
    manifest: { version, entrypoint: "index.html", files: [{ path: "index.html", media_type: "text/html", content: "Version " + version }] },
  }
}

it.each(["hosted", "chat"] as const)("refreshes the catalog pin and audience after %s Share version", async path => {
  let shared = 0
  request.mockImplementation(async (url: string, init: RequestInit) => {
    if (url === "/api/auth/session") return Response.json({ user: { id: "owner" } })
    if (url.startsWith("/api/v1/pages?")) return Response.json([{ id: "demo", slug: "demo", name: "App", artifact_kind: "project", private_audience: !shared, artifact_shared_version: shared }])
    if (url.includes("/artifact/share")) shared = JSON.parse(String(init.body)).version
    return Response.json({ ...project(2, true), shared_version: shared })
  })
  const client = new QueryClient()
  const { result } = renderHook(() => ({
    catalog: usePages("w", undefined, { archived: "include", testItems: "include" }),
    hosted: useArtifactProject("w", "demo"),
    chat: useArtifactProjectMutations("w", "demo"),
  }), { wrapper: ({ children }: { children: ReactNode }) => <QueryClientProvider client={client}>{children}</QueryClientProvider> })
  await waitFor(() => {
    expect(result.current.catalog.pages[0]?.privateAudience).toBe(true)
    expect(result.current.hosted.query.data?.page_id).toBe("demo")
  })
  for (const version of [1, 2]) {
    await act(async () => { await result.current[path].share.mutateAsync({ base_version: 2, version }) })
    await waitFor(() => expect(result.current.catalog.pages[0]).toMatchObject({ privateAudience: false, artifactSharedVersion: version }))
  }
})

function connect() {
  const frame = screen.getByTitle("Artifact preview")
  const post = vi.fn()
  Object.defineProperty(frame, "contentWindow", { configurable: true, value: { postMessage: post } })
  fireEvent.load(frame)
  const port: MessagePort = post.mock.calls[0][2][0]
  const replies = new Map<number, unknown>()
  port.onmessage = event => replies.set(event.data.id, event.data)
  const write = (id: number) => port.postMessage({ type: INTERACTIVE_REQUEST, id, method: "data.batch",
    params: { collection: "orders", documents: [{ id: "first", ifVersion: 0, value: {} }] } })
  return { port, replies, write }
}

it("retires writable ports on URL pin changes and permission loss while keeping the source draft", async () => {
  vi.spyOn(navigator, "userAgent", "get").mockReturnValue("Chrome/130.0")
  let canWrite = true
  const writes: number[] = []
  request.mockImplementation(async (url: string, init: RequestInit) => {
    if (url.includes("/artifact/data/")) {
      writes.push(JSON.parse(String(init.body)).base_version)
      return Response.json({ collection: "orders", code_version: 2, documents: [] })
    }
    return Response.json(project(Number(new URL(url, location.href).searchParams.get("version") ?? 2), canWrite))
  })
  const client = new QueryClient()
  const view = (pin?: number) => <QueryClientProvider client={client}>
    <ArtifactProject workspaceId="w" slug="@demo" initialVersion={pin} hosted={{ readOnly: false, versionHref: String }} />
  </QueryClientProvider>
  const { rerender } = render(view())
  await waitFor(() => expect(screen.getByRole("button", { name: "Edit source" })).toBeEnabled())
  fireEvent.click(screen.getByRole("button", { name: "Edit source" }))
  fireEvent.change(screen.getByLabelText("Source file"), { target: { value: "Keep my changes" } })
  const latest = connect()
  latest.write(1)
  await vi.waitFor(() => expect(latest.replies.get(1)).toHaveProperty("result"))
  rerender(view(1))
  latest.write(2)
  await waitFor(() => expect(screen.getByLabelText("Version")).toHaveValue("1"))
  expect(screen.queryByLabelText("Source file")).toBeNull()
  const old = connect()
  old.write(1)
  await vi.waitFor(() => expect(old.replies.get(1)).toMatchObject({ code: "forbidden" }))
  rerender(view())
  await waitFor(() => expect(screen.getByLabelText("Source file")).toHaveValue("Keep my changes"))
  const editor = connect()
  editor.write(1)
  await vi.waitFor(() => expect(editor.replies.get(1)).toHaveProperty("result"))
  canWrite = false
  await act(async () => { await client.invalidateQueries({ queryKey: ["artifact-project"] }) })
  await screen.findByText("Read only")
  editor.write(2)
  const reader = connect()
  reader.write(1)
  await vi.waitFor(() => expect(reader.replies.get(1)).toMatchObject({ code: "forbidden" }))
  expect(latest.replies.has(2)).toBe(false)
  expect(editor.replies.has(2)).toBe(false)
  expect(writes).toEqual([2, 2])
  for (const channel of [latest, old, editor, reader]) channel.port.close()
})

it("withholds the editor and runtime when a pinned read returns Latest instead", async () => {
  vi.spyOn(navigator, "userAgent", "get").mockReturnValue("Chrome/130.0")
  request.mockImplementation(async () => Response.json(project(2, true)))
  render(<QueryClientProvider client={new QueryClient()}>
    <ArtifactProject workspaceId="w" slug="@demo" initialVersion={1} hosted={{ readOnly: false, versionHref: String }} />
  </QueryClientProvider>)
  expect(await screen.findByRole("alert")).toHaveTextContent("requested version is unavailable")
  expect(screen.queryByTitle("Artifact preview")).toBeNull()
  expect(screen.queryByRole("region", { name: "Project source" })).toBeNull()
})
