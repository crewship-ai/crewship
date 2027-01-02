import { describe, expect, it, vi } from "vitest"
import { createGridCraftAgentTarget, type GridCraftAgentHost } from "./craft-agent-grid"
import type { CraftAgentVersionEvent } from "./craft-agent-tools"

const signal = () => new AbortController().signal
const event = (over: Partial<CraftAgentVersionEvent> = {}): CraftAgentVersionEvent => ({
  type: "craft.agent_version", app: "gridcraft", pageId: "p1", version: "6", baseVersion: "5", mode: "adopt_bytes",
  tool: "insert_chart", changes: [{ kind: "add_charts", target: "A1:D5", count: 1 }], agentId: "a", runId: "r", ...over,
})
function host(over: Partial<GridCraftAgentHost> = {}) {
  let saved = "5"
  const h: GridCraftAgentHost = {
    pageId: "p1",
    savedVersion: () => saved,
    saving: () => false,
    readVersion: vi.fn(async () => new Uint8Array([0x50, 0x4b, 3, 4])),
    adoptVersion: vi.fn(async () => ({ revision: "doc-1:9", savedRevision: "doc-1:saved-9", dirty: true })),
    catchUp: vi.fn(async () => "adopted" as const),
    adopted: vi.fn((version: string) => { saved = version }),
    ...over,
  }
  return h
}

describe("GridCraft agent target", () => {
  it("adopts the next structural version over the person's unsaved cells", async () => {
    const h = host(), t = createGridCraftAgentTarget(h)
    await expect(t.take(event({ contentHash: "sha256:" + "a".repeat(64) }), signal())).resolves.toBe("adopted")
    expect(h.readVersion).toHaveBeenCalledWith("6", "sha256:" + "a".repeat(64), expect.anything())
    expect(h.adoptVersion).toHaveBeenCalledWith("6", expect.any(Uint8Array), expect.anything())
    expect(h.adopted).toHaveBeenCalledWith("6", "doc-1:saved-9", "sha256:" + "a".repeat(64))
    await expect(t.take(event(), signal()), "the same version again").resolves.toBe("ignored")
  })
  it("reloads instead of guessing: another base, a save in flight, an editor refusal or a failed read", async () => {
    let h = host()
    await expect(createGridCraftAgentTarget(h).take(event({ version: "8", baseVersion: "7" }), signal())).resolves.toBe("reload_required")
    expect(h.adoptVersion).not.toHaveBeenCalled()
    h = host({ saving: () => true })
    await expect(createGridCraftAgentTarget(h).take(event(), signal())).resolves.toBe("reload_required")
    h = host({ adoptVersion: vi.fn(async () => { throw new Error("not_replayable") }) })
    await expect(createGridCraftAgentTarget(h).take(event(), signal())).resolves.toBe("reload_required")
    expect(h.adopted).not.toHaveBeenCalled()
    h = host({ readVersion: vi.fn(async () => { throw new Error("hash") }) })
    await expect(createGridCraftAgentTarget(h).take(event(), signal())).resolves.toBe("reload_required")
    expect(h.adoptVersion).not.toHaveBeenCalled()
    h = host()
    await expect(createGridCraftAgentTarget(h).take(event({ mode: "reload" }), signal())).resolves.toBe("reload_required")
  })
  it("hands a replayed cell version to the host's catch-up and ignores other documents", async () => {
    const h = host(), t = createGridCraftAgentTarget(h)
    await expect(t.take(event({ mode: "replay", tool: "set_cell" }), signal())).resolves.toBe("adopted")
    expect(h.catchUp).toHaveBeenCalledWith("6", expect.anything())
    await expect(t.take(event({ pageId: "p2" }), signal())).resolves.toBe("ignored")
    await expect(t.take(event({ app: "wordcraft" }), signal())).resolves.toBe("ignored")
  })
})
