import { describe, expect, it } from "vitest"
import { createNativeAgentPresence, readNativeAgentPresence } from "./native-agent-presence"

describe("Mooring agent presence", () => {
  it("projects application locations, expires stale operations, and keeps valid state on malformed snapshots", () => {
    const readBlock = (locations: unknown) => Array.isArray(locations) && locations.every(location => typeof location === "number")
      ? locations as number[] : undefined
    const ledger = createNativeAgentPresence(2, event => readNativeAgentPresence(event, readBlock))
    const operation = {
      op_id: "edit-1", run_id: "run-1", phase: "started", agent: { id: "a-1", name: "Morgan" },
      ranges: [3], kind: "write", ttl_ms: 100,
    }

    expect(ledger.update([operation], true, 10)).toBe(true)
    expect(ledger.update([{ ...operation, ranges: "malformed" }], true, 20)).toBe(false)
    expect(ledger.active(25)).toEqual({
      entries: [{
        actor: { actorId: "a-1", label: "Morgan", activityId: "edit-1", ranges: [3], ttlMs: 100 },
        kind: "write", expires: 110,
      }],
      nextExpiry: 110,
    })
    expect(ledger.active(110)).toEqual({ entries: [], nextExpiry: Infinity })
  })
})
