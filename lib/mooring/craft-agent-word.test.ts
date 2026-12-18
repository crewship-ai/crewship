import { describe, expect, it } from "vitest"
import { agentHandoverRequest, createWordCraftAgentTarget, wordDroppedList, wordImportDropped, wordImportDroppedText } from "./craft-agent-word"
import type { CraftAgentVersionEvent } from "./craft-agent-tools"

const event = (version: string, extra: Partial<CraftAgentVersionEvent> = {}): CraftAgentVersionEvent => ({
  type: "craft.agent_version", app: "wordcraft", pageId: "page-1", version, baseVersion: String(Number(version) - 1),
  mode: "lease_handoff", tool: "rewrite_paragraph", changes: [{ kind: "paragraph", target: "p:1", count: 1 }], agentId: "a", runId: "r", ...extra,
})

function host(state: { shownVersion?: string; dirty: boolean; saving: boolean }, open: (v: string) => boolean = () => true) {
  const opened: string[] = []
  return {
    opened,
    state,
    target: createWordCraftAgentTarget({
      pageId: "page-1",
      state: () => state,
      openVersion: async v => { const ok = open(v); if (ok) { opened.push(v); state.shownVersion = v } return ok },
    }),
  }
}

const signal = new AbortController().signal

describe("WordCraft agent hand-off", () => {
  it("opens the agent's version in a clean editor", async () => {
    const h = host({ shownVersion: "1", dirty: false, saving: false })
    expect(await h.target.take(event("2"), signal)).toBe("adopted")
    expect(h.opened).toEqual(["2"])
  })

  it("never touches unsaved work: the version waits for the person's save", async () => {
    const h = host({ shownVersion: "1", dirty: true, saving: false })
    expect(await h.target.take(event("2"), signal)).toBe("deferred")
    expect(await h.target.take(event("3"), signal)).toBe("deferred")
    expect(h.opened).toEqual([])
    expect(h.target.pending()?.version).toBe("3")
    // Still saving: keeps waiting.
    h.state.dirty = false
    h.state.saving = true
    expect(await h.target.flush(signal)).toBe("deferred")
    h.state.saving = false
    expect(await h.target.flush(signal)).toBe("adopted")
    expect(h.opened).toEqual(["3"])
    expect(h.target.pending()).toBeUndefined()
  })

  it("ignores an old, foreign or repeated version", async () => {
    const h = host({ shownVersion: "4", dirty: false, saving: false })
    expect(await h.target.take(event("4"), signal)).toBe("ignored")
    expect(await h.target.take(event("5", { pageId: "page-2" }), signal)).toBe("ignored")
    expect(await h.target.take(event("5", { app: "gridcraft" }), signal)).toBe("ignored")
    expect(h.opened).toEqual([])
  })

  it("asks for a reload when the version cannot be opened, and keeps what it shows", async () => {
    const h = host({ shownVersion: "1", dirty: false, saving: false }, () => false)
    expect(await h.target.take(event("2"), signal)).toBe("reload_required")
    expect(h.state.shownVersion).toBe("1")
  })

  it("declares only the modes it performs", () => {
    expect(host({ dirty: false, saving: false }).target.modes).toEqual(["lease_handoff", "reload"])
  })

  it("takes a version the page's agent-version bus reports, with the same rules", async () => {
    const h = host({ shownVersion: "1", dirty: true, saving: false })
    expect(await h.target.takeVersion("2", signal)).toBe("deferred")
    expect(await h.target.takeVersion("x", signal)).toBe("ignored")
    h.state.dirty = false
    expect(await h.target.flush(signal)).toBe("adopted")
    expect(h.opened).toEqual(["2"])
  })
})

describe("the agent asks to edit while the person edits", () => {
  const agent = { request_id: "rq-1", display_name: " Riley ", kind: "agent" as const }
  const person = { request_id: "rq-0", display_name: "Ana", kind: "human" as const }
  const view = { mine: true, generation: "7", handoff_requested_by: [person, agent] }

  it("shows the agent's request to the person who edits here", () => {
    expect(agentHandoverRequest(view, true, new Set())).toEqual({ requestId: "rq-1", generation: "7", name: "Riley" })
  })

  it("not when someone else holds the lease, this tab doesn't edit, or the person kept editing", () => {
    expect(agentHandoverRequest({ ...view, mine: false }, true, new Set())).toBeUndefined()
    expect(agentHandoverRequest(view, false, new Set())).toBeUndefined()
    expect(agentHandoverRequest({ ...view, generation: null }, true, new Set())).toBeUndefined()
    expect(agentHandoverRequest(view, true, new Set(["rq-1"]))).toBeUndefined()
    // Only a person asked: the lease bar's own Hand over covers that.
    expect(agentHandoverRequest({ ...view, handoff_requested_by: [person] }, true, new Set())).toBeUndefined()
  })

  it("names an unnamed agent", () => {
    expect(agentHandoverRequest({ ...view, handoff_requested_by: [{ ...agent, display_name: "" }] }, true, new Set())?.name).toBe("The agent")
  })
})

describe("what the import left out", () => {
  const enc = (v: unknown) => new TextEncoder().encode(typeof v === "string" ? v : JSON.stringify(v))

  it("reads importDropped from the native document", () => {
    const dropped = [{ part: "word/document.xml", namespaces: ["urn:x-zz"] }]
    expect(wordImportDropped(enc({ body: [], importDropped: dropped }))).toEqual(dropped)
  })

  it("is empty for a document without it, malformed bytes or entries", () => {
    expect(wordImportDropped(enc({ body: [] }))).toEqual([])
    expect(wordImportDropped(enc('{"importDropped": ['))).toEqual([])
    expect(wordImportDropped(new Uint8Array([0xff, 0xfe]))).toEqual([])
    expect(wordImportDropped(enc({ importDropped: [{ part: "", namespaces: ["a"] }, { part: "p", namespaces: [] }, { part: "q", namespaces: [1, "urn:a"] }] }))).toEqual([{ part: "q", namespaces: ["urn:a"] }])
  })

  it("says where, and that the agent won't edit it", () => {
    const text = wordImportDroppedText([{ part: "a.xml", namespaces: ["x"] }, { part: "b.xml", namespaces: ["x"] }, { part: "c.xml", namespaces: ["x"] }])
    expect(text.detail).toContain("a.xml, b.xml and 1 more")
    expect(text.detail).toContain("The agent won't edit this document.")
  })
})


describe("the page's import record as the server sends it", () => {
  it("keeps well-formed entries only", () => {
    expect(wordDroppedList([{ part: "word/document.xml", namespaces: ["urn:x-zz", 3] }, { part: "", namespaces: ["x"] }, "x"])).toEqual([{ part: "word/document.xml", namespaces: ["urn:x-zz"] }])
    expect(wordDroppedList(undefined)).toEqual([])
  })
})
