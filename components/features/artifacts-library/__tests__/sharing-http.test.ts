import { beforeEach, describe, expect, it, vi } from "vitest"
import type { LibraryItem } from "../library-items"

/*
 * httpSharingApi against the routes #4444 serves (25560ed4b). Every body here
 * is the handler's wire shape: pages_access.go + pages_access_impact.go,
 * pages_grants.go, pages_folder_acl.go, pages_archive.go, pages_folder_review.go.
 */

const net = vi.hoisted(() => ({ fetch: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: net.fetch }))

import { httpSharingApi, SharingError } from "../sharing/sharing-api"

type Route = { method: string; path: string; status?: number; body?: unknown }
interface Call { method: string; path: string; query: URLSearchParams; body: unknown }

let routes: Route[] = []
let calls: Call[] = []

/** Answers each request with the first unused route that matches; an unmatched request fails the test. */
function serve(...next: Route[]) {
  routes = next.map(r => ({ ...r }))
  calls = []
  net.fetch.mockImplementation(async (input: string, init?: RequestInit) => {
    const url = new URL(input, "http://host")
    const method = (init?.method ?? "GET").toUpperCase()
    calls.push({ method, path: url.pathname, query: url.searchParams, body: typeof init?.body === "string" ? JSON.parse(init.body) : undefined })
    const index = routes.findIndex(r => r.method === method && r.path === url.pathname)
    if (index < 0) throw new Error(`unexpected ${method} ${url.pathname}${url.search}`)
    const [route] = routes.splice(index, 1)
    const status = route.status ?? 200
    return new Response(status === 204 ? null : JSON.stringify(route.body ?? {}), { status })
  })
}

beforeEach(() => { net.fetch.mockReset(); routes = []; calls = [] })

const item = (over: Partial<LibraryItem> = {}): LibraryItem => ({
  slug: "brief", name: "Partner brief", kind: "word", family: "document", sharedVersion: 1, native: true, projectBacked: false,
  empty: false, private: false, ownerLabel: "You", folder: { slug: "fin", name: "Finance", icon: null, color: null }, updatedAt: null,
  pagesVersion: 7, ...over,
})

const perms = (read: boolean, comment = false, edit = false, produce = false) => ({ read, comment, edit, produce })
const subject = (subject_type: string, subject_id: string, label: string, sources: [string, ReturnType<typeof perms>][]) => ({
  subject_type, subject_id, label, paths: sources.map(([path]) => path),
  effective_permissions: sources.reduce((all, [, p]) => ({ read: all.read || p.read, comment: all.comment || p.comment, edit: all.edit || p.edit, produce: all.produce || p.produce }), perms(false)),
  sources: sources.map(([path, permissions]) => ({ path, inherited: path.startsWith("folder:"), permissions })),
})
const grant = (subject_type: string, subject: string, subject_id: string, level: string, over: Record<string, unknown> = {}) => ({
  subject_type, subject, subject_id, level, granted_by: "owner@example.test", granted_by_user_id: "u1", granted_at: "2026-10-28T19:00:00Z", live: true, ...over,
})

const api = () => httpSharingApi("ws1")
const ws = (call: Call) => call.query.get("workspace_id")

