import { renderHook } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"
import { beginRoutineAttempt, forgetRoutineAttempts } from "@/lib/routine-attempts"
import { useRoutineStart } from "../use-routine-start"

const { api, confirm } = vi.hoisted(() => ({ api: vi.fn(), confirm: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: api }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "guest" } } }) }))
vi.mock("@/components/ui/confirm-host", () => ({ askConfirm: confirm }))
afterEach(() => { localStorage.clear(); vi.restoreAllMocks(); api.mockReset(); confirm.mockReset() })

it("shares unresolved attempts across tabs, scopes by account and action, expires and clears at sign-out", async () => {
  const reserve = (body = "private inputs", user = "guest", url = "workspace/routine", action = "one") =>
    beginRoutineAttempt(user, url, action, body)
  const [a, b] = await Promise.all([reserve(), reserve()])
  expect(b.key).toBe(a.key)
  expect((await reserve("changed")).key).not.toBe(a.key)
  expect((await reserve(undefined, "another")).key).not.toBe(a.key)
  expect((await reserve(undefined, undefined, "other/routine")).key).not.toBe(a.key)
  expect((await reserve(undefined, undefined, undefined, "two")).key).not.toBe(a.key)
  expect((await reserve()).key).toBe(a.key)
  expect(JSON.stringify(localStorage)).not.toContain("private inputs")
  forgetRoutineAttempts("guest")
  const next = await reserve()
  expect(next.key).not.toBe(a.key)
  vi.spyOn(Date, "now").mockReturnValue(Date.now() + 86400001)
  expect((await reserve()).key).not.toBe(next.key)
})

it("checks an existing scheduled request after its time passes", async () => {
  const payload = { inputs: {}, fire_at: new Date(Date.now() + 10000).toISOString() }
  api.mockRejectedValueOnce(new Error("offline")).mockResolvedValueOnce(Response.json({ status: "DEDUPED", run_id: "r", pending_id: "p" }))
  const first = renderHook(useRoutineStart)
  await expect(first.result.current("url", payload)).rejects.toThrow(/confirm/)
  first.unmount()
  vi.spyOn(Date, "now").mockReturnValue(Date.now() + 20000)
  const { result } = renderHook(useRoutineStart)
  await expect(result.current("url", payload)).resolves.toEqual({ kind: "run", id: "r" })
  expect(api.mock.calls[0][1].headers["Idempotency-Key"]).toBe(api.mock.calls[1][1].headers["Idempotency-Key"])
  await expect(result.current("url", payload)).rejects.toThrow(/future/)
})

it("uses a fresh key only on explicit restart and recognizes a capacity receipt", async () => {
  api.mockResolvedValueOnce(Response.json({ pending_status: "cancelled" }, { status: 409 }))
    .mockResolvedValueOnce(Response.json({ pending_id: "queue", queued: true }, { status: 202 }))
  confirm.mockResolvedValueOnce(true)
  const { result } = renderHook(useRoutineStart)
  await expect(result.current("url", { inputs: {} })).resolves.toEqual({ kind: "queued", id: "queue" })
  expect(confirm).toHaveBeenCalledWith(expect.objectContaining({ confirmLabel: "Start again" }))
  expect(api.mock.calls[0][1].headers["Idempotency-Key"]).not.toBe(api.mock.calls[1][1].headers["Idempotency-Key"])
})

// The suite-wide localStorage mock discards writes. Use the DOM storage
// implementation here to exercise persistence across component mounts.
vi.stubGlobal("localStorage", window.sessionStorage)
