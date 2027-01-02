import { cleanup, render, screen } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"

const h = vi.hoisted(() => ({ fetch: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: h.fetch }))

import { WaitpointRunDetail } from "../waitpoint-run-detail"

afterEach(() => { cleanup(); h.fetch.mockReset() })

it.each([[404, /not available to you.*You can still decide/], [500, /Could not load run/]])("explains a %s on the run", async (status, text) => {
  h.fetch.mockResolvedValue({ ok: false, status })
  render(<WaitpointRunDetail workspaceId="ws" pipelineRunId="run_1" />)
  expect(await screen.findByText(text)).toBeInTheDocument()
})