describe("access: GET /pages/{slug}/access + GET /pages/{slug}/grants", () => {
  const ACCESS_PAGE_1 = {
    page: "brief", page_id: "p1", pages_version: 7, next_cursor: "c1",
    subjects: [
      subject("user", "u1", "owner@example.test", [["owner", perms(true, true, true)]]),
      // Reaches through the workspace's read grant: a path, not a direct grant of their own.
      subject("user", "u2", "ann@example.test", [["grant:page:read", perms(true)], ["grant:page:comment", perms(true, true)]]),
    ],
  }
  const ACCESS_PAGE_2 = {
    page: "brief", page_id: "p1", pages_version: 7,
    subjects: [
      subject("user", "u3", "bo@example.test", [["folder:fin", perms(true)], ["grant:page:read", perms(true)]]),
      subject("crew", "c1", "research", [["crew:research", perms(true, true, true)]]),
      subject("agent", "a1", "scribe", [["grant:page:produce", perms(true, false, false, true)]]),
      { subject_type: "crew", subject_id: "withheld", paths: ["panel_crew:withheld"], effective_permissions: perms(true), sources: [{ path: "panel_crew:withheld", inherited: false, permissions: perms(true) }] },
    ],
  }
  const GRANTS = {
    page: "brief",
    grants: [
      grant("workspace", "workspace", "", "read"),
      grant("user", "ann@example.test", "u2", "comment"),
      grant("agent", "scribe", "a1", "produce", { panels: ["kpi"] }),
      grant("user", "gone@example.test", "u9", "write", { live: false, inert_reason: "the issuer is no longer an admin" }),
    ],
  }

  it("reads subjects[].sources, follows the cursor, and offers only real grants as removable", async () => {
    serve(
      { method: "GET", path: "/api/v1/pages/brief/access", body: ACCESS_PAGE_1 },
      { method: "GET", path: "/api/v1/pages/brief/access", body: ACCESS_PAGE_2 },
      { method: "GET", path: "/api/v1/pages/brief/grants", body: GRANTS },
    )
    const entries = await api().access(item())
    const access = calls.filter(c => c.path.endsWith("/access"))
    expect(access.map(c => [ws(c), c.query.get("cursor")])).toEqual([["ws1", null], ["ws1", "c1"]])
    const rows = entries.map(e => [e.subjectType, e.subjectId, e.label, e.level, e.via, e.folderSlug ?? e.crew ?? e.inactive ?? ""])
    expect(rows).toEqual([
      ["user", "u1", "owner@example.test", "write", "owner", ""],
      ["user", "u3", "bo@example.test", "read", "folder", "fin"],
      ["crew", "c1", "research", "write", "crew", "research"],
      ["crew", "withheld", "A crew you cannot see", "read", "crew", "withheld"],
      // The grants themselves: Everyone, Ann's Comment, and the inert one with its reason. Produce is not a human level.
      ["workspace", "", "Everyone in this workspace", "read", "grant", ""],
      ["user", "u2", "ann@example.test", "comment", "grant", ""],
      ["user", "u9", "gone@example.test", "write", "grant", "the issuer is no longer an admin"],
    ])
    // Ann's `grant:page:read` came from the workspace grant: it is not a second direct grant to remove.
    expect(entries.filter(e => e.subjectId === "u2")).toHaveLength(1)
    expect(entries.find(e => e.folderSlug === "fin")?.folderName).toBe("Finance")
  })

  it("an unrecognised envelope is an error, never an empty (private) list", async () => {
    serve(
      { method: "GET", path: "/api/v1/pages/brief/access", body: { entries: [] } },
      { method: "GET", path: "/api/v1/pages/brief/grants", body: GRANTS },
    )
    await expect(api().access(item())).rejects.toBeInstanceOf(SharingError)
  })

  it("passes the server's refusal through with its status", async () => {
    serve(
      { method: "GET", path: "/api/v1/pages/brief/access", status: 403, body: { error: "only the page owner or a workspace admin may read this page's access" } },
      { method: "GET", path: "/api/v1/pages/brief/grants", status: 403, body: { error: "forbidden" } },
    )
    const error = await api().access(item()).catch((e: unknown) => e)
    expect(error).toBeInstanceOf(SharingError)
    expect((error as SharingError).status).toBe(403)
  })
})

