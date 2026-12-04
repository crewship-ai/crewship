import React from "react"
import { act, cleanup, renderHook } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { afterEach, expect, it, vi } from "vitest"
import fixture from "@/internal/api/testdata/chat-e2/decision-escalation-pending.json"
import answered from "@/internal/api/testdata/chat-e2/decision-escalation-answered.json"
import { DecisionRefSchema } from "@/lib/chat-e2-cards"
import { useChatDecisionAnswer } from "../use-chat-decision-answer"
const { fetch } = vi.hoisted(() => ({ fetch: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: fetch }))
const reference = DecisionRefSchema.parse(fixture)
const body = { source_id: reference.entity.id, expected_version: "1", action: "answer" as const, values: { answer: "Tomorrow" } }
function setup() {
 const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } })
 const wrapper = ({ children }: {children: React.ReactNode}) => <QueryClientProvider client={client}>{children}</QueryClientProvider>
 return renderHook(() => useChatDecisionAnswer({ workspaceId: reference.entity.workspace_id, userId: "viewer", chatId: "chat", reference, onChanged: vi.fn(), onUnauthorized: vi.fn() }), { wrapper })
}
afterEach(() => { cleanup(); sessionStorage.clear(); fetch.mockReset(); vi.restoreAllMocks() })
it("restores and explicitly retries the exact lost response after remount", async () => {
 fetch.mockRejectedValueOnce(new Error("lost"))
 const first = setup()
 await act(async () => expect(await first.result.current.answer(body,"stable-key")).toBe("unknown"))
 first.unmount()
 const next = setup()
 expect(next.result.current.recovery).toMatchObject({ answer: body, key: "stable-key" })
 expect(fetch).toHaveBeenCalledTimes(1)
 fetch.mockResolvedValueOnce(new Response(JSON.stringify({...answered,decision:{...answered.decision,resolution:{...answered.decision.resolution,answered_by:"viewer"}}}), {status:200}))
 await act(async () => expect(await next.result.current.answer(next.result.current.recovery!.answer,next.result.current.recovery!.key)).toBe("saved"))
 expect(fetch.mock.calls[1]).toEqual(fetch.mock.calls[0])
 expect(sessionStorage.length).toBe(0)
})
it("purges protected uncertain reply bodies after definitive access loss", async () => {
 fetch.mockRejectedValueOnce(new Error("lost"))
 const hook = setup()
 await act(async () => { await hook.result.current.answer(body,"key") })
 fetch.mockResolvedValueOnce(new Response("{}",{status:403}))
 await act(async () => expect(await hook.result.current.answer(body,"key")).toBe("refused"))
 expect(sessionStorage.length).toBe(0)
 expect(fetch).toHaveBeenCalledTimes(2)
})

it("does not send when a durable retry record cannot be saved", async () => {
 const storageSpy=vi.spyOn(sessionStorage,"setItem").mockImplementation(()=>{throw new Error("quota")})
 const hook=setup()
 await act(async()=>expect(await hook.result.current.answer(body,"no-storage-key")).toBe("invalid"))
 expect(fetch).not.toHaveBeenCalled()
 expect(hook.result.current.message).toContain("No response was sent")
 storageSpy.mockRestore()
})

it("does not trust a receipt from a different workspace or run anchor",async()=>{
 fetch.mockResolvedValueOnce(new Response(JSON.stringify({...answered,entity:{...answered.entity,workspace_id:"foreign"}})))
 const hook=setup()
 await act(async()=>expect(await hook.result.current.answer(body,"foreign-receipt-key")).toBe("unknown"))
 expect(sessionStorage.length).toBe(1)
})
it("hands an answer still on the wire to a remounted card instead of calling it unconfirmed", async () => {
 let respond!: (r: Response) => void
 fetch.mockReturnValueOnce(new Promise<Response>(resolve => { respond = resolve }))
 const first = setup()
 let sent!: Promise<unknown>
 act(() => { sent = first.result.current.answer(body, "wire-key") })
 // The card moves (its run started) while the request is in flight.
 first.unmount()
 const onChanged = vi.fn()
 const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } })
 const wrapper = ({ children }: {children: React.ReactNode}) => <QueryClientProvider client={client}>{children}</QueryClientProvider>
 const next = renderHook(() => useChatDecisionAnswer({ workspaceId: reference.entity.workspace_id, userId: "viewer", chatId: "chat", reference, onChanged, onUnauthorized: vi.fn() }), { wrapper })
 expect(next.result.current.recovery).toMatchObject({ key: "wire-key" })
 expect(next.result.current.handoff).toBe("waiting")
 await act(async () => {
  respond(new Response(JSON.stringify({...answered,decision:{...answered.decision,resolution:{...answered.decision.resolution,answered_by:"viewer"}}}), {status:200}))
  await sent
 })
 expect(next.result.current.handoff).toBe("saved")
 expect(onChanged).toHaveBeenCalledTimes(1)
 expect(fetch).toHaveBeenCalledTimes(1)
 expect(sessionStorage.length).toBe(0)
})
it.each([400, 422])("keeps the rejection after a remount on status %s", async (status) => {
 let respond!: (r: Response) => void
 fetch.mockReturnValueOnce(new Promise<Response>(resolve => { respond = resolve }))
 const first = setup()
 let sent!: Promise<unknown>
 act(() => { sent = first.result.current.answer(body, "wire-rejected") })
 first.unmount()
 const next = setup()
 expect(next.result.current.handoff).toBe("waiting")
 await act(async () => {
  respond(new Response(JSON.stringify({ error: "Choose an available answer." }), { status }))
  expect(await sent).toBe("invalid")
 })
 expect(next.result.current.handoff).toBe("invalid")
 expect(next.result.current.message).toBe("Choose an available answer.")
 expect(next.result.current.recovery).toBeNull()
 next.unmount()
 const reopened = setup()
 expect(reopened.result.current.rejected).toBe(true)
 expect(reopened.result.current.message).toBe("Choose an available answer.")
 expect(reopened.result.current.recovery).toBeNull()
 expect(fetch).toHaveBeenCalledTimes(1)
})
it("a reload (no request on the wire) still shows a stored answer as unconfirmed", async () => {
 sessionStorage.setItem(`chat-decision:${JSON.stringify([reference.entity.workspace_id, "viewer", "chat", reference.decision.source.type, reference.decision.source.id])}`, JSON.stringify({ answer: body, key: "old" }))
 const hook = setup()
 expect(hook.result.current.recovery).toMatchObject({ key: "old" })
 expect(hook.result.current.handoff).toBeNull()
 expect(fetch).not.toHaveBeenCalled()
})
