import type { ReactNode } from "react"
import { act, renderHook, waitFor } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { beforeEach, describe, expect, it, vi } from "vitest"

const api = vi.hoisted(() => vi.fn())
vi.mock("@/lib/api-fetch", () => ({ apiFetch: api }))
vi.mock("@/hooks/use-realtime", () => ({ useRealtimeEventSafe: () => undefined }))

import { useProposedSkills } from "@/hooks/use-skills"

const answer = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status })
const row = { file_name: "skill-a.md", name: "a", description: "" }
const CREWS = ["c1", "c2"]
let answers: Record<string, () => Response>

function start() {
  const client = new QueryClient({ defaultOptions: { queries: { retryDelay: 1 } } })
  const wrapper = ({ children }: { children: ReactNode }) => <QueryClientProvider client={client}>{children}</QueryClientProvider>
  return { client, ...renderHook(() => useProposedSkills("ws", CREWS), { wrapper }) }
}

beforeEach(() => {
  answers = { c1: () => answer([row]), c2: () => answer([]) }
  api.mockReset()
  api.mockImplementation(async (url: string) => answers[new URL(url, "http://x").searchParams.get("crew_id")!]())
})

describe("useProposedSkills", () => {
  it("reads every crew", async () => {
    const { result } = start()
    await waitFor(() => expect(result.current.loading).toBe(false))
    expect(result.current.proposed).toEqual([{ ...row, crew_id: "c1" }])
    expect(result.current.failed).toBe(false)
  })

  it.each([["500", {}, 500], ["an answer without a list", {}, 200]])("says that a crew could not be read after %s, and reads only that one again", async (_name, body, status) => {
    answers.c2 = () => answer(body, status)
    const { result } = start()
    await waitFor(() => expect(result.current.failed).toBe(true))
    expect(result.current.proposed).toHaveLength(1)
    answers.c2 = () => answer([{ ...row, name: "b" }])
    api.mockClear()
    act(() => result.current.retry())
    await waitFor(() => expect(result.current.proposed).toHaveLength(2))
    expect(result.current.failed).toBe(false)
    expect(api).toHaveBeenCalledTimes(1)
  })

  it("keeps what it had after an outage", async () => {
    const { result, client } = start()
    await waitFor(() => expect(result.current.proposed).toHaveLength(1))
    answers.c1 = () => answer({}, 500)
    await act(async () => { await client.invalidateQueries() })
    await waitFor(() => expect(result.current.failed).toBe(true))
    expect(result.current.proposed).toHaveLength(1)
  })

  it.each([401, 403, 404])("drops what it had once it is refused, without asking again (%s)", async (status) => {
    const { result, client } = start()
    await waitFor(() => expect(result.current.proposed).toHaveLength(1))
    answers.c1 = () => answer({}, status)
    api.mockClear()
    await act(async () => { await client.invalidateQueries() })
    await waitFor(() => expect(result.current.failed).toBe(true))
    expect(result.current.proposed).toEqual([])
    expect(api).toHaveBeenCalledTimes(2)
  })
})
