import { beforeEach, expect, it, vi } from "vitest"

const m = vi.hoisted(() => ({ clients: [] as { open: ReturnType<typeof vi.fn>; read: ReturnType<typeof vi.fn>; close: ReturnType<typeof vi.fn>; signals: AbortSignal[] }[] }))
vi.mock("@/lib/mooring/native-document-client", () => ({ createNativeDocumentClient: () => {
  const signals: AbortSignal[] = []
  let reads = 0
  const client = { signals, open: vi.fn(async (signal: AbortSignal) => { signals.push(signal); return { sessionId: "s", applicationId: "wordcraft" } }),
    read: vi.fn(async (signal: AbortSignal) => { signals.push(signal); return { version: String(++reads) } }), close: vi.fn() }
  m.clients.push(client)
  return client
} }))
import { publishAgentVersion } from "@/lib/mooring/native-agent-version"
import { startEarlyOpen } from "../native-early-open"

const target = { workspaceId: "w", pageId: "p" }
const live = () => new AbortController().signal
const settle = () => new Promise(resolve => setTimeout(resolve, 0))
beforeEach(() => { m.clients.length = 0 })

it("reads the document at once and hands it over a single time", async () => {
  const early = startEarlyOpen(target)
  const taken = early.take(target, live())!
  await expect(taken.snapshot).resolves.toEqual({ version: "1" })
  expect(m.clients[0].read).toHaveBeenCalledOnce()
  expect(early.take(target, live())).toBeUndefined()
  // It belongs to the host now.
  early.discard()
  expect(m.clients[0].close).not.toHaveBeenCalled()
  expect(m.clients[0].signals.some(signal => signal.aborted)).toBe(false)
})

it("a discarded opening ends its requests, closes the session and gives nothing to a later host", async () => {
  const early = startEarlyOpen(target)
  await settle()
  early.discard()
  expect(m.clients[0].close).toHaveBeenCalledOnce()
  expect(m.clients[0].signals.every(signal => signal.aborted)).toBe(true)
  expect(early.take(target, live())).toBeUndefined()
})

it.each([{ workspaceId: "w", pageId: "other" }, { workspaceId: "other", pageId: "p" }, { workspaceId: "w", pageId: "p", chatId: "c" }])("is never continued for another document or chat: %o", other => {
  const early = startEarlyOpen(target)
  expect(early.take(other, live())).toBeUndefined()
  expect(m.clients[0].close).toHaveBeenCalledOnce()
})

it("ends its requests with the host that took it", () => {
  const early = startEarlyOpen(target), host = new AbortController()
  early.take(target, host.signal)
  host.abort()
  expect(m.clients[0].signals[0].aborted).toBe(true)
})

it("reads again when an agent saved a version before the host listened", async () => {
  const early = startEarlyOpen(target)
  await settle()
  publishAgentVersion({ pageId: "p", version: "2" } as Parameters<typeof publishAgentVersion>[0])
  await expect(early.take(target, live())!.snapshot).resolves.toEqual({ version: "2" })
})
