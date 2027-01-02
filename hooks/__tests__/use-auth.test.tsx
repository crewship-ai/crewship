import { describe, it, expect, vi, beforeEach, afterEach } from "vitest"
import React from "react"
import { renderHook, act, waitFor } from "@testing-library/react"

import { AuthProvider, useAuth, useSession, sessionRetryPolicy } from "@/hooks/use-auth"

// jsdom has no IndexedDB; the slot has its own tests in a browser.
vi.mock("@/lib/browser-sign-in", async original => ({
  ...await original<typeof import("@/lib/browser-sign-in")>(),
  beginSignIn: async () => ({ address: "", slot: "s".repeat(43), n: 4, revision: "r", attempt: "t".repeat(43) }), keepSignIn: async () => "kept", settleSignIn: async () => true,
}))

function retryable(status: number): Response {
  return {
    ok: false,
    status,
    headers: { get: () => null },
    json: async () => ({}),
  } as unknown as Response
}

function okJSON(body: unknown): Response {
  return {
    ok: true,
    status: 200,
    json: async () => body,
  } as unknown as Response
}

function errJSON(status: number, body: unknown): Response {
  return {
    ok: false,
    status,
    json: async () => body,
  } as unknown as Response
}

function errNoJSON(status: number): Response {
  return {
    ok: false,
    status,
    json: async () => {
      throw new Error("not json")
    },
  } as unknown as Response
}

const wrapper = ({ children }: { children: React.ReactNode }) => (
  <AuthProvider>{children}</AuthProvider>
)