describe("share and revoke: PUT/DELETE /pages/{slug}/grants", () => {
  it("a downgrade replaces the full direct set in one write", async () => {
    serve(
      { method: "GET", path: "/api/v1/pages/brief/grants", body: { page: "brief", grants: [grant("user", "ann@example.test", "u2", "write"), grant("user", "ann@example.test", "u2", "comment")] } },
      { method: "PUT", path: "/api/v1/pages/brief/grants", body: { page: "brief", grants: [], changed: 1 } },
      { method: "GET", path: "/api/v1/pages/brief/grants", body: { grants: [grant("user", "ann", "u2", "read")] } },
    )
    await api().share(item(), { subjectType: "user", subjectId: "u2", label: "Ann", level: "read" })
    expect(calls.map(c => c.method)).toEqual(["GET", "PUT", "GET"])
    expect(calls[1].body).toEqual({ subject_type: "user", subject: "u2", level: "read", replace_levels: ["write", "comment"] })
    expect(ws(calls[1])).toBe("ws1")
  })

  it("everyone in the workspace has no subject", async () => {
    serve(
      { method: "GET", path: "/api/v1/pages/brief/grants", body: { page: "brief", grants: [] } },
      { method: "PUT", path: "/api/v1/pages/brief/grants", body: { page: "brief", grants: [], changed: 1 } },
    )
    await api().share(item(), { subjectType: "workspace", subjectId: "", label: "Everyone", level: "comment" })
    expect(calls[1].body).toEqual({ subject_type: "workspace", level: "comment" })
  })

  it("says what was kept when the stronger level could not be removed", async () => {
    serve(
      { method: "GET", path: "/api/v1/pages/brief/grants", body: { page: "brief", grants: [grant("user", "ann@example.test", "u2", "write")] } },
      { method: "PUT", path: "/api/v1/pages/brief/grants", body: { page: "brief", grants: [] } },
      { method: "GET", path: "/api/v1/pages/brief/grants", body: { grants: [grant("user", "ann@example.test", "u2", "write"), grant("user", "ann@example.test", "u2", "read")] } },
    )
    await expect(api().share(item(), { subjectType: "user", subjectId: "u2", label: "Ann", level: "read" }))
      .rejects.toThrow(/Ann still has Edit/)
  })

  it("revoke removes each human level the subject holds and leaves an agent's produce alone", async () => {
    serve(
      { method: "GET", path: "/api/v1/pages/brief/grants", body: { page: "brief", grants: [grant("workspace", "workspace", "", "read"), grant("workspace", "workspace", "", "write"), grant("user", "x", "u2", "read")] } },
      { method: "DELETE", path: "/api/v1/pages/brief/grants", body: { page: "brief", grants: [] } },
      { method: "DELETE", path: "/api/v1/pages/brief/grants", body: { page: "brief", grants: [] } },
    )
    await api().revoke(item(), "workspace", "")
    expect(calls.slice(1).map(d => [d.query.get("subject_type"), d.query.has("subject"), d.query.get("level")])).toEqual([
      ["workspace", false, "read"], ["workspace", false, "write"],
    ])
  })
})

describe("agent Propose grants", () => {
  const ACCESS = { page: "brief", page_id: "p1", pages_version: 7, subjects: [
    subject("user", "u1", "owner@example.test", [["owner", perms(true, true, true)]]),
    subject("agent", "a1", "scribe", [["grant:page:propose", perms(true)], ["grant:page:produce", perms(true, false, false, true)]]),
  ] }

  it("lists an agent's propose grant as Propose, and ignores propose on a person", async () => {
    serve(
      { method: "GET", path: "/api/v1/pages/brief/access", body: ACCESS },
      { method: "GET", path: "/api/v1/pages/brief/grants", body: { page: "brief", grants: [
        grant("agent", "scribe", "a1", "propose"), grant("agent", "scribe", "a1", "produce", { panels: ["kpi"] }), grant("user", "x", "u2", "propose"),
      ] } },
    )
    const entries = await api().access(item())
    expect(entries.filter(e => e.via === "grant").map(e => [e.subjectType, e.subjectId, e.label, e.level])).toEqual([["agent", "a1", "scribe", "propose"]])
  })

  it("an agent's strongest live grant wins: Edit over Propose over Read", async () => {
    serve(
      { method: "GET", path: "/api/v1/pages/brief/access", body: ACCESS },
      { method: "GET", path: "/api/v1/pages/brief/grants", body: { page: "brief", grants: [grant("agent", "scribe", "a1", "propose"), grant("agent", "scribe", "a1", "read")] } },
    )
    expect((await api().access(item())).find(e => e.subjectType === "agent")?.level).toBe("propose")
  })

  it("changing an agent from Propose to Edit replaces propose, and leaves produce alone", async () => {
    serve(
      { method: "GET", path: "/api/v1/pages/brief/grants", body: { page: "brief", grants: [grant("agent", "scribe", "a1", "propose"), grant("agent", "scribe", "a1", "produce", { panels: ["kpi"] })] } },
      { method: "PUT", path: "/api/v1/pages/brief/grants", body: { page: "brief", grants: [] } },
      { method: "GET", path: "/api/v1/pages/brief/grants", body: { page: "brief", grants: [grant("agent", "scribe", "a1", "write"), grant("agent", "scribe", "a1", "produce")] } },
    )
    await api().share(item(), { subjectType: "agent", subjectId: "a1", label: "scribe", level: "write" })
    expect(calls.slice(1).map(c => [c.method, c.body ?? c.query.get("level")])).toEqual([
      ["PUT", { subject_type: "agent", subject: "a1", level: "write", replace_levels: ["propose"] }],
      ["GET", null],
    ])
  })
})

