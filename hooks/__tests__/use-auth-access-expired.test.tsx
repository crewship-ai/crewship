import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { renderHook, waitFor } from "@testing-library/react"
import { AuthProvider, sessionRetryPolicy, useAuth } from "@/hooks/use-auth"
import { _resetRefreshInflightForTesting } from "@/lib/api-fetch"

const live = { user: { id: "u1", name: "Test", email: "test@example.com", avatar_url: "", is_instance_admin: false }, expires: "2099-01-01T00:00:00Z" }
const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } })

/** A server whose access cookie ran out; `refresh` answers the rotations in turn. */
function serve(refresh: number[]) {
  let access = false
  const calls: string[] = []
  vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL) => {
    const path = new URL(String(input), "http://localhost").pathname
    calls.push(path)
    if (path === "/api/auth/session") return json(access ? live : {})
    if (path === "/api/auth/token/refresh") {
      const status = refresh.shift() ?? 401
      access = status === 200
      return json(access ? {} : { error: "session_expired" }, status)
    }
    return json({})
  }))
  return calls
}

const base = sessionRetryPolicy.baseMs
beforeEach(() => { _resetRefreshInflightForTesting(); sessionRetryPolicy.baseMs = 1; window.history.replaceState({}, "", "/artifacts") })
afterEach(() => { sessionRetryPolicy.baseMs = base; vi.unstubAllGlobals(); window.history.replaceState({}, "", "/") })

const statuses = () => {
  const seen: string[] = []
  const hook = renderHook(() => { const auth = useAuth(); seen.push(auth.status); return auth }, { wrapper: AuthProvider })
  return { seen, hook }
}

it("opens signed in when only the short access cookie ran out", async () => {
  serve([200])
  const { seen, hook } = statuses()
  await waitFor(() => expect(hook.result.current.status).toBe("authenticated"))
  expect(seen).not.toContain("unauthenticated") // which would send the person to the login page
})

it("does not sign anybody out while the refresh is unavailable", async () => {
  serve([503, 200])
  const { seen, hook } = statuses()
  await waitFor(() => expect(hook.result.current.status).toBe("authenticated"))
  expect(seen).not.toContain("unauthenticated")
})

it("is signed out once the refresh is refused", async () => {
  const calls = serve([401])
  const { hook } = statuses()
  await waitFor(() => expect(hook.result.current.status).toBe("unauthenticated"))
  expect(calls.filter(p => p.endsWith("/refresh"))).toHaveLength(1)
})

it("leaves the login page alone", async () => {
  window.history.replaceState({}, "", "/login")
  const calls = serve([200])
  const { hook } = statuses()
  await waitFor(() => expect(hook.result.current.status).toBe("unauthenticated"))
  expect(calls).not.toContain("/api/auth/token/refresh")
})
