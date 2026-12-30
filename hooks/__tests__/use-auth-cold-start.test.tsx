import { useLayoutEffect } from "react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { act, renderHook, waitFor } from "@testing-library/react"
import { AuthProvider, useAuth } from "@/hooks/use-auth"
import { _resetWorkspaceStoreForTests, bindWorkspaceSession, holdWorkspaceLoad, useWorkspace } from "@/hooks/use-workspace"
import { _resetRefreshInflightForTesting, apiFetch } from "@/lib/api-fetch"
import { setWorkspaceRequestSession } from "@/lib/workspace-availability"

const live = { user: { id: "u1", name: "Test", email: "test@example.com", avatar_url: "", is_instance_admin: false }, expires: "2099-01-01T00:00:00Z" }
const workspace = { id: "w1", name: "Home", slug: "home", role: "OWNER" }
const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } })
const ended = vi.fn()

beforeEach(() => {
  _resetRefreshInflightForTesting()
  _resetWorkspaceStoreForTests()
  setWorkspaceRequestSession(null)
  ended.mockReset()
  window.addEventListener("auth:session-expired", ended)
  window.history.replaceState({}, "", "/")
})
afterEach(() => { window.removeEventListener("auth:session-expired", ended); setWorkspaceRequestSession(null); vi.unstubAllGlobals() })

// The access cookie ran out overnight, the refresh is still good, and one request sent before anybody was known to
// be signed in is answered only after the page has opened.
it.each(["session_expired", "session_revoked"])("opens signed in although a request from before answers 401 late: %s", async (error) => {
  let access = false
  let refreshes = 0
  let answerEarly!: (response: Response) => void
  const calls: string[] = []
  vi.stubGlobal("fetch", vi.fn((input: RequestInfo | URL) => {
    const path = new URL(String(input), "http://localhost").pathname
    calls.push(path)
    if (path === "/api/v1/users/me") return new Promise<Response>((resolve) => { answerEarly = resolve })
    if (path === "/api/auth/session") return Promise.resolve(json(access ? live : {}))
    if (path === "/api/auth/token/refresh") { refreshes++; access = true; return Promise.resolve(json({})) }
    if (path === "/api/v1/workspaces") return Promise.resolve(access ? json([workspace]) : json({ error: "session_expired" }, 401))
    return Promise.resolve(json({}))
  }))
  const early = apiFetch("/api/v1/users/me")
  const seen: string[] = []
  // What the dashboard layout does with the answer.
  const useOpened = () => {
    const auth = useAuth()
    seen.push(auth.status)
    const user = auth.session?.user.id ?? null
    useLayoutEffect(() => {
      if (auth.status === "loading") return holdWorkspaceLoad()
      bindWorkspaceSession(user)
    }, [auth.status, user])
    return { auth, workspace: useWorkspace() }
  }
  const { result } = renderHook(useOpened, { wrapper: AuthProvider })
  await waitFor(() => expect(result.current.workspace.workspaces).toHaveLength(1))
  await act(async () => { answerEarly(json({ error }, 401)); expect((await early).status).toBe(401) })
  await act(async () => { await new Promise((resolve) => setTimeout(resolve, 20)) })
  expect(result.current.auth.status).toBe("authenticated")
  expect(result.current.workspace.workspaces).toHaveLength(1)
  expect(seen).not.toContain("unauthenticated")
  expect(ended).not.toHaveBeenCalled()
  expect(refreshes).toBe(1)
  expect(calls.filter((path) => path === "/api/v1/workspaces")).toHaveLength(1)
})