describe("folder settings: /page-folders/{slug}/acl", () => {
  const ACL = {
    folder: "fin", conditional_writes: true, acl_version: 4,
    acl: [
      { subject_type: "workspace", subject_id: "", label: "workspace", can_read: true, can_write: false, set_by: "o", set_by_user_id: "u1", set_at: "t" },
      { subject_type: "user", subject_id: "u3", label: "bo@example.test", can_read: true, can_write: true, set_by: "o", set_by_user_id: "u1", set_at: "t" },
    ],
  }

  it("reads Read or Edit from can_write and reports no default audience", async () => {
    serve({ method: "GET", path: "/api/v1/page-folders/fin/acl", body: ACL })
    const settings = await api().folderSettings("fin")
    expect(settings.defaultAudience).toBeNull()
    expect(settings.entries.map(e => [e.subjectType, e.subjectId, e.label, e.level, e.via])).toEqual([
      ["workspace", "", "Everyone in this workspace", "read", "folder"],
      ["user", "u3", "bo@example.test", "write", "folder"],
    ])
    expect(api().capabilities).toMatchObject({ folderDefaultAudience: false, folderLevels: ["read", "write"], atomicFolderSave: false })
  })

  it("saves by entry: DELETE spells the workspace twice, PUT sends can_write and no level", async () => {
    serve(
      { method: "GET", path: "/api/v1/page-folders/fin/acl", body: ACL },
      { method: "DELETE", path: "/api/v1/page-folders/fin/acl/workspace/workspace", status: 204 },
      { method: "PUT", path: "/api/v1/page-folders/fin/acl", body: ACL },
      { method: "PUT", path: "/api/v1/page-folders/fin/acl", body: ACL },
    )
    const original = (await api().folderSettings("fin")).entries
    serve(...routes)
    routes.unshift({ method: "GET", path: "/api/v1/page-folders/fin/acl", body: ACL })
    await api().saveFolderSettings("fin", { defaultAudience: null, entries: [
      { subjectType: "user", subjectId: "u3", label: "Bo", level: "read", via: "folder" },
      { subjectType: "crew", subjectId: "c1", label: "Research", level: "write", via: "folder" },
    ] }, original)
    expect(calls.slice(1).map(c => c.query.get("acl_version"))).toEqual(["4", "5", "6"])
    expect(calls.slice(1).map(c => [c.method, c.path, c.body])).toEqual([
      ["DELETE", "/api/v1/page-folders/fin/acl/workspace/workspace", undefined],
      ["PUT", "/api/v1/page-folders/fin/acl", { subject_type: "user", subject_id: "u3", can_write: false }],
      ["PUT", "/api/v1/page-folders/fin/acl", { subject_type: "crew", subject_id: "c1", can_write: true }],
    ])
  })

  it("refuses Comment on a folder and a default audience before writing anything", async () => {
    serve()
    await expect(api().saveFolderSettings("fin", { defaultAudience: null, entries: [{ subjectType: "user", subjectId: "u3", label: "Bo", level: "comment", via: "folder" }] })).rejects.toThrow(/Read or Edit/)
    await expect(api().saveFolderSettings("fin", { defaultAudience: "private", entries: [] })).rejects.toThrow(/default/)
    expect(calls).toEqual([])
  })
})

