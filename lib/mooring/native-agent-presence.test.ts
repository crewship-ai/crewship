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

  it("keeps an ended write's cells for the linger, through a snapshot, and drops an ended read at once", () => {
    const readBlock = (locations: unknown) => Array.isArray(locations) ? locations as number[] : undefined
    const ledger = createNativeAgentPresence(4, event => readNativeAgentPresence(event, readBlock), 4000)
    const op = (op_id: string, kind: "read" | "write", phase = "started", ranges: number[] = [3]) => ({
      op_id, run_id: "run-1", phase, agent: { id: "a-1", name: "Riley" }, ranges, kind, ttl_ms: phase === "ended" ? 0 : 12_000,
    })
    ledger.update([op("w-1", "write"), op("r-1", "read")], true, 0)
    ledger.update([op("w-1", "write", "ended", []), op("r-1", "read", "ended", [])], false, 100)
    // The write ended at its commit: its cells stay marked 4 s from then, with the ranges it wrote.
    expect(ledger.active(200).entries).toEqual([expect.objectContaining({ kind: "write", ended: true, expires: 4100, actor: expect.objectContaining({ ranges: [3] }) })])
    ledger.update([], true, 300)
    expect(ledger.active(400).entries).toHaveLength(1)
    expect(ledger.active(4100).entries).toEqual([])
  })
})
