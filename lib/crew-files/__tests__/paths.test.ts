import { describe, expect, it } from "vitest"

import { agentListSubdir, crewContentPath, crewFilePlace, crewListSubdir, crewSharedKey, dropTarget, fileDropRefusal, joinContentPath } from "../paths"

// The storage keys a listing hands out, and the two request shapes the server
// takes back (internal/server/routes_files.go resolveCrewFileKey and
// handleFileList). Each row is one key as the listing returns it.
const CREW = "cmcrew1"

describe("crewContentPath — what save, download and delete take", () => {
  it.each([
    [`${CREW}/alex`, `${CREW}/alex`],
    [`${CREW}/alex/x.txt`, `${CREW}/alex/x.txt`],
    [`${CREW}/alex/reports/q1`, `${CREW}/alex/reports/q1`],
    [`crews/${CREW}/shared`, "shared"],
    [`crews/${CREW}/shared/inbox/a.csv`, "shared/inbox/a.csv"],
    [`/${CREW}/alex/`, `${CREW}/alex`],
  ])("%s → %s", (key, expected) => {
    expect(crewContentPath(CREW, key)).toBe(expected)
  })

  it("carries the crew id exactly once, never zero times and never twice", () => {
    const path = joinContentPath(crewContentPath(CREW, `${CREW}/alex/reports`)!, "x.txt")
    expect(path).toBe(`${CREW}/alex/reports/x.txt`)
    expect(path.split(CREW).length - 1).toBe(1)
  })

  it.each([["alex/x.txt"], ["other-crew/alex"], [`crews/other/shared/x`], [`${CREW}x/alex`]])("refuses %s, which is no tree of this crew", key => {
    expect(crewContentPath(CREW, key)).toBeNull()
  })
})

describe("listing subdirs — relative to the listing's own root", () => {
  it.each([
    [`${CREW}`, ""],
    [`${CREW}/alex`, "alex"],
    [`${CREW}/alex/reports/q1`, "alex/reports/q1"],
    [`crews/${CREW}/shared`, "shared"],
    [`crews/${CREW}/shared/inbox`, "shared/inbox"],
  ])("crew listing: %s → %s", (key, expected) => {
    expect(crewListSubdir(CREW, key)).toBe(expected)
  })

  it.each([
    [`${CREW}/alex`, ""],
    [`${CREW}/alex/reports`, "reports"],
    [`${CREW}/alex/reports/q1`, "reports/q1"],
  ])("agent listing: %s → %s", (key, expected) => {
    expect(agentListSubdir(CREW, "alex", key)).toBe(expected)
  })

  it("does not list a sibling agent's folder through an agent's listing", () => {
    expect(agentListSubdir(CREW, "alex", `${CREW}/sam/reports`)).toBeNull()
    expect(agentListSubdir(CREW, "alex", `${CREW}/alexander/reports`)).toBeNull()
  })

  it("keeps two folders of the same name under different parents apart", () => {
    expect(crewListSubdir(CREW, `${CREW}/alex/data`)).not.toBe(crewListSubdir(CREW, `crews/${CREW}/shared/data`))
    expect(crewListSubdir(CREW, `${CREW}/alex/data`)).not.toBe(crewListSubdir(CREW, `${CREW}/sam/data`))
  })
})

describe("drop targets", () => {
  it.each([
    [`${CREW}/alex`, "agent-home"],
    [`${CREW}/alex/inputs`, "agent-home"],
    [crewSharedKey(CREW), "crew-shared"],
    [`crews/${CREW}/shared/inbox`, "crew-shared"],
  ])("takes a drop into %s (%s)", (key, place) => {
    expect(dropTarget(CREW, key)).toEqual({ ok: true, place })
  })

  it.each([
    [`${CREW}/alex/attachments`, "attachments"],
    [`${CREW}/alex/attachments/chat1/att1`, "attachments"],
    [`${CREW}/alex/Attachments`, "attachments"],
    [`${CREW}/alex/runs`, "runs"],
    [`${CREW}/alex/runs/run1`, "runs"],
    [CREW, "crew-root"],
    ["elsewhere/alex", "outside"],
  ])("refuses a drop into %s (%s)", (key, reason) => {
    expect(dropTarget(CREW, key)).toEqual({ ok: false, reason })
  })

  it("refuses a file that would overwrite the agent's generated configuration", () => {
    expect(fileDropRefusal(CREW, `${CREW}/alex`, ".mcp.json")).toBe("protected")
    expect(fileDropRefusal(CREW, `${CREW}/alex/.codex`, "auth.json")).toBe("protected")
    expect(fileDropRefusal(CREW, `${CREW}/alex/.codex`, "notes.md")).toBeNull()
    expect(fileDropRefusal(CREW, crewSharedKey(CREW), ".mcp.json")).toBeNull()
  })

  it("classifies places", () => {
    expect(crewFilePlace(CREW, `${CREW}/alex/reports/a.md`)).toEqual({ kind: "agent-home", slug: "alex", rest: "reports/a.md" })
    expect(crewFilePlace(CREW, `crews/${CREW}/shared/a.md`)).toEqual({ kind: "crew-shared", rest: "a.md" })
  })
})