describe("bulk: per-page reviewed routes, no /pages/bulk", () => {
  const archiveWire = (over: Record<string, unknown> = {}) => ({
    dry_run: true, page_id: "p1", page: "brief", pages_version: 7, before: { archived: false }, after: { archived: true },
    impact: { removed_from_default_lists: true, access_changed: false, content_deleted: false }, changed: false, review_token: "a".repeat(64), ...over,
  })

  it("archive previews with dry_run + pages_version and confirms with the review token", async () => {
    serve(
      { method: "POST", path: "/api/v1/pages/brief/archive", body: archiveWire() },
      { method: "POST", path: "/api/v1/pages/old/archive", body: archiveWire({ page: "old", before: { archived: true } }) },
      { method: "POST", path: "/api/v1/pages/crew-doc/archive", status: 403, body: { error: "archiving is initiated by the page owner or an authorized workspace admin" } },
    )
    const items = [item(), item({ slug: "old", pagesVersion: 2 }), item({ slug: "crew-doc", pagesVersion: 1 })]
    const preview = await api().bulk({ action: "archive", items, dryRun: true })
    expect(calls.map(c => [c.path, c.body, ws(c)])).toEqual([
      ["/api/v1/pages/brief/archive", { dry_run: true, pages_version: 7 }, "ws1"],
      ["/api/v1/pages/old/archive", { dry_run: true, pages_version: 2 }, "ws1"],
      ["/api/v1/pages/crew-doc/archive", { dry_run: true, pages_version: 1 }, "ws1"],
    ])
    expect(preview.dryRun).toBe(true)
    expect(preview.items.map(r => [r.slug, r.ok, r.reason ?? ""])).toEqual([
      ["brief", true, ""],
      ["old", false, "Already archived"],
      ["crew-doc", false, "archiving is initiated by the page owner or an authorized workspace admin"],
    ])

    serve({ method: "POST", path: "/api/v1/pages/brief/archive", body: archiveWire({ dry_run: false, changed: true, pages_version: 8, review_token: undefined }) })
    const done = await api().bulk({ action: "archive", items: [item()], dryRun: false, reviewed: preview.items.filter(r => r.ok) })
    expect(calls[0].body).toEqual({ confirm: true, review_token: "a".repeat(64), pages_version: 7 })
    expect(done.items.map(r => [r.slug, r.ok])).toEqual([["brief", true]])
  })

  it("says that clients without an account can't open an archived App", async () => {
    const impact = { removed_from_default_lists: true, access_changed: true, content_deleted: false, client_links: 2 }
    serve({ method: "POST", path: "/api/v1/pages/brief/archive", body: archiveWire({ impact }) })
    const archive = await api().bulk({ action: "archive", items: [item()], dryRun: true })
    expect(archive.items[0].note).toBe("Clients can't open it while it is archived. 2 client links will stop working until you restore it.")
    serve({ method: "POST", path: "/api/v1/pages/brief/unarchive", body: archiveWire({ before: { archived: true }, impact: { ...impact, client_links: 1 } }) })
    const restore = await api().bulk({ action: "unarchive", items: [item()], dryRun: true })
    expect(restore.items[0].note).toBe("Clients can open it again: 1 client link.")
  })

  it("delete previews and confirms by the immutable id, and reports each refusal", async () => {
    const items = [item({ pageId: "p1", archived: true }), item({ slug: "two", pageId: "p2", pagesVersion: 3, archived: true }), item({ slug: "no-id", pageId: undefined, pagesVersion: 1 })]
    const wire = (id: string, links: number) => ({ dry_run: true, page_id: id, page: "x", pages_version: 7, content_state: `state-${id}`, client_links: links })
    serve(
      { method: "POST", path: "/api/v1/pages/%40p1/archive/delete", body: wire("p1", 2) },
      { method: "POST", path: "/api/v1/pages/%40p2/archive/delete", body: wire("p2", 0) },
    )
    const preview = await api().bulk({ action: "delete", items, dryRun: true })
    expect(calls.map(c => c.body)).toEqual([{ dry_run: true, pages_version: 7 }, { dry_run: true, pages_version: 3 }])
    expect(preview.items.map(r => [r.slug, r.ok])).toEqual([["brief", true], ["two", true], ["no-id", false]])
    expect(preview.items[0].note).toBe("2 client links end for good.")

    serve(
      { method: "POST", path: "/api/v1/pages/%40p1/archive/delete", status: 204 },
      { method: "POST", path: "/api/v1/pages/%40p2/archive/delete", status: 409, body: { error: "the page changed since the preview; preview again" } },
    )
    const done = await api().bulk({ action: "delete", items: items.slice(0, 2), dryRun: false, reviewed: preview.items.filter(r => r.ok) })
    expect(calls.map(c => c.body)).toEqual([{ confirm: true, pages_version: 7, content_state: "state-p1" }, { confirm: true, pages_version: 3, content_state: "state-p2" }])
    expect(done.items.map(r => [r.slug, r.ok, r.reason ?? ""])).toEqual([["brief", true, ""], ["two", false, "the page changed since the preview; preview again"]])

    serve()
    expect((await api().bulk({ action: "delete", items: items.slice(0, 1), dryRun: false })).items[0].ok).toBe(false)
    expect(calls).toEqual([])
  })

  it("never confirms an item without its preview", async () => {
    serve()
    const done = await api().bulk({ action: "unarchive", items: [item()], dryRun: false })
    expect(calls).toEqual([])
    expect(done.items[0]).toMatchObject({ ok: false, reason: expect.stringMatching(/preview/i) })
  })

  it("moving into a folder previews its real access impact and confirms against both versions", async () => {
    const change = (subject_type: string, subject_id: string, label: string, before: ReturnType<typeof perms>, after: ReturnType<typeof perms>) => ({ subject_type, subject_id, label, before, after })
    const review = {
      dry_run: true, page_id: "p1", page: "brief", pages_version: 7, from_folder: null, to_folder: { id: "f2", slug: "ops", acl_version: 3 },
      before: { subjects: [], withheld: false }, after: { subjects: [], withheld: false },
      changes: [change("user", "u4", "cy@example.test", perms(false), perms(true, true, true)), change("user", "u3", "bo@example.test", perms(true, true, true), perms(true))],
      changed: false, review_token: "b".repeat(64),
    }
    serve(
      { method: "GET", path: "/api/v1/page-folders/ops", body: { id: "f2", slug: "ops", name: "Ops", acl_version: 3, pages: [] } },
      { method: "POST", path: "/api/v1/page-folders/ops/pages", body: review },
    )
    const target = { slug: "ops", name: "Ops" }
    const preview = await api().bulk({ action: "move", items: [item({ folder: null })], folder: target, dryRun: true })
    expect(calls[1].body).toEqual({ page: "brief", pages_version: 7, acl_version: 3, dry_run: true })
    const [row] = preview.items
    expect(row.ok).toBe(true)
    expect(row.gains.map(e => [e.label, e.level])).toEqual([["cy@example.test", "write"]])
    expect(row.loses.map(e => [e.label, e.level])).toEqual([["bo@example.test", "write"]])

    serve({ method: "POST", path: "/api/v1/page-folders/ops/pages", body: { ...review, dry_run: false, changed: true, review_token: undefined } })
    await api().bulk({ action: "move", items: [item({ folder: null })], folder: target, dryRun: false, reviewed: preview.items })
    expect(calls[0].body).toEqual({ page: "brief", pages_version: 7, acl_version: 3, confirm: true, review_token: "b".repeat(64) })
  })

  it("a withheld folder ACL is said, not shown as no change", async () => {
    serve(
      { method: "GET", path: "/api/v1/page-folders/ops", body: { slug: "ops", acl_version: 3, pages: [] } },
      { method: "POST", path: "/api/v1/page-folders/ops/pages", body: { dry_run: true, page: "brief", pages_version: 7, to_folder: { id: "f2", slug: "ops", acl_version: 3 }, from_folder: null, before: { subjects: [], withheld: true }, after: { subjects: [], withheld: true }, changes: [], changed: false, review_token: "c".repeat(64) } },
    )
    const preview = await api().bulk({ action: "move", items: [item({ folder: null })], folder: { slug: "ops", name: "Ops" }, dryRun: true })
    expect(preview.items[0]).toMatchObject({ ok: true, gains: [], loses: [], note: expect.stringMatching(/cannot see/) })
  })

  it("moving to Unfiled has no server preview and says so, then removes with pages_version", async () => {
    serve()
    const preview = await api().bulk({ action: "move", items: [item()], folder: null, dryRun: true })
    expect(calls).toEqual([])
    expect(preview.items[0]).toMatchObject({ ok: true, note: expect.stringMatching(/not previewed/) })
    serve({ method: "DELETE", path: "/api/v1/page-folders/fin/pages/brief", body: { slug: "brief" } })
    await api().bulk({ action: "move", items: [item()], folder: null, dryRun: false, reviewed: preview.items })
    expect(calls.map(c => [c.method, c.path, c.body])).toEqual([["DELETE", "/api/v1/page-folders/fin/pages/brief", { pages_version: 7 }]])
  })

  it("share previews from the real access list and applies one grant per item", async () => {
    serve(
      { method: "GET", path: "/api/v1/pages/brief/access", body: { page: "brief", page_id: "p1", pages_version: 7, subjects: [] } },
      { method: "GET", path: "/api/v1/pages/brief/grants", body: { page: "brief", conditional_writes: true, grants: [] } },
      { method: "GET", path: "/api/v1/pages/memo/access", body: { page: "memo", page_id: "p2", pages_version: 1, subjects: [] } },
      { method: "GET", path: "/api/v1/pages/memo/grants", body: { page: "memo", grants: [grant("user", "ann@example.test", "u2", "write")] } },
    )
    const items = [item(), item({ slug: "memo" })]
    const preview = await api().bulk({ action: "share", items, subjectType: "user", subjectId: "u2", subjectLabel: "Ann", level: "comment", dryRun: true })
    expect(preview.items.map(r => [r.slug, r.ok, r.reason ?? "", r.gains.map(g => g.level)])).toEqual([
      ["brief", true, "", ["comment"]], ["memo", false, "Already has this access", []],
    ])
    serve({ method: "PUT", path: "/api/v1/pages/brief/grants", body: { page: "brief", grants: [grant("user", "ann", "u2", "comment")] } })
    await api().bulk({ action: "share", items: [item()], subjectType: "user", subjectId: "u2", subjectLabel: "Ann", level: "comment", dryRun: false, reviewed: preview.items })
    expect(calls.map(c => c.body)).toEqual([{ subject_type: "user", subject: "u2", level: "comment", expected_levels: [] }])
  })
})

