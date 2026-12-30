import { describe, it, expect, vi, beforeEach } from "vitest"

const h = vi.hoisted(() => ({ api: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: (...a: unknown[]) => h.api(...a) }))

import { restore, restoreChecks } from "../use-backup-recovery"

const body = (call: unknown[]) => JSON.parse((call[1] as { body: string }).body)
const answer = (b: unknown) => h.api.mockResolvedValue(new Response(JSON.stringify(b), { status: 200 }))

// This version restores an archive only into the workspace it was made of. The
// checks and the restore must ask the server the same question: its own names,
// and no replace.
describe("the workspace it was made of", () => {
  beforeEach(() => {
    h.api.mockReset()
    answer({ result: "ok" })
  })

  it("asks the checks for in_place, with no new name", async () => {
    await restoreChecks({ path: "/b/ops.cbk", target: "in_place" })
    const sent = body(h.api.mock.calls[0])
    expect(sent.target).toBe("in_place")
    expect(sent.as_crew).toBeUndefined()
    expect(sent.as_workspace).toBeUndefined()
  })

  it("restores with no rename and no replace", async () => {
    await restore({ path: "/b/ops.cbk", target: "in_place", dry_run: true }, "ws-dess")
    const sent = body(h.api.mock.calls[0])
    expect(sent.as_crew).toBeUndefined()
    expect(sent.as_workspace).toBeUndefined()
    expect(sent.replace).toBeUndefined()
  })

  it("says what is added, what stays and which agent memory comes back", async () => {
    answer({ result: "ok", crew_files: [{ crew: "ops", added: 3, kept: 40, memory_added: 1, memory_files: ["shared/.memory/old.md"] }], rows_here: { agents: 2, crews: 1 } })
    const r = await restore({ path: "/b", target: "in_place", dry_run: true }, "ws-1")
    const notes = r.ok ? r.data.notes.join("\n") : ""
    expect(notes).toContain("3 missing files would be added")
    expect(notes).toContain("40 that are here stay")
    expect(notes).toContain("shared/.memory/old.md")
    expect(notes).toContain("3 rows are here already")
    expect(r).toMatchObject({ ok: true, data: { result: "ok" } })
  })

  it.each([[true, "would be"], [false, "was"]])("says what stays whole and what does not come back as it was (dry run %s)", async (dry_run, verb) => {
    answer({
      result: "ok", dry_run, artifacts_kept: 2, artifacts_renamed: ["plan-restored"],
      changes: [
        { what: "Hooks", state: "off", count: 2, names: ["run.failed"], next: "Turn the hook on in the settings." },
        { what: "Skills assigned to an agent", state: "not_restored", count: 1, next: "Assign the skill on the agent." },
      ],
    })
    const r = await restore({ path: "/b", target: "in_place", dry_run }, "ws-1")
    const notes = r.ok ? r.data.notes : []
    expect(notes).toContain(`2 artifacts are here already and stay as they are; nothing from the backup ${verb} added to them`)
    expect(notes.some((n) => n.includes("under a new name") && n.includes("plan-restored"))).toBe(true)
    const when = dry_run ? "After restore: " : ""
    expect(notes).toContain(`Hooks: 2 off (run.failed, …). ${when}Turn the hook on in the settings.`)
    expect(notes).toContain(`Skills assigned to an agent: 1 not restored. ${when}Assign the skill on the agent.`)
  })

  it.each([[true, "would come", "would not be"], [false, "came", "were not"]])("says which rights, schedules and work do not come back (dry run %s)", async (dry_run, came, continued) => {
    answer({ result: "ok", dry_run, rights_not_restored: { workspace_members: 5 }, invitations_waiting: dry_run ? 0 : 2, switched_off: 3, work_ended: 4, users_created: 6, revoked_rows_kept: { page_grants: 1, api_tokens: 1 } })
    const r = await restore({ path: "/b", target: "in_place", dry_run }, "ws-1")
    const notes = r.ok ? r.data.notes.join("\n") : ""
    if (dry_run) {
      expect(notes).toContain("The archive lists 5 members. The number of invitations awaiting approval is determined during restore")
      expect(notes).toContain("A dry run records an audit event without restoring workspace data.")
      expect(notes).not.toMatch(/of the archive's 5 members|writes nothing|Turn on those|start again/i)
    } else {
      expect(notes).toContain("2 of the archive's 5 members wait for an instance administrator to approve them")
      expect(notes).toContain("were not continued; start again those that are still needed")
      expect(notes).not.toContain("A dry run")
    }
    expect(notes).toContain("People with no account here: 6.")
    expect(notes).toContain("Revoked here after the backup, so not restored: 2 rows")
    expect(notes).toContain(`${came} back switched off: 3.${dry_run ? "" : " Turn on those that should run"}`)
    expect(notes).toContain(`under way when the backup was made: 4. They ${continued} continued`)
  })

  it("files of a crew that is not here are a gap, and can be added later", async () => {
    answer({ result: "partial", dropped_crew_filesystems: ["ops"] })
    const r = await restore({ path: "/b", target: "in_place", dry_run: false }, "ws-1")
    expect(r).toMatchObject({ ok: true, data: { result: "partial", crewFilesPending: true } })
  })
})
