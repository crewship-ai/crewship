import { describe, expect, it } from "vitest"
import {
  craftAgentConfirmationFromToolResult, craftAgentConfirmationPath, craftAgentEventFromToolResult, decideCraftAgentLeaseWanted, effectiveHandoffMode,
  parseCraftAgentConfirmationState, parseCraftAgentLeaseWanted, parseCraftAgentVersionEvent, routeCraftAgentStreamEvent,
  subscribeCraftAgentLeaseWanted, subscribeCraftAgentVersions,
} from "./craft-agent-tools"
import { subscribeAgentVersions } from "./native-agent-version"

const wire = {
  type: "craft.agent_version", app: "gridcraft", page_id: "page-1", version: "7", base_version: "6",
  content_hash: "sha256:ab", mode: "replay", tool: "set_cell", request_id: "r1",
  changes: [{ kind: "cells", target: "Sheet1!A1", count: 1 }], commands: [{ command: "cell.set" }],
  agent_id: "agent-1", run_id: "run-1",
}

describe("craft agent version event", () => {
  it("parses the Go HandoffEvent wire shape", () => {
    const e = parseCraftAgentVersionEvent(wire)
    expect(e).toMatchObject({ app: "gridcraft", pageId: "page-1", version: "7", baseVersion: "6", mode: "replay", changes: [{ kind: "cells", target: "Sheet1!A1", count: 1 }] })
    expect(e?.commands).toHaveLength(1)
  })
  it("refuses a malformed or backwards event", () => {
    expect(parseCraftAgentVersionEvent({ ...wire, version: "6" })).toBeUndefined()
    expect(parseCraftAgentVersionEvent({ ...wire, mode: "merge" })).toBeUndefined()
    expect(parseCraftAgentVersionEvent({ ...wire, page_id: "../x" })).toBeUndefined()
    expect(parseCraftAgentVersionEvent({ ...wire, changes: [{}] })).toBeUndefined()
  })
  it("drops commands outside replay and reads undo", () => {
    const e = parseCraftAgentVersionEvent({ ...wire, mode: "adopt_bytes", undo: { undoes_version: 6, restores_version: 5 } })
    expect(e?.commands).toBeUndefined()
    expect(e?.undo).toEqual({ undoesVersion: 6, restoresVersion: 5 })
  })
  it("takes the editor block of a saved craft_call result only", () => {
    expect(craftAgentEventFromToolResult({ status: "saved", editor: wire })?.version).toBe("7")
    expect(craftAgentEventFromToolResult({ status: "refused", editor: wire })).toBeUndefined()
  })
  it("falls back to reload for a mode the editor cannot do", () => {
    const e = parseCraftAgentVersionEvent({ ...wire, mode: "adopt_bytes" })!
    expect(effectiveHandoffMode(e, { modes: ["replay", "reload"] })).toBe("reload")
    expect(effectiveHandoffMode(e, { modes: ["adopt_bytes"] })).toBe("adopt_bytes")
  })
})

describe("craft agent stream events", () => {
  const lease = { type: "craft.agent_waiting_for_lease", page_id: "page-1", agent_id: "agent-1", agent_name: "Riley", run_id: "run-1", generation: "4", until: "2026-12-17T21:40:15Z" }
  it("routes agent_version to the page's subscribers and the native editor bus", () => {
    const got: string[] = [], native: string[] = []
    const off = subscribeCraftAgentVersions("page-1", e => got.push(e.version))
    const offNative = subscribeAgentVersions("page-1", e => native.push(e.version))
    expect(routeCraftAgentStreamEvent("page-1", "agent_version", { ...wire, mode: "lease_handoff", changes: undefined })).toBe(true)
    expect(routeCraftAgentStreamEvent("page-1", "agent_version", { ...wire, page_id: "page-2" })).toBe(true)
    expect(routeCraftAgentStreamEvent("page-1", "lease", {})).toBe(false)
    off(); offNative()
    expect(got).toEqual(["7"])
    expect(native).toEqual(["7"])
  })
  it("routes agent_waiting_for_lease and decides the clean-editor rule", () => {
    const seen: string[] = []
    const off = subscribeCraftAgentLeaseWanted("page-1", e => seen.push(e.agentName))
    routeCraftAgentStreamEvent("page-1", "agent_waiting_for_lease", lease)
    routeCraftAgentStreamEvent("page-1", "agent_waiting_for_lease", { ...lease, until: "soon" })
    off()
    expect(seen).toEqual(["Riley"])
    const w = parseCraftAgentLeaseWanted(lease)!
    const before = w.until - 1000
    expect(decideCraftAgentLeaseWanted(w, { generation: "4", dirty: false, now: before })).toBe("release")
    expect(decideCraftAgentLeaseWanted(w, { generation: "4", dirty: true, now: before })).toBe("ask")
    expect(decideCraftAgentLeaseWanted(w, { generation: "4", dirty: false, saving: true, now: before })).toBe("ask")
    expect(decideCraftAgentLeaseWanted(w, { generation: "5", dirty: false, now: before })).toBe("stale")
    expect(decideCraftAgentLeaseWanted(w, { dirty: false, now: w.until })).toBe("stale")
  })
})

describe("craft agent confirmation", () => {
  const outcome = { status: "needs_confirmation", app: "pdfcraft", page_id: "page-1", tool: "delete_pages", confirmation: { id: "cfm_0123abcd", summary: "Delete pages 3-5 of Contract.pdf", tool: "delete_pages", page_id: "page-1", base_version: 3, expires_at: "2026-12-17T21:50:00Z" } }
  it("reads the question from the tool result, raw or in an MCP envelope", () => {
    expect(craftAgentConfirmationFromToolResult(JSON.stringify(outcome))).toMatchObject({ id: "cfm_0123abcd", baseVersion: 3, pageId: "page-1" })
    expect(craftAgentConfirmationFromToolResult(JSON.stringify({ content: [{ type: "text", text: JSON.stringify(outcome) }] }))?.id).toBe("cfm_0123abcd")
    expect(craftAgentConfirmationFromToolResult(JSON.stringify({ ...outcome, status: "saved" }))).toBeUndefined()
    expect(craftAgentConfirmationFromToolResult(JSON.stringify({ ...outcome, confirmation: { ...outcome.confirmation, id: "../x" } }))).toBeUndefined()
    expect(craftAgentConfirmationFromToolResult("not json")).toBeUndefined()
  })
  it("addresses the person's answer and reads its state", () => {
    expect(craftAgentConfirmationPath({ workspaceId: "ws 1", agentId: "a", chatId: "c", id: "cfm_0123abcd" })).toBe("/api/v1/agents/a/chats/c/craft-confirmations/cfm_0123abcd?workspace_id=ws%201")
    expect(parseCraftAgentConfirmationState({ state: "used" })).toBe("used")
    expect(parseCraftAgentConfirmationState({ state: "maybe" })).toBeUndefined()
  })
})
