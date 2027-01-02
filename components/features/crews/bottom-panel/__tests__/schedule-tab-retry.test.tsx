import { act, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { expect, it, vi } from "vitest"
import { apiFetch } from "@/lib/api-fetch"
import { ScheduleTab } from "../schedule-tab"

vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "operator" } } }) }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: vi.fn() }))

it("Run now recovers a lost receipt and allows another deliberate start", async () => {
  const keys: (string | null)[] = []
  vi.mocked(apiFetch).mockImplementation(async (_, init) => {
    if (init?.method !== "POST") return Response.json([{ id: "s1", name: "Weekly", cron_expr: "0 9 * * *" }])
    keys.push(new Headers(init.headers).get("Idempotency-Key"))
    if (keys.length === 1) throw new TypeError("response lost")
    if (keys.length === 2) return Response.json({})
    return Response.json({ run_id: "run-1" })
  })
  render(<ScheduleTab workspaceId="ws" context={{ kind: "routine", slug: "weekly", scheduleId: "s1" }} />)
  fireEvent.click(await screen.findByText("Run now"))
  fireEvent.click(await screen.findByText("Run now"))
  await waitFor(() => expect(keys).toHaveLength(2))
  expect(keys[0]).toBeTruthy()
  expect(keys[1]).toBe(keys[0])
  fireEvent.click(await screen.findByText("Run now"))
  fireEvent.click(await screen.findByText(/Triggered/))
  await waitFor(() => expect(keys).toHaveLength(4))
  await screen.findByText(/Triggered/)
  expect(keys[2]).toBe(keys[0])
  expect(keys[3]).not.toBe(keys[0])
})

it("keeps a late Run now receipt on the original schedule", async () => {
  let complete!: (value: Response) => void
  const post = new Promise<Response>(resolve => { complete = resolve })
  const started = vi.fn()
  vi.mocked(apiFetch).mockImplementation(async (url, init) => {
    if (init?.method === "POST") {
      started()
      return post
    }
    const id = String(url).includes("/one/") ? "one" : "two"
    return Response.json([{ id, name: id, cron_expr: "0 9 * * *" }])
  })
  const tab = (id: string) => <ScheduleTab workspaceId={id} context={{ kind: "routine", slug: id, scheduleId: id }} />
  const view = render(tab("one"))
  fireEvent.click(await screen.findByText("Run now"))
  await waitFor(() => expect(started).toHaveBeenCalledOnce())
  view.rerender(tab("two"))
  await screen.findByText("two")
  await act(async () => complete(Response.json({ run_id: "first" })))
  expect(screen.queryByText(/Triggered/)).toBeNull()
  expect(screen.getByText("Run now")).toBeEnabled()
})

it("identifies an earlier Run now instead of announcing a new run", async () => {
  vi.mocked(apiFetch).mockImplementation(async (_, init) => init?.method === "POST"
    ? Response.json({ run_id: "prior" }, { headers: { "Idempotency-Replayed": "true" } })
    : Response.json([{ id: "s1", name: "Weekly", cron_expr: "0 9 * * *" }]))
  render(<ScheduleTab workspaceId="ws" context={{ kind: "routine", slug: "weekly", scheduleId: "s1" }} />)
  fireEvent.click(await screen.findByText("Run now"))
  expect(await screen.findByText("Already triggered")).toBeVisible()
})