describe("useAuth / AuthProvider", () => {
  let mockFetch: ReturnType<typeof vi.fn<(...args: unknown[]) => unknown>>

  // Snapshot the retry policy so we can collapse the backoff to ~0ms for
  // fast, deterministic tests and restore it afterwards.
  const realPolicy = { ...sessionRetryPolicy }

  beforeEach(() => {
    vi.stubGlobal("confirm", () => false)
    mockFetch = vi.fn<(...args: unknown[]) => unknown>()
    // No refresh cookie either; the queue below answers everything else.
    vi.stubGlobal("fetch", (...args: unknown[]) => String(args[0]).endsWith("/api/auth/token/refresh") ? Promise.resolve(errJSON(401, { error: "no_credentials" })) : mockFetch(...args))
    sessionRetryPolicy.baseMs = 1
    sessionRetryPolicy.capMs = 2
    sessionRetryPolicy.maxAttempts = 4
  })

  afterEach(() => {
    vi.unstubAllGlobals()
    Object.assign(sessionRetryPolicy, realPolicy)
  })

  it("throws when useAuth is called outside a provider", () => {
    // Vitest catches the render-time throw and surfaces it via result.error.
    expect(() => renderHook(() => useAuth())).toThrow(/AuthProvider/)
  })

  it("starts 'loading' and transitions to 'authenticated' on a valid session", async () => {
    mockFetch.mockResolvedValueOnce(
      okJSON({ user: { id: "u1", name: "A", email: "a@b" }, expires: "2026-05-01" }),
    )

    const { result } = renderHook(() => useAuth(), { wrapper })
    // Starts loading.
    expect(result.current.status).toBe("loading")

    await waitFor(() => expect(result.current.status).toBe("authenticated"))
    expect(result.current.session?.user.id).toBe("u1")
  })

  it("becomes 'unauthenticated' on non-OK session response", async () => {
    mockFetch.mockResolvedValueOnce(errNoJSON(401))

    const { result } = renderHook(() => useAuth(), { wrapper })
    await waitFor(() => expect(result.current.status).toBe("unauthenticated"))
    expect(result.current.session).toBeNull()
  })

  it("rejects a session payload that fails Zod validation", async () => {
    // Missing required `expires` field — schema should reject.
    mockFetch.mockResolvedValueOnce(okJSON({ user: { id: "u1" } }))

    const { result } = renderHook(() => useAuth(), { wrapper })
    await waitFor(() => expect(result.current.status).toBe("unauthenticated"))
    expect(result.current.session).toBeNull()
  })

  it("reports a cold load that can never reach the backend as unreachable, not signed out (#3787)", async () => {
    // Persistent network error on the very first (cold) load — no session was
    // ever established. Falling back to 'unauthenticated' sent the person to a
    // login form that could not work either; the provider now stays
    // 'loading', reports `unreachable` (the app shows "Crewship is
    // restarting") and keeps trying. use-auth-signed-out.test.tsx covers the
    // retry loop.
    mockFetch.mockRejectedValue(new Error("conn refused"))

    const { result } = renderHook(() => useAuth(), { wrapper })
    await waitFor(() => expect(result.current.unreachable).not.toBeNull())
    expect(result.current.status).toBe("loading")
    expect(result.current.session).toBeNull()
  })

  it("becomes 'unauthenticated' on a 200 with an empty (logged-out) body", async () => {
    // NextAuth returns 200 {} when there's no valid session. That IS a
    // definitive logout — no retry.
    mockFetch.mockResolvedValueOnce(okJSON({}))

    const { result } = renderHook(() => useAuth(), { wrapper })
    await waitFor(() => expect(result.current.status).toBe("unauthenticated"))
    expect(result.current.session).toBeNull()
  })

  describe("refresh-logout resilience", () => {
    const validSession = { user: { id: "u1", name: "A", email: "a@b" }, expires: "2026-05-01" }

    it("keeps the authenticated session when /session is rate-limited (429)", async () => {
      // First load authenticates.
      mockFetch.mockResolvedValueOnce(okJSON(validSession))
      const { result } = renderHook(() => useAuth(), { wrapper })
      await waitFor(() => expect(result.current.status).toBe("authenticated"))

      // A burst of refreshes drains a bucket somewhere and /session 429s on
      // every retry. The session must survive — this is the exact
      // hammer-refresh path that used to log users out.
      mockFetch.mockResolvedValue(retryable(429))
      await act(async () => {
        await result.current.refresh()
      })

      expect(result.current.status).toBe("authenticated")
      expect(result.current.session?.user.id).toBe("u1")
    })

    it("keeps the authenticated session across a transient 503", async () => {
      mockFetch.mockResolvedValueOnce(okJSON(validSession))
      const { result } = renderHook(() => useAuth(), { wrapper })
      await waitFor(() => expect(result.current.status).toBe("authenticated"))

      mockFetch.mockResolvedValue(retryable(503))
      await act(async () => {
        await result.current.refresh()
      })

      expect(result.current.status).toBe("authenticated")
      expect(result.current.session?.user.id).toBe("u1")
    })

    it("recovers a cold load when early 429s give way to a valid session", async () => {
      // Cold page load (F5) that lands on a drained bucket for the first two
      // probes, then succeeds — the user must end up authenticated, never
      // bounced to login.
      mockFetch
        .mockResolvedValueOnce(retryable(429))
        .mockResolvedValueOnce(retryable(429))
        .mockResolvedValueOnce(okJSON(validSession))

      const { result } = renderHook(() => useAuth(), { wrapper })
      await waitFor(() => expect(result.current.status).toBe("authenticated"))
      expect(result.current.session?.user.id).toBe("u1")
    })
  })

  describe("signIn", () => {
    async function setupAuth() {
      // Initial /session call — unauthenticated to start from a clean slate.
      mockFetch.mockResolvedValueOnce(errNoJSON(401))
      const hook = renderHook(() => useAuth(), { wrapper })
      await waitFor(() => expect(hook.result.current.status).toBe("unauthenticated"))
      return hook
    }

    it("fails when the CSRF endpoint is unreachable", async () => {
      const hook = await setupAuth()
      mockFetch.mockRejectedValueOnce(new Error("csrf down"))

      const res = await act(() => hook.result.current.signIn("a@b", "secret"))
      expect(res).toEqual({ ok: false, error: "Failed to get CSRF token" })
    })

    it("fails when CSRF payload is malformed", async () => {
      const hook = await setupAuth()
      mockFetch.mockResolvedValueOnce(okJSON({ nope: true }))

      const res = await act(() => hook.result.current.signIn("a@b", "x"))
      expect(res.ok).toBe(false)
      expect(res.error).toBe("Failed to get CSRF token")
    })

    it("maps CredentialsSignin to a human message", async () => {
      const hook = await setupAuth()
      // CSRF ok, credentials callback returns a CredentialsSignin error.
      mockFetch.mockResolvedValueOnce(okJSON({ csrfToken: "t" }))
      mockFetch.mockResolvedValueOnce(okJSON({ error: "CredentialsSignin" }))

      const res = await act(() => hook.result.current.signIn("a@b", "wrong"))
      expect(res).toEqual({ ok: false, error: "Invalid email or password" })
    })

    it("tells a suspended person whom to ask", async () => {
      const hook = await setupAuth()
      // CSRF ok, credentials callback refuses a suspended account.
      mockFetch.mockResolvedValueOnce(okJSON({ csrfToken: "t" }))
      mockFetch.mockResolvedValueOnce(okJSON({ error: "AccountSuspended" }))

      const res = await act(() => hook.result.current.signIn("a@b", "wrong"))
      expect(res).toEqual({ ok: false, error: "This account is suspended. Contact the person who administers this Crewship server." })
    })

    it("passes through other server-side error codes", async () => {
      const hook = await setupAuth()
      mockFetch.mockResolvedValueOnce(okJSON({ csrfToken: "t" }))
      mockFetch.mockResolvedValueOnce(okJSON({ error: "RateLimited" }))

      const res = await act(() => hook.result.current.signIn("a@b", "x"))
      expect(res).toEqual({ ok: false, error: "RateLimited" })
    })

    it("returns error from body on non-OK credentials response", async () => {
      const hook = await setupAuth()
      mockFetch.mockResolvedValueOnce(okJSON({ csrfToken: "t" }))
      mockFetch.mockResolvedValueOnce(errJSON(500, { error: "server boom" }))

      const res = await act(() => hook.result.current.signIn("a@b", "x"))
      expect(res).toEqual({ ok: false, error: "server boom" })
    })

    it("defaults the error message when the body is not JSON", async () => {
      const hook = await setupAuth()
      mockFetch.mockResolvedValueOnce(okJSON({ csrfToken: "t" }))
      mockFetch.mockResolvedValueOnce(errNoJSON(500))

      const res = await act(() => hook.result.current.signIn("a@b", "x"))
      expect(res).toEqual({ ok: false, error: "Login failed" })
    })

    it("returns 'Network error' when the request rejects", async () => {
      const hook = await setupAuth()
      mockFetch.mockResolvedValueOnce(okJSON({ csrfToken: "t" }))
      mockFetch.mockRejectedValueOnce(new Error("timeout"))

      const res = await act(() => hook.result.current.signIn("a@b", "x"))
      expect(res).toEqual({ ok: false, error: "Network error" })
    })

    it("reports another sign-in of this browser without sending the password again", async () => {
      const hook = await setupAuth()
      mockFetch.mockResolvedValueOnce(okJSON({ csrfToken: "t" }))
      mockFetch.mockResolvedValueOnce(errJSON(409, { error: "server words", code: "sign_in_superseded", n: 9 }))
      const asked = mockFetch.mock.calls.length

      const res = await act(() => hook.result.current.signIn("a@b", "x"))
      expect(res).toEqual({ ok: false, changed: true, error: expect.stringContaining("Check who is signed in") })
      expect(mockFetch.mock.calls.length).toBe(asked + 2)
      expect(JSON.parse((mockFetch.mock.calls.at(-1)![1] as RequestInit).body as string).sign_in).toEqual({ slot: "s".repeat(43), n: 4, attempt: "t".repeat(43) })
    })

    it("refreshes the session on success and flips status to authenticated", async () => {
      const hook = await setupAuth()
      mockFetch.mockResolvedValueOnce(okJSON({ csrfToken: "t" }))
      mockFetch.mockResolvedValueOnce(okJSON({})) // credentials endpoint — no error
      // refresh() fires another /session call.
      mockFetch.mockResolvedValueOnce(
        okJSON({ user: { id: "u1", name: "A", email: "a@b" }, expires: "2026-05-01" }),
      )

      const res = await act(() => hook.result.current.signIn("a@b", "ok"))
      expect(res).toEqual({ ok: true })

      await waitFor(() => expect(hook.result.current.status).toBe("authenticated"))
      expect(hook.result.current.session?.user.id).toBe("u1")
    })
  })

  describe("signOut", () => {
    it("POSTs to /signout and clears session state", async () => {
      // Start authenticated.
      mockFetch.mockResolvedValueOnce(
        okJSON({ user: { id: "u1", name: "A", email: "a@b" }, expires: "2026-05-01" }),
      )
      const { result } = renderHook(() => useAuth(), { wrapper })
      await waitFor(() => expect(result.current.status).toBe("authenticated"))

      // signOut: fetch returns 200.
      mockFetch.mockResolvedValueOnce(okJSON({}))
      await act(() => result.current.signOut())

      const [url, init] = mockFetch.mock.calls[1] as [string, RequestInit]
      expect(url).toBe("/api/auth/signout")
      expect(init.method).toBe("POST")
      expect(result.current.status).toBe("unauthenticated")
      expect(result.current.session).toBeNull()
    })

    it("erases the person's unfinished queued edits, and nobody else's", async () => {
      const kept = new Map<string, string>() // happy-dom has no storage here
      vi.stubGlobal("localStorage", {
        get length() { return kept.size }, key: (i: number) => [...kept.keys()][i] ?? null, getItem: (k: string) => kept.get(k) ?? null,
        setItem: (k: string, v: string) => { kept.set(k, v) }, removeItem: (k: string) => { kept.delete(k) },
      })
      const key = (user: string) => `crewship:queued-edit:v1:${JSON.stringify([user, "chat", "item"])}`
      for (const user of ["u1", "u10", "u2"]) localStorage.setItem(key(user), JSON.stringify({ userId: user, content: "private text" }))
      mockFetch.mockResolvedValueOnce(okJSON({ user: { id: "u1", name: "A", email: "a@b" }, expires: "2026-05-01" }))
      const { result } = renderHook(() => useAuth(), { wrapper })
      await waitFor(() => expect(result.current.status).toBe("authenticated"))
      mockFetch.mockResolvedValueOnce(okJSON({}))
      await act(() => result.current.signOut())
      expect(["u1", "u10", "u2"].map(user => localStorage.getItem(key(user)) !== null)).toEqual([false, true, true])
    })

    it("preserves session state when sign-out fetch rejects (network error)", async () => {
      // PR #233 CodeRabbit-driven change: signOut now gates the local
      // reset on a server acknowledgement. On network error the catch
      // arm in hooks/use-auth.tsx returns early so a transient outage
      // doesn't desync this tab from a still-active server session.
      mockFetch.mockResolvedValueOnce(
        okJSON({ user: { id: "u1", name: "A", email: "a@b" }, expires: "2026-05-01" }),
      )
      const { result } = renderHook(() => useAuth(), { wrapper })
      await waitFor(() => expect(result.current.status).toBe("authenticated"))

      mockFetch.mockRejectedValueOnce(new Error("offline"))
      await act(() => result.current.signOut())

      // Local state intentionally untouched — see comment above.
      expect(result.current.status).toBe("authenticated")
      expect(result.current.session?.user.id).toBe("u1")
    })
  })

  describe("useSession", () => {
    it("exposes {data, status} matching the auth context", async () => {
      mockFetch.mockResolvedValueOnce(
        okJSON({ user: { id: "u1", name: "A", email: "a@b" }, expires: "2026-05-01" }),
      )
      const { result } = renderHook(() => useSession(), { wrapper })

      await waitFor(() => expect(result.current.status).toBe("authenticated"))
      expect(result.current.data?.user.id).toBe("u1")
    })
  })
  it("keeps same-user E2 recovery on reload/outage but purges it on acknowledged logout", async () => {
    const proposalKey = 'chat-proposal:["workspace","u1","proposal","card","comment"]'
    const decisionKey = 'chat-decision:["workspace","u1","decision","card","answer"]'
    const foreignKey = 'chat-proposal:["workspace","other","proposal","card","comment"]'
    sessionStorage.setItem(proposalKey, "private draft")
    sessionStorage.setItem(decisionKey, "private answer")
    sessionStorage.setItem(foreignKey, "previous user")
    sessionStorage.setItem("unrelated-preference", "keep")
    mockFetch.mockResolvedValueOnce(okJSON({ user: { id: "u1" }, expires: "2026-12-01" }))
      .mockResolvedValueOnce(errJSON(500, {})).mockResolvedValueOnce(okJSON({}))
    const { result } = renderHook(() => useAuth(), { wrapper })
    await waitFor(() => expect(result.current.status).toBe("authenticated"))
    expect(sessionStorage.getItem(proposalKey)).toBe("private draft")
    expect(sessionStorage.getItem(foreignKey)).toBeNull()
    await act(async () => { await result.current.signOut() })
    expect(sessionStorage.getItem(proposalKey)).toBe("private draft")
    await act(async () => { await result.current.signOut() })
    expect(sessionStorage.getItem(proposalKey)).toBeNull()
    expect(sessionStorage.getItem(decisionKey)).toBeNull()
    expect(sessionStorage.getItem("unrelated-preference")).toBe("keep")
    sessionStorage.clear()
  })

})
