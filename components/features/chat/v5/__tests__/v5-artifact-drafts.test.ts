import { describe, expect, it } from "vitest"
import type { ChatTurn, TurnPart } from "@/hooks/use-chat"
import { artifactDraftsOf } from "../panel/artifact-drafts"

const at = new Date("2026-12-02T10:00:00Z")
const call = (id: string, name: string, input: Record<string, unknown>): TurnPart =>
  ({ id, type: "tool_call", content: name, metadata: { tool_name: name, tool_use_id: id, input }, timestamp: at }) as unknown as TurnPart
const result = (id: string, content: string, isError = false): TurnPart =>
  ({ id: `${id}-r`, type: "tool_result", content, metadata: { tool_use_id: id, is_error: isError }, timestamp: at }) as unknown as TurnPart
const turn = (role: ChatTurn["role"], parts: TurnPart[]): ChatTurn => ({ id: `${role}-${parts.length}`, role, parts, timestamp: at, isStreaming: role === "assistant" } as ChatTurn)

describe("P6 Drafting… from the running agent's own calls", () => {
  const user = turn("user", [{ id: "u", type: "text", content: "Make a report", timestamp: at } as TurnPart])

  it("names an artifact the running reply is creating, by its name or else its slug", () => {
    const reply = turn("assistant", [call("c1", "mcp__crewship-artifacts__artifact_create", { name: "Q3 report", slug: "q3-report" }), call("c2", "artifact_create", { slug: "loan-book" })])
    expect(artifactDraftsOf([user, reply], true)).toEqual(["Q3 report", "loan-book"])
  })

  it("drops a draft once its call has an outcome, done or failed", () => {
    const done = turn("assistant", [call("c1", "artifact_create", { name: "Q3 report" }), result("c1", JSON.stringify({ slug: "q3-report", page_id: "p1", version: 1 }))])
    expect(artifactDraftsOf([user, done], true)).toEqual([])
    const failed = turn("assistant", [call("c1", "artifact_create", { name: "Q3 report" }), result("c1", "{\"error\":\"quota\"}", true)])
    expect(artifactDraftsOf([user, failed], true)).toEqual([])
  })

  it("shows nothing when no run is going, for other tools, or for an older reply", () => {
    const reply = turn("assistant", [call("c1", "artifact_create", { name: "Q3 report" })])
    expect(artifactDraftsOf([user, reply], false)).toEqual([])
    expect(artifactDraftsOf([user, turn("assistant", [call("c1", "Bash", { command: "ls" })])], true)).toEqual([])
    expect(artifactDraftsOf([user, reply, turn("user", [])], true)).toEqual([])
  })

  it("names a Docs document while doc_create runs, and while the run goes on drafting it", () => {
    const creating = turn("assistant", [call("d1", "mcp__crewship__doc_create", { title: "Collections memo" })])
    expect(artifactDraftsOf([user, creating], true)).toEqual(["Collections memo"])
    const drafting = turn("assistant", [call("d1", "doc_create", { title: "Collections memo" }), result("d1", JSON.stringify({ page_id: "p1" })), call("d2", "doc_draft_apply", {})])
    expect(artifactDraftsOf([user, drafting], true)).toEqual(["Collections memo"])
    expect(artifactDraftsOf([user, drafting], false)).toEqual([])
    const refused = turn("assistant", [call("d1", "doc_create", { title: "Collections memo" }), result("d1", "{\"error\":\"no\"}", true), call("d2", "doc_draft_apply", {})])
    expect(artifactDraftsOf([user, refused], true)).toEqual([])
  })
})
