import { describe, it, expect, vi, beforeEach, afterEach, type Mock } from "vitest"
import { act, renderHook, waitFor } from "@testing-library/react"
import { workspaceFetch, WorkspaceUnavailableError } from "@/lib/workspace-availability"
import { registerNavigationGuard } from "@/hooks/use-navigation-guard"
import { apiFetch } from "@/lib/api-fetch"

const mockFetch = vi.fn()
vi.stubGlobal("fetch", mockFetch)

import {
  bindWorkspaceSession,
  holdWorkspaceLoad,
  useCurrentWorkspaceId,
  useWorkspacePagesTheme,
  refreshWorkspaceSettings,
  useWorkspace,
  _resetWorkspaceStoreForTests,
} from "@/hooks/use-workspace"

const WS_A = { id: "ws-a", name: "Acme", slug: "acme", currentUserRole: "OWNER" }
const WS_B = { id: "ws-b", name: "Beta", slug: "beta", currentUserRole: "MEMBER" }

describe("useWorkspace", () => {
  // The shared vitest setup installs a stubbed localStorage whose getItem
  // always returns null. Swap in a Map-backed impl so persistence tests
  // observe real reads/writes.
  let storage: Map<string, string>
  beforeEach(() => {
    mockFetch.mockReset()
    storage = new Map<string, string>()
    vi.spyOn(window.localStorage, "getItem").mockImplementation((k) => storage.get(k) ?? null)
    vi.spyOn(window.localStorage, "setItem").mockImplementation((k, v) => {
      storage.set(k, String(v))
    })
    vi.spyOn(window.localStorage, "removeItem").mockImplementation((k) => {
      storage.delete(k)
    })
    vi.spyOn(window.localStorage, "clear").mockImplementation(() => {
      storage.clear()
    })
    _resetWorkspaceStoreForTests()
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  describe("a request refused with 403", () => {
    const refusal = (body: object) => new Response(JSON.stringify(body), { status: 403 })
    const reads = () => mockFetch.mock.calls.filter(([url]) => url === "/api/v1/workspaces").length
    const open = async (refused: object, later: object[]) => {
      let list: object[] = [WS_A, WS_B]
      mockFetch.mockImplementation(async (url: string) => url === "/api/v1/workspaces" ? new Response(JSON.stringify(list)) : refusal(refused))
      const { result } = renderHook(() => useWorkspace())
      await waitFor(() => expect(result.current.loading).toBe(false))
      expect(reads()).toBe(1)
      list = later
      return result
    }
    const NOT_MEMBER = { error: "Not a member of this workspace", code: "not_workspace_member" }

    it("shows at once that the person was removed, with one read for many refusals", async () => {
      const result = await open(NOT_MEMBER, [WS_B])
      const lists = ["pages", "issues", "crews", "pipelines"].map(name => apiFetch(`/api/v1/${name}?workspace_id=ws-a`))
      // The caller still gets its own answer, with the body unread.
      expect(await (await lists[0]).json()).toEqual(NOT_MEMBER)
      await Promise.all(lists)
      await waitFor(() => expect(result.current.workspaceUnavailable).toBe(true))
      expect(result.current.workspaceId).toBe("ws-a")
      expect(reads()).toBe(2)
      // Nothing more goes out for the workspace, so nothing can be refused again.
      await expect(apiFetch("/api/v1/pages?workspace_id=ws-a")).rejects.toThrow(WorkspaceUnavailableError)
      expect(reads()).toBe(2)
    })

    it("does not ask again while the list still has the workspace", async () => {
      const result = await open(NOT_MEMBER, [WS_A, WS_B])
      await apiFetch("/api/v1/pages?workspace_id=ws-a")
      await waitFor(() => expect(reads()).toBe(2))
      await act(() => new Promise(done => setTimeout(done, 30)))
      expect(reads()).toBe(2)
      expect(result.current.workspaceUnavailable).toBe(false)
    })

    it("leaves a refusal for another reason to the page", async () => {
      const result = await open({ error: "Forbidden" }, [WS_B])
      expect((await apiFetch("/api/v1/pages?workspace_id=ws-a")).status).toBe(403)
      await act(() => new Promise(done => setTimeout(done, 30)))
      expect(reads()).toBe(1)
      expect(result.current.workspaceUnavailable).toBe(false)
    })
  })

  it("reads Page colors without starting another workspace request", () => {
    const { result } = renderHook(() => useWorkspacePagesTheme("ws-a"))
    expect(result.current).toBeUndefined()
    expect(mockFetch).not.toHaveBeenCalled()
  })

  it("does not rewrite persistence when reselecting the active workspace", async () => {
    mockFetch.mockResolvedValue({ ok: true, json: async () => [WS_A, WS_B] })
    const { result } = renderHook(() => useWorkspace())
    await waitFor(() => expect(result.current.loading).toBe(false))
    vi.mocked(window.localStorage.setItem).mockClear()
    act(() => result.current.setWorkspaceId("ws-a"))
    expect(result.current.workspaceId).toBe("ws-a")
    expect(window.localStorage.setItem).not.toHaveBeenCalled()
  })

  it("retains the workspace until an unsaved-edit guard allows its retry", async () => {
    mockFetch.mockResolvedValue({ ok: true, json: async () => [WS_A, WS_B] })
    const { result } = renderHook(() => useWorkspace())
    await waitFor(() => expect(result.current.loading).toBe(false))
    let retry!: () => void
    const unregister = registerNavigationGuard((resume) => { retry = resume; return false })
    try {
      act(() => result.current.setWorkspaceId("ws-b"))
      expect(result.current.workspaceId).toBe("ws-a")
      expect(storage.get("crewship.workspaceId")).toBe("ws-a")
      unregister()
      act(() => retry())
      expect(result.current.workspaceId).toBe("ws-b")
      expect(storage.get("crewship.workspaceId")).toBe("ws-b")
    } finally { unregister() }
  })

  it("does not switch or overwrite selection when a refresh omits its workspace", async () => {
    storage.set("crewship.workspaceId", "ws-b")
    mockFetch.mockResolvedValueOnce({ok:true,json:async()=>[WS_A,WS_B]})
    const {result}=renderHook(()=>useWorkspace())
    await waitFor(()=>expect(result.current.workspaceId).toBe("ws-b"))
    mockFetch.mockResolvedValueOnce({ok:true,json:async()=>[WS_A]})
    await act(async()=>{await result.current.refresh()})
    expect(result.current.workspaceId).toBe("ws-b")
    expect(storage.get("crewship.workspaceId")).toBe("ws-b")
    expect(result.current.workspace).toBeNull()
    expect(result.current.workspaceUnavailable).toBe(true)
    expect(result.current.role).toBeNull()
    mockFetch.mockResolvedValueOnce({ok:true,json:async()=>[WS_A,WS_B]})
    await act(async()=>{await result.current.refresh()})
    expect(result.current.workspace).toEqual(WS_B)
  })

  it("keeps an unavailable selection through an empty reply and failed retry", async () => {
    storage.set("crewship.workspaceId", "ws-b")
    mockFetch.mockResolvedValueOnce({ok:true,json:async()=>[WS_B]})
    const {result}=renderHook(()=>useWorkspace())
    await waitFor(()=>expect(result.current.workspaceId).toBe("ws-b"))
    mockFetch.mockResolvedValueOnce({ok:true,json:async()=>[]})
    await act(async()=>{await result.current.refresh()})
    let finish!: (response: {ok:boolean;status:number})=>void
    mockFetch.mockReturnValueOnce(new Promise(resolve=>{finish=resolve}))
    let retry!: Promise<void>
    act(()=>{retry=result.current.refresh()})
    expect(result.current.workspaceUnavailable).toBe(true)
    expect(result.current.loading).toBe(false)
    expect(result.current.workspaceId).toBe("ws-b")
    await act(async()=>{finish({ok:false,status:500});await retry})
    expect(result.current.workspaceId).toBe("ws-b")
    expect(result.current.workspaceUnavailable).toBe(true)
    expect(result.current.error).toBe(true)
    expect(storage.get("crewship.workspaceId")).toBe("ws-b")
  })

  it("does not accept a previous identity's late directory response", async () => {
    storage.set("crewship.workspaceId", "ws-a")
    let oldReply!: (response: {ok:boolean;json:()=>Promise<unknown>})=>void
    mockFetch.mockReturnValueOnce(new Promise(resolve=>{oldReply=resolve}))
      .mockResolvedValueOnce({ok:true,json:async()=>[WS_B]})
    const {result}=renderHook(()=>useWorkspace())
    act(()=>bindWorkspaceSession("new-session-user"))
    await waitFor(()=>expect(result.current.workspaces).toEqual([WS_B]))
    await act(async()=>{oldReply({ok:true,json:async()=>[WS_A]});await Promise.resolve()})
    expect(result.current.workspaces).toEqual([WS_B])
    expect(result.current.workspaceId).toBe("ws-b")
    expect(result.current.workspaceUnavailable).toBe(false)
    expect(result.current.role).toBe("MEMBER")
    act(()=>bindWorkspaceSession(null))
    expect(result.current.workspaceId).toBeNull()
    expect(result.current.workspaces).toEqual([])
  })

  it("keeps a separate workspace preference for each authenticated account", async () => {
    storage.set("crewship.workspaceId", "foreign-legacy-workspace")
    storage.set("crewship.workspaceId:alice", "ws-b")
    storage.set("crewship.workspaceId:bob", "removed-workspace")
    mockFetch.mockResolvedValueOnce({ok:true,json:async()=>[WS_A,WS_B]})
      .mockResolvedValueOnce({ok:true,headers:new Headers({"X-Workspace-Directory-Complete":"true"}),json:async()=>[WS_A]})
      .mockResolvedValueOnce({ok:true,json:async()=>[WS_A,WS_B]})
    act(()=>bindWorkspaceSession("alice"))
    const {result}=renderHook(()=>useWorkspace())
    await waitFor(()=>expect(result.current.workspaceId).toBe("ws-b"))
    act(()=>bindWorkspaceSession("bob"))
    await waitFor(()=>expect(result.current.loading).toBe(false))
    expect(result.current.workspaceId).toBe("ws-a")
    expect(result.current.workspaceUnavailable).toBe(false)
    expect(storage.get("crewship.workspaceId:bob")).toBe("ws-a")
    expect(storage.get("crewship.workspaceId:alice")).toBe("ws-b")
    act(()=>bindWorkspaceSession("alice"))
    await waitFor(()=>expect(result.current.loading).toBe(false))
    expect(result.current.workspaceId).toBe("ws-b")
  })

  it("reads updated settings after the initial workspace request has finished", async () => {
    let resolve!: (value: { ok: boolean; json: () => Promise<unknown> }) => void
    mockFetch.mockReturnValueOnce(new Promise(done => { resolve = done }))
      .mockResolvedValueOnce({ ok: true, json: async () => [{ ...WS_A, name: "Updated" }] })
    const { result } = renderHook(() => useWorkspace())
    let refreshed!: Promise<void>
    act(() => { refreshed = refreshWorkspaceSettings() })
    expect(mockFetch).toHaveBeenCalledTimes(1)
    await act(async () => {
      resolve({ ok: true, json: async () => [WS_A] })
      await refreshed
    })
    expect(mockFetch).toHaveBeenCalledTimes(2)
    expect(result.current.workspace?.name).toBe("Updated")
  })

  it("coalesces palette events and reads again after an older request", async () => {
    type Reply = { ok: boolean; json: () => Promise<unknown> }
    let first!: (value: Reply) => void
    let second!: (value: Reply) => void
    mockFetch.mockReturnValueOnce(new Promise<Reply>(resolve => { first = resolve }))
    mockFetch.mockReturnValueOnce(new Promise<Reply>(resolve => { second = resolve }))
    const { result } = renderHook(() => useWorkspacePagesTheme("ws-a"))
    await act(async () => {
      const initial = refreshWorkspaceSettings()
      const latest = refreshWorkspaceSettings()
      expect(latest).toBe(initial)
      first({ ok: true, json: async () => [{ ...WS_A, pages_theme: { accent: "#111111" } }] })
      await waitFor(() => expect(mockFetch).toHaveBeenCalledTimes(2))
      second({ ok: true, json: async () => [{ ...WS_A, pages_theme: { accent: "#abcdef" } }] })
      await latest
    })
    expect(result.current?.accent).toBe("#abcdef")
    expect(mockFetch).toHaveBeenCalledTimes(2)
  })

  it("keeps the active workspace mounted during a background palette refresh", async () => {
    mockFetch.mockResolvedValueOnce({ ok: true, json: async () => [WS_A] })
    const { result } = renderHook(() => useWorkspace())
    await waitFor(() => expect(result.current.loading).toBe(false))
    let complete!: (value: { ok: boolean; json: () => Promise<unknown> }) => void
    mockFetch.mockReturnValueOnce(new Promise(resolve => { complete = resolve }))
    let refreshed!: Promise<void>
    act(() => { refreshed = refreshWorkspaceSettings() })
    expect(result.current.loading).toBe(false)
    expect(result.current.workspaceId).toBe("ws-a")
    await act(async () => {
      complete({ ok: true, json: async () => [{ ...WS_A, pages_theme: { accent: "#abcdef" } }] })
      await refreshed
    })
    expect(result.current.workspace?.pages_theme?.accent).toBe("#abcdef")
  })

  it("starts in loading state", () => {
    mockFetch.mockReturnValue(new Promise(() => {}))
    const { result } = renderHook(() => useWorkspace())
    expect(result.current.loading).toBe(true)
    expect(result.current.workspaceId).toBeNull()
    expect(result.current.workspaces).toEqual([])
    expect(result.current.workspace).toBeNull()
    expect(result.current.role).toBeNull()
  })

  it("fetches workspaces and selects the first as default", async () => {
    mockFetch.mockResolvedValue({ ok: true, json: async () => [WS_A, WS_B] })

    const { result } = renderHook(() => useWorkspace())

    await waitFor(() => expect(result.current.loading).toBe(false))

    expect(result.current.workspaceId).toBe("ws-a")
    expect(result.current.role).toBe("OWNER")
    expect(result.current.workspace).toEqual(WS_A)
    expect(result.current.workspaces).toEqual([WS_A, WS_B])
  })

  // #1034 — the API's currentUserCapabilities ride along on the selected
  // workspace; older backends without the field degrade to null.
  it("exposes the selected workspace's capability grants", async () => {
    mockFetch.mockResolvedValue({
      ok: true,
      json: async () => [
        { ...WS_A, currentUserCapabilities: ["chat", "credential.rotate"] },
        WS_B, // no field — older backend shape
      ],
    })

    const { result } = renderHook(() => useWorkspace())
    await waitFor(() => expect(result.current.loading).toBe(false))

    expect(result.current.capabilities).toEqual(["chat", "credential.rotate"])

    act(() => result.current.setWorkspaceId("ws-b"))
    expect(result.current.capabilities).toBeNull()
  })

  it("handles empty workspaces array", async () => {
    mockFetch.mockResolvedValue({ ok: true, json: async () => [] })
    const { result } = renderHook(() => useWorkspace())
    await waitFor(() => expect(result.current.loading).toBe(false))
    expect(result.current.workspaceId).toBeNull()
    expect(result.current.role).toBeNull()
    expect(result.current.workspaces).toEqual([])
  })

  it("keeps a persisted selection fail closed when its directory returns 404", async () => {
    storage.set("crewship.workspaceId", "ws-a")
    mockFetch.mockResolvedValue({ ok: false, status: 404 })
    const { result } = renderHook(() => useWorkspace())
    await waitFor(() => expect(result.current.loading).toBe(false))
    expect(result.current.workspaceId).toBe("ws-a")
    expect(result.current.workspaceUnavailable).toBe(true)
    expect(result.current.role).toBeNull()
    expect(result.current.capabilities).toBeNull()
    expect(result.current.error).toBeTruthy()
    mockFetch.mockClear()
    await expect(workspaceFetch("/api/v1/pages?workspace_id=ws-a", { method: "POST" }))
      .rejects.toBeInstanceOf(WorkspaceUnavailableError)
    expect(mockFetch).not.toHaveBeenCalled()
  })

  it("handles API error response", async () => {
    mockFetch.mockResolvedValue({ ok: false, status: 500 })
    const { result } = renderHook(() => useWorkspace())
    await waitFor(() => expect(result.current.loading).toBe(false))
    expect(result.current.workspaceId).toBeNull()
    expect(result.current.workspaces).toEqual([])
  })

  it("handles network error", async () => {
    mockFetch.mockRejectedValue(new Error("Network error"))
    const { result } = renderHook(() => useWorkspace())
    await waitFor(() => expect(result.current.loading).toBe(false))
    expect(result.current.workspaceId).toBeNull()
  })

  it("calls /api/v1/workspaces endpoint", async () => {
    mockFetch.mockResolvedValue({ ok: true, json: async () => [] })
    renderHook(() => useWorkspace())
    await waitFor(() => expect(mockFetch).toHaveBeenCalledWith("/api/v1/workspaces", expect.objectContaining({ credentials: "include" })))
  })

  it("handles workspace with null role", async () => {
    mockFetch.mockResolvedValue({
      ok: true,
      json: async () => [{ ...WS_A, currentUserRole: null }],
    })
    const { result } = renderHook(() => useWorkspace())
    await waitFor(() => expect(result.current.loading).toBe(false))
    expect(result.current.workspaceId).toBe("ws-a")
    expect(result.current.role).toBeNull()
  })

  it("setWorkspaceId switches the active workspace and updates role", async () => {
    mockFetch.mockResolvedValue({ ok: true, json: async () => [WS_A, WS_B] })
    const { result } = renderHook(() => useWorkspace())
    await waitFor(() => expect(result.current.loading).toBe(false))

    act(() => result.current.setWorkspaceId("ws-b"))

    expect(result.current.workspaceId).toBe("ws-b")
    expect(result.current.role).toBe("MEMBER")
    expect(result.current.workspace).toEqual(WS_B)
  })

  it("setWorkspaceId is a no-op for an unknown id", async () => {
    mockFetch.mockResolvedValue({ ok: true, json: async () => [WS_A, WS_B] })
    const { result } = renderHook(() => useWorkspace())
    await waitFor(() => expect(result.current.loading).toBe(false))

    act(() => result.current.setWorkspaceId("does-not-exist"))

    expect(result.current.workspaceId).toBe("ws-a")
  })

  it("persists the selected workspace id to localStorage", async () => {
    mockFetch.mockResolvedValue({ ok: true, json: async () => [WS_A, WS_B] })
    const { result } = renderHook(() => useWorkspace())
    await waitFor(() => expect(result.current.loading).toBe(false))

    act(() => result.current.setWorkspaceId("ws-b"))

    expect(window.localStorage.getItem("crewship.workspaceId")).toBe("ws-b")
  })

  it("restores the persisted workspace id on next mount", async () => {
    window.localStorage.setItem("crewship.workspaceId", "ws-b")
    mockFetch.mockResolvedValue({ ok: true, json: async () => [WS_A, WS_B] })

    const { result } = renderHook(() => useWorkspace())
    await waitFor(() => expect(result.current.loading).toBe(false))

    expect(result.current.workspaceId).toBe("ws-b")
    expect(result.current.role).toBe("MEMBER")
  })

  it("recovers a stale persisted workspace on initial load", async () => {
    window.localStorage.setItem("crewship.workspaceId", "ws-gone")
    mockFetch.mockResolvedValue({ ok: true, headers:new Headers({"X-Workspace-Directory-Complete":"true"}), json: async () => [WS_A, WS_B] })

    const { result } = renderHook(() => useWorkspace())
    await waitFor(() => expect(result.current.loading).toBe(false))

    expect(result.current.workspaceId).toBe("ws-a")
    expect(result.current.workspaceUnavailable).toBe(false)
    act(() => result.current.setWorkspaceId("ws-a"))
    expect(result.current.workspaceId).toBe("ws-a")
    expect(result.current.workspaceUnavailable).toBe(false)
  })

  it("recovers a removed cold preference on Retry after the first request fails",async()=>{
    storage.set("crewship.workspaceId","ws-gone")
    mockFetch.mockResolvedValueOnce({ok:false,status:503})
    const {result}=renderHook(()=>useWorkspace())
    await waitFor(()=>expect(result.current.error).toBe(true))
    mockFetch.mockResolvedValueOnce({ok:true,headers:new Headers({"X-Workspace-Directory-Complete":"true"}),json:async()=>[WS_A]})
    await act(async()=>{await result.current.refresh()})
    expect(result.current.workspaceId).toBe("ws-a")
    expect(result.current.workspaceUnavailable).toBe(false)
  })

  it("migrates a legacy preference only after this account's directory authorizes it",async()=>{
    storage.set("crewship.workspaceId","ws-b")
    mockFetch.mockResolvedValue({ok:true,json:async()=>[WS_A,WS_B]})
    act(()=>bindWorkspaceSession("new-account"))
    const {result}=renderHook(()=>useWorkspace())
    await waitFor(()=>expect(result.current.loading).toBe(false))
    expect(result.current.workspaceId).toBe("ws-b")
    expect(storage.get("crewship.workspaceId:new-account")).toBe("ws-b")
    expect(storage.has("crewship.workspaceId")).toBe(false)
  })

  it("preserves a cold persisted selection when the server reports a partial directory",async()=>{
    storage.set("crewship.workspaceId","ws-b")
    mockFetch.mockResolvedValue({ok:true,headers:new Headers({"X-Workspace-Directory-Complete":"false"}),json:async()=>[WS_A]})
    const {result}=renderHook(()=>useWorkspace())
    await waitFor(()=>expect(result.current.loading).toBe(false))
    expect(result.current.workspaceId).toBe("ws-b")
    expect(result.current.workspaceUnavailable).toBe(true)
    expect(storage.get("crewship.workspaceId")).toBe("ws-b")
  })

  it("keeps the open workspace when a later partial directory leaves it out, and lets it go when a complete one does", async () => {
    const answer = (complete: string, rows: object[]) => ({ ok: true, headers: new Headers({ "X-Workspace-Directory-Complete": complete }), json: async () => rows })
    storage.set("crewship.workspaceId", "ws-b")
    mockFetch.mockResolvedValueOnce(answer("true", [WS_A, WS_B]))
    const { result } = renderHook(() => useWorkspace())
    await waitFor(() => expect(result.current.loading).toBe(false))
    mockFetch.mockResolvedValueOnce(answer("false", [WS_A]))
    await act(() => result.current.refresh())
    expect(result.current.workspaceUnavailable).toBe(false)
    expect(result.current.workspace).toEqual(WS_B)
    mockFetch.mockResolvedValueOnce(answer("true", [WS_A]))
    await act(() => result.current.refresh())
    expect(result.current.workspaceId).toBe("ws-b")
    expect(result.current.workspaceUnavailable).toBe(true)
  })

  it.each([{ error: "proxy" }, null, "ok"])("an answer that is not a list (%j) is a failed read, not an empty list", async body => {
    mockFetch.mockResolvedValueOnce({ ok: true, json: async () => body })
    const { result } = renderHook(() => useWorkspace())
    await waitFor(() => expect(result.current.loading).toBe(false))
    expect(result.current.error).toBe(true)
    mockFetch.mockResolvedValueOnce({ ok: true, json: async () => [WS_A] })
    await act(() => result.current.refresh())
    expect(result.current.workspace).toEqual(WS_A)
    mockFetch.mockResolvedValueOnce({ ok: true, json: async () => body })
    await act(() => result.current.refresh())
    expect(result.current.workspace).toEqual(WS_A)
    expect(result.current.workspaceUnavailable).toBe(false)
  })

  it("shares state across hook instances (module-level store)", async () => {
    mockFetch.mockResolvedValue({ ok: true, json: async () => [WS_A, WS_B] })

    const { result: a } = renderHook(() => useWorkspace())
    const { result: b } = renderHook(() => useWorkspace())
    await waitFor(() => expect(a.current.loading).toBe(false))

    act(() => a.current.setWorkspaceId("ws-b"))

    expect(b.current.workspaceId).toBe("ws-b")
    expect(b.current.workspace).toEqual(WS_B)
  })

  it("refresh re-fetches and picks up new workspaces", async () => {
    mockFetch.mockResolvedValueOnce({ ok: true, json: async () => [WS_A] })
    const { result } = renderHook(() => useWorkspace())
    await waitFor(() => expect(result.current.loading).toBe(false))
    expect(result.current.workspaces).toEqual([WS_A])

    mockFetch.mockResolvedValueOnce({ ok: true, json: async () => [WS_A, WS_B] })
    await act(async () => {
      await result.current.refresh()
    })

    expect(result.current.workspaces).toEqual([WS_A, WS_B])
  })
})

describe("the workspace list and the account signed in", () => {
  const ok = { ok: true, status: 200, json: async () => [WS_A] }
  const refused = (status: number, retryAfter?: string) => ({ ok: false, status, headers: new Headers(retryAfter ? { "Retry-After": retryAfter } : {}) })
  const pass = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms))
  beforeEach(() => {
    vi.useFakeTimers()
    mockFetch.mockReset()
    _resetWorkspaceStoreForTests()
  })
  afterEach(() => { vi.useRealTimers() })

  function signedIn() {
    act(() => bindWorkspaceSession("alice"))
    return renderHook(() => useWorkspace()).result
  }

  it("does not repeat a 401", async () => {
    mockFetch.mockImplementation(async () => new Response("{}", { status: 401 }))
    signedIn()
    await pass(100)
    const sent = mockFetch.mock.calls.length
    await pass(30_000)
    expect(mockFetch).toHaveBeenCalledTimes(sent)
  })

  it("sends nothing more once the person signed out", async () => {
    mockFetch.mockResolvedValue(refused(500))
    const result = signedIn()
    await pass(100)
    act(() => bindWorkspaceSession(null))
    await pass(30_000)
    expect(mockFetch).toHaveBeenCalledTimes(1)
    expect(result.current).toMatchObject({ loading: false, workspaceId: null })
  })

  describe("an answer about the session", () => {
    const denied = (reason: string) => new Response(JSON.stringify({ error: reason }), { status: 401 })
    let expired: Mock<(event: Event) => void>
    let posted: ReturnType<typeof vi.spyOn>
    beforeEach(() => {
      expired = vi.fn<(event: Event) => void>()
      window.addEventListener("auth:session-expired", expired)
      posted = vi.spyOn(BroadcastChannel.prototype, "postMessage")
    })
    afterEach(() => {
      window.removeEventListener("auth:session-expired", expired)
      vi.restoreAllMocks()
    })

    it.each(["session_revoked", "session_invalid", "session_expired"])("of the account before (%s) does not end the session of the new one", async (reason) => {
      let late!: (response: Response) => void
      mockFetch.mockResolvedValueOnce(refused(503))
        .mockReturnValueOnce(new Promise((resolve) => { late = resolve }))
        .mockResolvedValue({ ok: true, status: 200, json: async () => [WS_B] })
      const result = signedIn()
      await pass(3_000)
      expect(mockFetch).toHaveBeenCalledTimes(2)
      act(() => bindWorkspaceSession("bob"))
      await pass(100)
      late(denied(reason))
      await pass(30_000)
      expect(result.current).toMatchObject({ loading: false, error: false, workspaces: [WS_B] })
      expect(mockFetch).toHaveBeenCalledTimes(3)
      expect(expired).not.toHaveBeenCalled()
      expect(posted).not.toHaveBeenCalled()
      expect(mockFetch.mock.calls[1][1].signal.aborted).toBe(true)
    })

    it("of the account signed in now still ends it, also on a later try", async () => {
      mockFetch.mockResolvedValueOnce(refused(503)).mockImplementation(async () => denied("session_revoked"))
      signedIn()
      await pass(3_000)
      expect(mockFetch).toHaveBeenCalledTimes(2)
      expect(expired).toHaveBeenCalledOnce()
      expect(posted).toHaveBeenCalledWith({ type: "session-expired", reason: "session_revoked" })
    })
  })

  it("keeps a later Retry a single request", async () => {
    mockFetch.mockResolvedValue(refused(500))
    const result = signedIn()
    await pass(30_000)
    expect(result.current.error).toBe(true)
    mockFetch.mockClear()
    await act(() => result.current.refresh())
    expect(mockFetch).toHaveBeenCalledTimes(1)
  })

  it("starts by itself again when the shell that held it is gone", async () => {
    mockFetch.mockResolvedValue(ok)
    const release = holdWorkspaceLoad()
    renderHook(() => useWorkspace())
    await pass(100)
    expect(mockFetch).not.toHaveBeenCalled()
    release()
    const { result } = renderHook(() => useWorkspace())
    await pass(100)
    expect(result.current.workspaceId).toBe("ws-a")
  })
})