describe("library state from the page fields", () => {
  it("archived and test come from the server's flags, never from the name", () => {
    const state = api().libraryState([item({ slug: "a", archived: true }), item({ slug: "b", name: "smoke test 3" }), item({ slug: "c", test: true })])
    expect([...state.archived]).toEqual(["a"])
    expect([...state.test]).toEqual(["c"])
  })
})

it.each([200, 503])("checks a lost replacement response once (verification %i)", async status => {
  const path = "/api/v1/pages/brief/grants"
  serve(
    { method: "GET", path, body: { grants: [grant("user", "ann", "u2", "write")] } },
    { method: "PUT", path, status: 502 },
    { method: "GET", path, status, body: { grants: [grant("user", "ann", "u2", "read")] } },
  )
  const result = api().share(item(), { subjectType: "user", subjectId: "u2", label: "Ann", level: "read" })
  if (status === 200) await expect(result).resolves.toBeUndefined()
  else await expect(result).rejects.toThrow(/couldn’t confirm/)
  expect(calls.map(c => c.method)).toEqual(["GET", "PUT", "GET"])
})

describe("concurrent sharing", () => {
  const request = { action: "share", subjectType: "user", subjectId: "u2", level: "write" } as const
  const path = "/api/v1/page-folders/fin/acl"
  const member = (subjectId: string, level: "read" | "write" = "read") => ({ subjectType: "user", subjectId, label: subjectId, level, via: "folder" } as const)
  const wire = (id: string, write = false) => ({ subject_type: "user", subject_id: id, can_write: write })

  it("reports each changed item and still shares the unchanged item", async () => {
    const items = ["removed", "added", "edited", "same"].map(slug => item({ slug }))
    serve(...items.flatMap(({ slug }) => [
      { method: "GET", path: `/api/v1/pages/${slug}/access`, body: { subjects: [] } },
      { method: "GET", path: `/api/v1/pages/${slug}/grants`, body: { conditional_writes: true, grants: slug === "added" ? [] : [grant("user", "ann", "u2", "read"), grant("user", "ann", "u2", "produce")] } },
    ]))
    const preview = await api().bulk({ ...request, items, dryRun: true })
    serve(...items.map(({ slug }) => ({ method: "PUT", path: `/api/v1/pages/${slug}/grants`, status: slug === "same" ? 200 : 409, body: { grants: [grant("user", "ann", "u2", "write")] } })))
    const result = await api().bulk({ ...request, items, dryRun: false, reviewed: preview.items })
    expect(calls.map(c => c.body)).toEqual([["read"], [], ["read"], ["read"]].map(expected_levels => ({ subject_type: "user", subject: "u2", level: "write", expected_levels })))
    expect(result.items.filter(r => !r.ok && r.reason?.includes("changed")).map(r => r.slug)).toEqual(["removed", "added", "edited"])
    expect(result.items[3].ok).toBe(true)
  })

  it("declines unprotected bulk and folder writes on older servers", async () => {
    serve(
      { method: "GET", path: "/api/v1/pages/brief/access", body: { subjects: [] } },
      { method: "GET", path: "/api/v1/pages/brief/grants", body: { grants: [grant("user", "ann", "u2", "read")] } },
      { method: "GET", path, body: { acl_version: 4, acl: [] } },
    )
    const preview = await api().bulk({ ...request, items: [item()], dryRun: true })
    expect(preview.items[0].reason).toMatch(/Update the server/)
    await expect(api().saveFolderSettings("fin", { defaultAudience: null, entries: [member("u2")] }, [])).rejects.toThrow(/Update the server/)
    expect(calls.every(c => c.method === "GET")).toBe(true)
  })

  it("preserves unrelated additions, removals and level changes", async () => {
    serve({ method: "GET", path, body: { conditional_writes: true, acl_version: 7, acl: [wire("added"), wire("edited", true), wire("mine")] } },
      { method: "PUT", path, body: {} })
    await api().saveFolderSettings("fin", { defaultAudience: null, entries: [member("removed"), member("edited"), member("mine", "write")] },
      [member("removed"), member("edited"), member("mine")])
    expect(calls.slice(1).map(c => [c.method, c.query.get("acl_version"), c.body])).toEqual([["PUT", "7", wire("mine", true)]])
  })

  it.each([
    { name: "removed", was: [member("u")], now: [], wanted: [member("u", "write")] },
    { name: "added", was: [], now: [wire("u", true)], wanted: [member("u")] },
    { name: "edited", was: [member("u")], now: [wire("u", true)], wanted: [] },
  ])("refuses a conflicting folder edit when the member was $name", async ({ was, now, wanted }) => {
    serve({ method: "GET", path, body: { conditional_writes: true, acl_version: 7, acl: now } })
    await expect(api().saveFolderSettings("fin", { defaultAudience: null, entries: wanted }, was)).rejects.toThrow(/Folder access changed/)
    expect(calls).toHaveLength(1)
  })
})

