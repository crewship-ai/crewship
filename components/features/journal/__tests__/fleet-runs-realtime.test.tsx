import { describe, expect, it, vi } from "vitest"
import { renderHook } from "@testing-library/react"

// F33: the fleet's runs repaint live for routine runs too, not only agent runs:
// it listens to pipeline.run.* beside run.*, like every other pipeline consumer.

const subscribed: string[] = []
vi.mock("@/hooks/use-realtime", () => ({ useRealtimeEvent: (type: string) => void subscribed.push(type) }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: vi.fn(async () => ({ ok: true, status: 200, json: async () => ({}) })) }))

import { useFleetRuns } from "../fleet-runs"

describe("useFleetRuns realtime", () => {
  it("subscribes to pipeline.run.* alongside run.*", () => {
    renderHook(() => useFleetRuns({ workspaceId: "ws", enabled: false, window: "24h", status: "all", trigger: "all", page: 1 }))
    expect(subscribed).toEqual(
      expect.arrayContaining(["run.started", "run.completed", "run.failed", "pipeline.run.started", "pipeline.run.completed", "pipeline.run.failed"]),
    )
  })
})
