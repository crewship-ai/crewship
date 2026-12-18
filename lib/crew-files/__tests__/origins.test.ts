import { describe, expect, it } from "vitest"
import { strToU8, zipSync } from "fflate"
import { readDocxBlocks } from "../docx-text"

import { chatAttachmentHref, craftAppOf, groupOrigins, looseAttachmentFiles, runLabels, runPill, toChatAttachment, toOriginChat, toOriginRun, whenLabel, type OriginChat, type OriginRun } from "../origins"

const chat = (id: string, o: Partial<OriginChat> = {}): OriginChat => ({ id, title: id, kind: "direct", origin: "UI", startedAt: "2026-12-10T09:00:00Z", lastAt: "2026-12-10T09:00:00Z", source: null, ...o })
const run = (id: string, chatId: string, o: Partial<OriginRun> = {}): OriginRun => ({ id, chatId, status: "COMPLETED", startedAt: "2026-12-10T09:00:00Z", ...o })

describe("groupOrigins", () => {
  it("sorts chats by origin and never repeats the open chat", () => {
    const g = groupOrigins([
      chat("current"),
      chat("cli", { origin: "CLI", lastAt: "2026-12-12T09:00:00Z" }),
      chat("peer", { kind: "agent", origin: "AGENT", lastAt: "2026-12-11T09:00:00Z" }),
      chat("issue-chat", { kind: "issue", source: { kind: "issue", id: "m1", name: "Merge duplicates", slug: "RES-31" } }),
      chat("step-1", { kind: "routine", origin: "ROUTINE", source: { kind: "routine", id: "p1", name: "Weekly scan" } }),
      chat("step-2", { kind: "routine", origin: "ROUTINE", source: { kind: "routine", id: "p1", name: "Weekly scan" }, lastAt: "2026-12-11T07:00:00Z" }),
      chat("cron-1", { kind: "routine", origin: "CRON", title: "Inbox triage" }),
      chat("hook-1", { kind: "routine", origin: "WEBHOOK", title: "new-loan" }),
    ], [], "current")
    expect(g.chats.map(i => [i.label, i.tag])).toEqual([["cli", "CLI"], ["peer", "From an agent"]])
    expect(g.issues.map(i => i.label)).toEqual(["RES-31 · Merge duplicates"])
    expect(g.routines).toHaveLength(1)
    expect(g.routines[0].label).toBe("Weekly scan")
    // Newest chat (= run) of the routine first.
    expect(g.routines[0].chats.map(c => c.id)).toEqual(["step-2", "step-1"])
    expect(g.auto.map(i => [i.label, i.tag]).sort()).toEqual([["Inbox triage", "Schedule"], ["new-loan", "Webhook"]])
    expect([...g.chats, ...g.routines, ...g.issues, ...g.auto].flatMap(i => i.chats).some(c => c.id === "current")).toBe(false)
  })

  it("marks a routine Failing when its newest run failed, not an older one", () => {
    const src = { kind: "routine" as const, id: "p1", name: "Sanctions check" }
    const chats = [chat("old", { kind: "routine", origin: "ROUTINE", source: src, lastAt: "2026-12-01T07:00:00Z" }), chat("new", { kind: "routine", origin: "ROUTINE", source: src, lastAt: "2026-12-08T07:00:00Z" })]
    expect(groupOrigins(chats, [run("r1", "old", { status: "FAILED" }), run("r2", "new")]).routines[0].failing).toBe(false)
    expect(groupOrigins(chats, [run("r1", "old"), run("r2", "new", { status: "TIMEOUT" })]).routines[0].failing).toBe(true)
  })
})

describe("run names", () => {
  const now = new Date(2026, 11, 16, 12, 0)
  it("names a run by when it ran, never by its id", () => {
    expect(whenLabel(new Date(2026, 11, 16, 9, 14).toISOString(), now)).toBe("Today 09:14")
    expect(whenLabel(new Date(2026, 11, 15, 17, 20).toISOString(), now)).toBe("Yesterday 17:20")
    expect(whenLabel(new Date(2026, 11, 8, 7, 0).toISOString(), now)).toBe("8 Dec 07:00")
    expect(whenLabel(new Date(2025, 0, 3, 7, 0).toISOString(), now)).toBe("3 Jan 2025 07:00")
    expect(whenLabel("nonsense", now)).toBe("Run")
  })
  it("tells two runs of the same minute apart", () => {
    const at = new Date(2026, 11, 16, 9, 14).toISOString()
    const labels = runLabels([run("a", "c", { startedAt: at }), run("b", "c", { startedAt: at })], now)
    expect([labels.get("a"), labels.get("b")].sort()).toEqual(["Today 09:14", "Today 09:14 (2)"])
  })
  it("gives a pill only to runs that need attention", () => {
    expect(runPill("COMPLETED")).toBeNull()
    expect(runPill("RUNNING")).toEqual({ label: "Running", tone: "live" })
    expect(runPill("FAILED")?.tone).toBe("bad")
    expect(runPill("CANCELLED")?.tone).toBe("muted")
  })
  it("tags only the files a craft app opens from the explorer today", () => {
    expect(craftAppOf("Overdue loans.xlsx")).toBe("GridCraft")
    expect(craftAppOf("model.XLSM")).toBe("GridCraft")
    expect(craftAppOf("report.pdf")).toBeNull()
  })
})