it.each([200, 503])("checks a lost bulk response once and never repeats the grant (%i)", async status => {
  const path = "/api/v1/pages/brief/grants"
  const request = { action: "share", subjectType: "user", subjectId: "u2", level: "write", items: [item()] } as const
  serve({ method: "GET", path: "/api/v1/pages/brief/access", body: { subjects: [] } },
    { method: "GET", path, body: { conditional_writes: true, grants: [] } })
  const preview = await api().bulk({ ...request, items: [item()], dryRun: true })
  serve({ method: "PUT", path, status: 502 }, { method: "GET", path, status, body: { grants: [grant("user", "ann", "u2", "write")] } })
  const result = await api().bulk({ ...request, items: [item()], dryRun: false, reviewed: preview.items })
  expect(calls.map(c => c.method)).toEqual(["PUT", "GET"])
  expect(result.items[0].ok).toBe(status === 200)
  if (status !== 200) expect(result.items[0].reason).toMatch(/unconfirmed/i)
})

it("keeps an uncertain archive deletion separate from a refusal", async () => {
  serve({ method: "POST", path: "/api/v1/pages/%40p1/archive/delete", status: 502 })
  const items = [item({ pageId: "p1", archived: true })]
  const reviewed = [{ slug: "brief", ok: true, gains: [], loses: [], review: { pageId: "p1", pagesVersion: 7, contentState: "state-p1" } }]
  const done = await api().bulk({ action: "delete", items, dryRun: false, reviewed })
  expect(done.items[0]).toMatchObject({ ok: false, unconfirmed: true })
  expect(calls).toHaveLength(1)
})