// The subscribe-only reader exists so a leaf component — AgentAvatar renders
// in ~30 places — can scope a background write to the workspace without every
// avatar on the page becoming something that can fire GET /api/v1/workspaces.
describe("useCurrentWorkspaceId", () => {
  beforeEach(() => {
    mockFetch.mockReset()
    _resetWorkspaceStoreForTests()
  })

  it("does not trigger the workspace load", async () => {
    mockFetch.mockResolvedValue({ ok: true, json: async () => [WS_A] })
    const { result } = renderHook(() => useCurrentWorkspaceId())

    // Give the effect that useWorkspace() would have run a chance to fire.
    await act(async () => {
      await Promise.resolve()
    })

    expect(mockFetch).not.toHaveBeenCalled()
    expect(result.current).toBeNull()
  })

  it("reports the id once whoever owns the load has it", async () => {
    mockFetch.mockResolvedValue({ ok: true, json: async () => [WS_A, WS_B] })
    const reader = renderHook(() => useCurrentWorkspaceId())
    const owner = renderHook(() => useWorkspace())

    await waitFor(() => expect(owner.result.current.loading).toBe(false))
    expect(reader.result.current).toBe("ws-a")

    act(() => owner.result.current.setWorkspaceId("ws-b"))
    expect(reader.result.current).toBe("ws-b")
  })
})
