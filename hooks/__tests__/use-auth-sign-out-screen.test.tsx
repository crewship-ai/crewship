import React from "react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { act, render, waitFor } from "@testing-library/react"

const push = vi.hoisted(() => vi.fn())
vi.mock("next/navigation", () => ({ useRouter: () => ({ push }) }))
vi.mock("@/lib/artifact-drafts", () => ({ suspendOtherArtifactDrafts: vi.fn(async () => {}), finishArtifactDraftIdentity: vi.fn(), captureArtifactDrafts: vi.fn(async () => []), removeCapturedArtifactDrafts: vi.fn(async () => {}), captureLegacyLocalDrafts: vi.fn(() => []), removeCapturedLegacyLocalDrafts: vi.fn() }))
vi.mock("@/lib/document-queue", () => ({ suspendOtherDocumentDrafts: vi.fn(async () => {}), captureDocumentDrafts: vi.fn(async () => []), removeCapturedDocumentDrafts: vi.fn(async () => {}) }))
import OnboardingLayout from "@/app/(onboarding)/layout"
import { AuthProvider, useAuth, sessionRetryPolicy } from "@/hooks/use-auth"

// Signing out mounts everything under the provider anew, so the layout that
// sends a signed-out person to the login page cannot remember it on its own.

const answer = (status: number, body: unknown = {}) => ({ ok: status < 300, status, json: async () => body }) as unknown as Response
const person = { user: { id: "u1", name: "A", email: "a@b" }, expires: "2099-01-01" }
const realPolicy = { ...sessionRetryPolicy }
let mockFetch: ReturnType<typeof vi.fn<(...args: unknown[]) => unknown>>
let auth!: ReturnType<typeof useAuth>
function Probe() { auth = useAuth(); return null }

beforeEach(() => {
  push.mockReset()
  mockFetch = vi.fn<(...args: unknown[]) => unknown>()
  vi.stubGlobal("BroadcastChannel", class { onmessage = null; postMessage() {} close() {} })
  vi.stubGlobal("fetch", (...args: unknown[]) => String(args[0]).endsWith("/api/auth/token/refresh") ? Promise.resolve(answer(401)) : mockFetch(...args))
  sessionRetryPolicy.baseMs = 1
  sessionRetryPolicy.capMs = 2
  window.history.replaceState(null, "", "/onboarding?step=2")
})
afterEach(() => { vi.unstubAllGlobals(); Object.assign(sessionRetryPolicy, realPolicy); window.history.replaceState(null, "", "/") })

async function signedIn() {
  mockFetch.mockResolvedValueOnce(answer(200, person))
  render(<AuthProvider><Probe /><OnboardingLayout><p>Setup</p></OnboardingLayout></AuthProvider>)
  await waitFor(() => expect(auth.status).toBe("authenticated"))
}

it("goes to the signed-out screen after Log out, not back to the page it was pressed on", async () => {
  await signedIn()
  mockFetch.mockResolvedValueOnce(answer(200))
  await act(async () => { expect(await auth.signOut()).toBe(true) })
  expect(push.mock.calls).toEqual([["/login?reason=signed-out"]])
})

it("keeps the page to come back to when the session ended by itself, also after an earlier Log out", async () => {
  await signedIn()
  mockFetch.mockResolvedValueOnce(answer(200))
  await act(async () => { await auth.signOut() })
  mockFetch.mockResolvedValueOnce(answer(200, person))
  await act(async () => { await auth.refresh() })
  push.mockReset()
  mockFetch.mockResolvedValueOnce(answer(401))
  await act(async () => { await auth.refresh() })
  expect(auth.status).toBe("unauthenticated")
  expect(push.mock.calls).toEqual([["/login?redirect=%2Fonboarding%3Fstep%3D2"]])
})