describe("API rows", () => {
  it("reads a chat row with its source, and falls back for a missing title or kind", () => {
    expect(toOriginChat({ id: "c1", title: " ", kind: "weird", started_at: "s", last_activity_at: "", source: { kind: "routine", id: "p", name: "R" } }))
      .toEqual({ id: "c1", title: "Untitled chat", kind: "direct", origin: null, startedAt: "s", lastAt: "s", source: { kind: "routine", id: "p", name: "R", slug: undefined } })
    expect(toOriginChat({ id: "c2", kind: "issue", source: { kind: "other" } }).source).toBeNull()
  })
  it("reads a run row", () => {
    expect(toOriginRun({ id: "r", chat_id: "c", status: "RUNNING", started_at: "t" })).toEqual({ id: "r", chatId: "c", status: "RUNNING", startedAt: "t", finishedAt: null })
    expect(toOriginRun({ id: "r", created_at: "t" })).toMatchObject({ chatId: null, status: "COMPLETED", startedAt: "t" })
  })
})

describe("chat attachments", () => {
  it("reads a row and keeps only folder files no row names", () => {
    const a = toChatAttachment({ id: "at1", filename: "Book.xlsx", size_bytes: 20, storage: "output", path: "attachments/c/at1/Book.xlsx", uploaded_by_name: "Ann" }, "c")
    expect(a).toMatchObject({ id: "at1", chatId: "c", filename: "Book.xlsx", size: 20, storage: "output", uploadedBy: "Ann" })
    const folder = [{ name: "Book.xlsx", size: 20 }, { name: "Book.xlsx", size: 21 }, { name: "old.csv", size: 3 }, { name: "dir", size: 0, is_dir: true }]
    expect(looseAttachmentFiles([a], folder).map(f => `${f.name}:${f.size}`)).toEqual(["Book.xlsx:21", "old.csv:3"])
    expect(looseAttachmentFiles([a], null)).toEqual([])
    expect(chatAttachmentHref("w s", "a1", "c", "at1")).toBe("/api/v1/agents/a1/chats/c/attachments/at1?workspace_id=w%20s")
  })

  it("reads the last Craft save next to the upload, and leaves it out for a file nobody edited", () => {
    const edited = toChatAttachment({ id: "at1", filename: "Book.xlsx", size_bytes: 20, created_at: "2026-12-16T09:00:00Z",
      modified_at: "2026-12-17T10:00:00Z", modified_by_name: "Scout", current_size_bytes: 2_831_155 }, "c")
    expect(edited).toMatchObject({ size: 20, createdAt: "2026-12-16T09:00:00Z", modifiedAt: "2026-12-17T10:00:00Z", modifiedBy: "Scout", currentSize: 2_831_155 })
    // A Word document kept as its own model reports when and by whom, but no file size.
    expect(toChatAttachment({ id: "at2", filename: "Memo.docx", size_bytes: 5, modified_at: "2026-12-17T10:00:00Z" }, "c"))
      .toMatchObject({ modifiedAt: "2026-12-17T10:00:00Z", modifiedBy: undefined, currentSize: undefined })
    const plain = toChatAttachment({ id: "at3", filename: "a.pdf", size_bytes: 5, created_at: "2026-12-16T09:00:00Z" }, "c")
    expect(plain.modifiedAt).toBeUndefined()
    expect(plain.modifiedBy).toBeUndefined()
    expect(plain.currentSize).toBeUndefined()
  })
})

describe("Word preview text", () => {
  const W = 'xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"'
  const doc = (body: string) => zipSync({ "word/document.xml": strToU8(`<w:document ${W}><w:body>${body}</w:body></w:document>`) })
  it("reads headings, paragraphs and tables, and refuses what is not a Word document", () => {
    expect(readDocxBlocks(doc(`<w:p><w:pPr><w:pStyle w:val="Heading2"/></w:pPr><w:r><w:t>Title</w:t></w:r></w:p><w:p><w:r><w:t>a</w:t><w:tab/><w:t>b</w:t></w:r></w:p><w:tbl><w:tr><w:tc><w:p><w:r><w:t>x</w:t></w:r></w:p></w:tc></w:tr></w:tbl>`)))
      .toEqual([{ kind: "heading", level: 2, text: "Title" }, { kind: "paragraph", text: "a\tb" }, { kind: "table", rows: [["x"]] }])
    expect(() => readDocxBlocks(strToU8("not a zip"))).toThrow(/not a Word document/)
    expect(() => readDocxBlocks(zipSync({ "a.txt": strToU8("x") }))).toThrow(/not a Word document/)
  })
})
