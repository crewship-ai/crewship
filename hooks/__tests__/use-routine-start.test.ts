import { renderHook } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"
import { beginRoutineAttempt, forgetRoutineAttempts } from "@/lib/routine-attempts"
import { useRoutineStart } from "../use-routine-start"

const { api, confirm } = vi.hoisted(() => ({ api: vi.fn(), confirm: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: api }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "guest" } } }) }))
vi.mock("@/components/ui/confirm-host", () => ({ askConfirm: confirm }))
afterEach(() => { sessionStorage.clear(); vi.restoreAllMocks(); api.mockReset(); confirm.mockReset() })

it("retains unresolved attempts by account and action until sign-out", async () => {
  const reserve = (body = "private inputs", user = "guest", url = "workspace/routine", action = "one") =>
    beginRoutineAttempt(user, url, action, body)
  const [a, b] = await Promise.all([reserve(), reserve()])
  expect(b.key).toBe(a.key)
  expect((await reserve("changed")).key).not.toBe(a.key)
  expect((await reserve(undefined, "another")).key).not.toBe(a.key)
  expect((await reserve(undefined, undefined, "other/routine")).key).not.toBe(a.key)
  expect((await reserve(undefined, undefined, undefined, "two")).key).not.toBe(a.key)
  expect((await reserve()).key).toBe(a.key)
  expect(JSON.stringify(sessionStorage)).not.toContain("private inputs")
  forgetRoutineAttempts("guest")
  const next = await reserve()
  expect(next.key).not.toBe(a.key)
  await expect(beginRoutineAttempt(undefined, "url", "", "{}")).rejects.toThrow(/account/)
})

it("checks an existing scheduled request after its time passes", async () => {
  const payload = { inputs: {}, fire_at: new Date(Date.now() + 10000).toISOString() }
  api.mockRejectedValueOnce(new Error("offline")).mockResolvedValueOnce(Response.json({ status: "DEDUPED", run_id: "r", pending_id: "p" }))
  const first = renderHook(useRoutineStart)
  await expect(first.result.current("url", payload)).rejects.toThrow(/confirm/)
  first.unmount()
  vi.spyOn(Date, "now").mockReturnValue(Date.now() + 20000)
  const { result } = renderHook(useRoutineStart)
  await expect(result.current("url", payload)).resolves.toEqual({ kind: "run", id: "r", replayed: true })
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


it("starts and retries in the same tab over LAN HTTP without writing inputs or keys to storage", async () => {
  const original = globalThis.crypto
  vi.stubGlobal("crypto", { getRandomValues: original.getRandomValues.bind(original) })
  try {
    api.mockRejectedValueOnce(new Error("offline")).mockResolvedValueOnce(Response.json({ run_id: "r1" }))
    const payload = { inputs: { text: "private input" } }
    const first = renderHook(useRoutineStart)
    await expect(first.result.current("lan", payload)).rejects.toThrow(/confirm/)
    first.unmount()
    expect(sessionStorage.length).toBe(0)
    const retry = renderHook(useRoutineStart)
    await expect(retry.result.current("lan", payload)).resolves.toEqual({ kind: "run", id: "r1" })
    const keys = api.mock.calls.map(([, options]) => options.headers["Idempotency-Key"])
    expect(keys[0]).toMatch(/^[a-f0-9-]{36}$/)
    expect(keys[1]).toBe(keys[0])
    expect(sessionStorage.length).toBe(0)
  } finally {
    vi.stubGlobal("crypto", original)
  }
})
