/**
 * The Pages card library — the ACL and the page's own facts (PRD §7.1b,
 * §10b.1).
 *
 * These cards used to be reachable only through a `PageSettings` modal, and
 * this file used to mount that modal to reach them. The modal is deleted: the
 * editor gives each card a named section instead. Every assertion below is
 * the same assertion, re-homed onto the card that carries the behaviour, so
 * the split cost no coverage. Two things went with the modal and are gone
 * from here: the SubBar button that opened it, and the dialog chrome itself.
 *
 * What is pinned here is what a wrong pixel costs someone:
 *
 *   · A grant with no issuer is an ACL nobody can audit (§7.1b), and
 *     `granted_by_user_id` is NOT NULL precisely so this line can always be
 *     drawn.
 *   · A grant drawn as though it worked, when the server has already declared
 *     it inert, is the exact failure `inertReason()` exists to prevent —
 *     somebody believes access was granted. The reason must arrive verbatim.
 *   · `read` opens the page and unseals nothing. A card that warned it decided
 *     nothing would now be lying about a working grant; a card that drew it as
 *     full access would be lying the other way.
 *   · A revoke that fires on the first click is one misclick away from
 *     locking a crew out of a page.
 *   · A refused write that clears the form, or removes the row it failed to
 *     remove, is #1563 all over again: rule 1 (check ok first) and rule 3
 *     (never destroy the state a retry needs).
 */
import { setPublicOrigin } from "@/lib/public-address"
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest"
import React from "react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { render, screen, fireEvent, cleanup, waitFor, within } from "@testing-library/react"

vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn(), message: vi.fn() } }))
vi.mock("@/hooks/use-mobile", () => ({ useIsMobile: () => false }))

import * as cards from "@/components/features/pages/page-settings"
import {
  AccessCard,
  PanelVersionsCard,
  SharingCard,
  pagePanelIDs,
} from "@/components/features/pages/page-settings"
import { toPageGrant, type WirePageDetail } from "@/hooks/use-page-grants"

// ── Fixtures ───────────────────────────────────────────────────────────────

const INERT_REASON = "the human who issued it is no longer a member of this workspace"

const GRANTS = {
  page: "fleet-201",
  grants: [
    {
      subject_type: "agent",
      subject: "watcher",
      subject_id: "ag1",
      level: "produce",
      panels: ["sluzby"],
      granted_by: "ada@example.com",
      granted_by_user_id: "u1",
      granted_at: "2026-08-01T09:00:00Z",
      live: true,
    },
    {
      subject_type: "crew",
      subject: "lookout",
      subject_id: "cr1",
      level: "read",
      granted_by: "bob@example.com",
      granted_by_user_id: "u2",
      granted_at: "2026-07-20T09:00:00Z",
      live: false,
      inert_reason: INERT_REASON,
    },
  ],
}

const VERSIONS = {
  page: "fleet-201",
  retained: 50,
  versions: [
    {
      seq: 4,
      created_at: "2026-08-10T08:00:00Z",
      author: "user/u1",
      author_label: "ada@example.com",
      name: "Flotila .201",
      panel_count: 2,
      current: true,
    },
    {
      seq: 3,
      created_at: "2026-08-02T08:00:00Z",
      author: "agent/watcher",
      author_label: "watcher",
      name: "Flotila .201",
      panel_count: 1,
      current: false,
    },
  ],
}

const CREW_OWNED: WirePageDetail = {
  id: "cpage1",
  slug: "fleet-201",
  name: "Flotila .201",
  description: "Ship telemetry",
  owner: "crew/lookout",
  panels: [
    { id: "sluzby", schema: "status.v1", span: 8 },
    { id: "zatizeni", schema: "metric.v1", span: 4 },
  ],
  created_at: "2026-07-01T08:00:00Z",
  updated_at: "2026-08-10T08:00:00Z",
}

const USER_OWNED: WirePageDetail = {
  id: "cpage2",
  slug: "nightly-close",
  name: "Nightly close",
  owner: "user/ada@example.com",
  panels: [{ id: "total", schema: "metric.v1", span: 12 }],
  created_at: "2026-07-04T08:00:00Z",
  updated_at: "2026-08-01T08:00:00Z",
}

// ── Harness ────────────────────────────────────────────────────────────────

function jsonResponse(status: number, body: unknown): Response {
  return {
    ok: status >= 200 && status < 300,
    status,
    headers: { get: () => null },
    json: async () => body,
    text: async () => JSON.stringify(body),
  } as unknown as Response
}

interface Routes {
  /** Answer for `GET …/grants`. */
  grants?: Response
  /** Answer for `GET …/versions`. */
  versions?: Response
  /** Answer for `DELETE …/grants`. */
  revoke?: Response
  /** Answer for `PUT …/grants`. */
  grant?: Response
  /** Answer for `POST …/rollback`. */
  rollback?: Response
}

function mount(page: WirePageDetail, routes: Routes = {}) {
  const calls: Array<{ method: string; url: string }> = []
  const mockFetch = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input)
    const method = (init?.method ?? "GET").toUpperCase()
    calls.push({ method, url })
    if (url.includes("/rollback")) return routes.rollback ?? jsonResponse(200, { rolled_back_to: 3 })
    if (url.includes("/versions")) return routes.versions ?? jsonResponse(200, VERSIONS)
    if (url.includes("/grants")) {
      if (method === "DELETE") return routes.revoke ?? jsonResponse(200, { page: page.slug, grants: [] })
      if (method === "PUT") return routes.grant ?? jsonResponse(200, GRANTS)
      return routes.grants ?? jsonResponse(200, GRANTS)
    }
    return jsonResponse(404, { error: `unrouted ${method} ${url}` })
  })
  vi.stubGlobal("fetch", mockFetch)

  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
  render(
    <QueryClientProvider client={qc}>
      <AccessCard workspaceId="ws-1" slug={page.slug!} panelIDs={pagePanelIDs(page)} />
    </QueryClientProvider>,
  )
  return { calls, mockFetch }
}

/**
 * One card per mount, because that is now the only way they are ever drawn.
 *
 * These used to arrive stacked — first by the settings modal, then by the
 * `GeneralCard` composition that outlived it. Both are deleted; the editor
 * mounts the version log in History by itself, and the facts that used to
 * sit beside it are a strip under the editor's header (editor-header.tsx).
 */
function mountVersions(routes: Routes = {}) {
  const calls: Array<{ method: string; url: string }> = []
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input)
      const method = (init?.method ?? "GET").toUpperCase()
      calls.push({ method, url })
      if (url.includes("/rollback")) return routes.rollback ?? jsonResponse(200, { rolled_back_to: 3 })
      if (url.includes("/versions")) return routes.versions ?? jsonResponse(200, VERSIONS)
      return jsonResponse(404, { error: `unrouted ${method} ${url}` })
    }),
  )
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
  render(
    <QueryClientProvider client={qc}>
      <PanelVersionsCard workspaceId="ws-1" slug="fleet-201" />
    </QueryClientProvider>,
  )
  return { calls }
}

function grantRows(): HTMLElement[] {
  return Array.from(document.querySelectorAll<HTMLElement>("[data-slot='page-grant']"))
}

beforeEach(() => cleanup())
afterEach(() => vi.unstubAllGlobals())

// ── 1. Grants render with issuer and verdict ───────────────────────────────

describe("the Access card", () => {
  it("names the human who issued each grant, and the server's live verdict", async () => {
    mount(CREW_OWNED)
    await waitFor(() => expect(grantRows()).toHaveLength(2))

    const live = grantRows().find((r) => r.dataset.live === "true")!
    // §7.1b rule 1: only a human issues a grant, and the audit trail is the
    // reason granted_by_user_id is NOT NULL.
    expect(live.textContent).toContain("Granted by")
    expect(live.textContent).toContain("ada@example.com")
    expect(live.textContent).toContain("live")
    // A produce grant says what it is scoped to; the scope is the whole point
    // of the level (§7.1b — one agent cannot overwrite another's panel).
    expect(live.textContent).toContain("panels: sluzby")

    const inert = grantRows().find((r) => r.dataset.live === "false")!
    expect(inert.textContent).toContain("bob@example.com")
  })

  it("draws an inert grant as inert and repeats the server's reason verbatim", async () => {
    mount(CREW_OWNED)
    await waitFor(() => expect(grantRows()).toHaveLength(2))

    const inert = grantRows().find((r) => r.dataset.live === "false")
    expect(inert).toBeTruthy()
    // Not "inert" alone: the reason is the only thing that says what to fix.
    expect(inert!.textContent).toContain(`inert — ${INERT_REASON}`)
    // …and the live row is not smeared with the same warning.
    const live = grantRows().find((r) => r.dataset.live === "true")!
    expect(live.textContent).not.toContain("inert")
  })

  it("draws a `read` row as an ordinary live grant, with no warning beside it", async () => {
    mount(CREW_OWNED)
    await waitFor(() => expect(grantRows()).toHaveLength(2))

    const read = grantRows().find((r) => r.dataset.level === "read")!
    // The warning that used to sit here said `read` decided nothing. It decides
    // page reach now, and a card still carrying that sentence would tell an
    // owner their working grant is dead.
    expect(read.querySelector("[data-slot='grant-read-caveat']")).toBeNull()
    expect(read.textContent).not.toContain("decides nothing")
    expect(read.textContent).toContain("lookout")
  })

  it("shows the server's own sentence when the ACL is not this caller's to read", async () => {
    const refusal =
      "only the page owner or a workspace admin may read or change this page's grants; " +
      "a `write` grant rearranges the page, it does not widen who reaches it (§7.1 rule 3)"
    mount(CREW_OWNED, { grants: jsonResponse(403, { error: refusal }) })

    await waitFor(() => expect(screen.getByText(refusal)).toBeTruthy())
    expect(grantRows()).toHaveLength(0)
  })
})

// ── 2. Revoke confirms ─────────────────────────────────────────────────────

describe("revoke", () => {
  it("asks before removing anything", async () => {
    const { calls } = mount(CREW_OWNED)
    await waitFor(() => expect(grantRows()).toHaveLength(2))

    fireEvent.click(screen.getByLabelText("Revoke produce from agent/watcher"))

    // Nothing has been sent yet — the first click opens a question.
    expect(calls.filter((c) => c.method === "DELETE")).toHaveLength(0)
    const dialog = await screen.findByRole("alertdialog")
    expect(dialog.textContent).toContain("Revoke this grant")
    expect(dialog.textContent).toContain("agent/watcher")

    fireEvent.click(within(dialog).getByRole("button", { name: "Revoke" }))

    await waitFor(() => expect(calls.filter((c) => c.method === "DELETE")).toHaveLength(1))
    const sent = calls.find((c) => c.method === "DELETE")!.url
    expect(sent).toContain("subject_type=agent")
    expect(sent).toContain("subject=watcher")
    expect(sent).toContain("level=produce")
  })

  it("removes nothing and cancels cleanly when the question is declined", async () => {
    const { calls } = mount(CREW_OWNED)
    await waitFor(() => expect(grantRows()).toHaveLength(2))

    fireEvent.click(screen.getByLabelText("Revoke produce from agent/watcher"))
    const dialog = await screen.findByRole("alertdialog")
    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }))

    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull())
    expect(calls.filter((c) => c.method === "DELETE")).toHaveLength(0)
    expect(grantRows()).toHaveLength(2)
  })

  it("shows the server's sentence on a refusal and changes nothing on screen", async () => {
    const refusal =
      "only a human may issue or revoke a page grant (§7.1b rule 1); an agent with `write` " +
      "may rebuild the page but can never widen who reaches it"
    const { calls } = mount(CREW_OWNED, { revoke: jsonResponse(403, { error: refusal }) })
    await waitFor(() => expect(grantRows()).toHaveLength(2))

    fireEvent.click(screen.getByLabelText("Revoke produce from agent/watcher"))
    const dialog = await screen.findByRole("alertdialog")
    fireEvent.click(within(dialog).getByRole("button", { name: "Revoke" }))

    // Rule 2: the server's own words, not "HTTP 403".
    await waitFor(() => expect(screen.getByText(refusal)).toBeTruthy())
    // Rules 1 and 3: nothing was invalidated, nothing was optimistically
    // removed. Both rows are exactly where they were.
    expect(grantRows()).toHaveLength(2)
    expect(grantRows().find((r) => r.dataset.level === "produce")!.textContent).toContain("watcher")
    // One DELETE, and no refetch of the list it did not change.
    expect(calls.filter((c) => c.method === "DELETE")).toHaveLength(1)
    expect(calls.filter((c) => c.method === "GET" && c.url.includes("/grants"))).toHaveLength(1)
  })
})

// ── 3. A refused grant keeps what a retry needs ────────────────────────────

describe("issuing a grant", () => {
  it("keeps the typed reference and shows the refusal when the server says no", async () => {
    const refusal = "no member of this workspace matches user \"ghost@example.com\""
    mount(CREW_OWNED, { grant: jsonResponse(400, { error: refusal }) })
    await waitFor(() => expect(grantRows()).toHaveLength(2))

    const subject = screen.getByLabelText("Subject") as HTMLInputElement
    fireEvent.change(subject, { target: { value: "ghost@example.com" } })
    fireEvent.change(screen.getByLabelText("Level"), { target: { value: "write" } })
    fireEvent.click(screen.getByRole("button", { name: /grant/i }))

    await waitFor(() => expect(screen.getByText(refusal)).toBeTruthy())
    // #1563 rule 3: the buffer a retry needs is untouched.
    expect(subject.value).toBe("ghost@example.com")
    expect(grantRows()).toHaveLength(2)
  })

  it("offers the panel scope for produce and for nothing else", async () => {
    mount(CREW_OWNED)
    await waitFor(() => expect(grantRows()).toHaveLength(2))

    // The form opens on produce, where a scope means something.
    expect(screen.getByLabelText("Panels")).toBeTruthy()
    fireEvent.change(screen.getByLabelText("Level"), { target: { value: "read" } })
    expect(screen.queryByLabelText("Panels")).toBeNull()
  })
})

describe("the panel versions card", () => {
  it("lists the version history with who authored each version", async () => {
    mountVersions()
    await waitFor(() =>
      expect(document.querySelectorAll("[data-slot='page-version']")).toHaveLength(2),
    )
    const rows = Array.from(document.querySelectorAll<HTMLElement>("[data-slot='page-version']"))
    expect(rows[0].textContent).toContain("v4")
    expect(rows[0].textContent).toContain("ada@example.com")
    expect(rows[0].textContent).toContain("current")
    // A version authored by an agent is credited to the agent (§10b.1 — the
    // one who breaks it is rarely the one who notices).
    expect(rows[1].textContent).toContain("watcher")
    // The other half of the split: no page facts travel with it.
    expect(document.querySelector("[data-fact='owner']")).toBeNull()
  })

  it("asks before restoring a panel version, and names what it does to the data", async () => {
    const { calls } = mountVersions()
    await waitFor(() =>
      expect(document.querySelectorAll("[data-slot='page-version']")).toHaveLength(2),
    )

    // The control is named for its own effect. History carries three
    // restores and the other two write a draft and a publication, so no two
    // of them may share a verb.
    fireEvent.click(screen.getByLabelText("Restore panel version 3"))
    expect(calls.filter((c) => c.url.includes("/rollback"))).toHaveLength(0)

    const dialog = await screen.findByRole("alertdialog")
    // §10b.1: it restores structure, never numbers — and it is the one
    // restore of the three that writes the live definition.
    expect(dialog.textContent).toContain("writes the live definition")
    expect(dialog.textContent).toContain("arrives with no data")
    expect(dialog.textContent).toContain("appends a new version")

    fireEvent.click(within(dialog).getByRole("button", { name: "Restore panel version" }))
    await waitFor(() => expect(calls.filter((c) => c.url.includes("/rollback"))).toHaveLength(1))
    expect(calls.find((c) => c.url.includes("/rollback"))!.method).toBe("POST")
  })
})

// ── 4b. What the library no longer has ─────────────────────────────────────

describe("the card library", () => {
  it("exports neither the settings modal nor the composition that outlived it", () => {
    // Neither is deprecated; both are deleted. The modal was a second,
    // unrouted place to change a page's ACL from. `GeneralCard` was the
    // thin stack of PageFactsCard and PanelVersionsCard kept so existing
    // importers would not break — and once the sections mounted the two
    // halves directly, nothing imported it and its own test was the only
    // thing rendering it.
    expect((cards as Record<string, unknown>).PageSettings).toBeUndefined()
    expect((cards as Record<string, unknown>).GeneralCard).toBeUndefined()
    // The "General" table that printed the owner as a raw id went with them:
    // the facts are the strip under the editor's header, the owner and the
    // folder are Properties.
    expect((cards as Record<string, unknown>).PageFactsCard).toBeUndefined()
  })
})

// ── 5. The normaliser's two honesty rules ──────────────────────────────────
//
// What was section 5 — "the /pages shell opens settings from the SubBar,
// beside Edit" — is deleted rather than re-homed. It asserted the modal's
// chrome and the toolbar button that opened it, and the new design has
// neither: the cards are reached through the editor's Access and History
// sections, whose own tests live in components/features/pages/editor.

// ── Everyone in this workspace (#2533) ─────────────────────────────────────

describe("granting to everyone in this workspace", () => {
  it("offers the workspace as a subject kind with no reference to type, read or write only, and sends no subject", async () => {
    const { mockFetch } = mount(USER_OWNED)
    await waitFor(() => expect(screen.getByLabelText("Subject kind")).toBeTruthy())

    const kind = screen.getByLabelText("Subject kind") as HTMLSelectElement
    expect(Array.from(kind.options).map((o) => o.textContent)).toEqual(["user", "crew", "agent", "Everyone in this workspace"])
    // The form opens on produce; the workspace never produces, so the
    // switch of kind moves the level to one it may hold.
    expect((screen.getByLabelText("Level") as HTMLSelectElement).value).toBe("produce")
    fireEvent.change(kind, { target: { value: "workspace" } })

    expect(screen.queryByLabelText("Subject")).toBeNull()
    const level = screen.getByLabelText("Level") as HTMLSelectElement
    expect(Array.from(level.options).map((o) => o.value)).toEqual(["read", "write"])
    expect(level.value).toBe("read")
    expect(screen.queryByLabelText("Panels")).toBeNull()

    fireEvent.change(level, { target: { value: "write" } })
    fireEvent.click(screen.getByRole("button", { name: "Grant" }))
    await waitFor(() => expect(mockFetch.mock.calls.some(([, init]) => (init as RequestInit | undefined)?.method === "PUT")).toBe(true))
    const put = mockFetch.mock.calls.find(([, init]) => (init as RequestInit | undefined)?.method === "PUT")!
    expect(JSON.parse(String((put[1] as RequestInit).body))).toEqual({ subject_type: "workspace", level: "write" })
  })
})

// R71 §0.14/1: only the page's owner delegates Edit to an agent, of the spec
// (write) or of the data (produce). The server says whether the caller may;
// the form hides the choice otherwise.
describe("agent Edit is offered to the page owner only", () => {
  const levelsForAgent = async (grants: Response) => {
    mount(CREW_OWNED, { grants })
    await waitFor(() => expect(grantRows()).toHaveLength(2))
    fireEvent.change(screen.getByLabelText("Subject kind"), { target: { value: "agent" } })
    return Array.from((screen.getByLabelText("Level") as HTMLSelectElement).options).map((o) => o.value)
  }

  it.each([
    ["the server says the caller may not", { ...GRANTS, can_delegate_agent_edit: false }, ["read"]],
    ["the server does not say", GRANTS, ["read"]],
    ["the caller owns the page", { ...GRANTS, can_delegate_agent_edit: true }, ["read", "produce", "write"]],
  ])("when %s", async (_name, body, want) => {
    expect(await levelsForAgent(jsonResponse(200, body))).toEqual(want)
  })

  it("moves a non-owner's produce choice to read on switching to an agent", async () => {
    mount(CREW_OWNED, { grants: jsonResponse(200, { ...GRANTS, can_delegate_agent_edit: false }) })
    await waitFor(() => expect(grantRows()).toHaveLength(2))
    expect((screen.getByLabelText("Level") as HTMLSelectElement).value).toBe("produce")
    fireEvent.change(screen.getByLabelText("Subject kind"), { target: { value: "agent" } })
    expect((screen.getByLabelText("Level") as HTMLSelectElement).value).toBe("read")
    expect(screen.queryByLabelText("Panels")).toBeNull()
  })

  it("offers a crew produce only to the owner: its agents push with it", async () => {
    mount(CREW_OWNED, { grants: jsonResponse(200, { ...GRANTS, can_delegate_agent_edit: false }) })
    await waitFor(() => expect(grantRows()).toHaveLength(2))
    fireEvent.change(screen.getByLabelText("Subject kind"), { target: { value: "crew" } })
    expect(Array.from((screen.getByLabelText("Level") as HTMLSelectElement).options).map((o) => o.value)).toEqual(["read", "write"])
  })

  it("still offers write to a person when the caller may not delegate agent Edit", async () => {
    mount(CREW_OWNED, { grants: jsonResponse(200, { ...GRANTS, can_delegate_agent_edit: false }) })
    await waitFor(() => expect(grantRows()).toHaveLength(2))
    fireEvent.change(screen.getByLabelText("Subject kind"), { target: { value: "user" } })
    const level = screen.getByLabelText("Level") as HTMLSelectElement
    expect(Array.from(level.options).map((o) => o.value)).toContain("write")
  })
})

describe("toPageGrant", () => {
  it("treats an unreadable verdict as inert, never as live", () => {
    // The server always sends `live`. If a build ever reads a row without
    // one, the safe direction of the mistake is the pessimistic one: showing
    // a grant as working when it is not is the failure inertReason() exists
    // to prevent.
    expect(toPageGrant({ subject_type: "user", subject: "a@b.c", level: "write" }).live).toBe(false)
    expect(toPageGrant({ live: true } as never).live).toBe(true)
    // Truthy-but-not-true is not a verdict.
    expect(toPageGrant({ live: "yes" } as never).live).toBe(false)
  })

  it("keeps the produce scope empty when the grant covers the whole page", () => {
    // A null panel_ids column means "every panel". Inventing a list here
    // would describe an agent as scoped to nothing.
    expect(toPageGrant({ level: "produce" }).panels).toEqual([])
    expect(toPageGrant({ level: "produce", panels: ["a", " ", "b"] }).panels).toEqual(["a", "b"])
  })

  it("drops the inert reason once the server says the grant is live", () => {
    const g = toPageGrant({ live: true, inert_reason: "stale text from a previous read" })
    expect(g.inertReason).toBeNull()
  })
})

describe("a form that gives access, while it is being written and after", () => {
  function hold(method: string) {
    let answer!: (r: Response) => void
    const sent: unknown[] = []
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      if ((init?.method ?? "GET").toUpperCase() === method) {
        sent.push(JSON.parse(String(init?.body)))
        return new Promise<Response>((resolve) => { answer = resolve })
      }
      return String(input).includes("/grants") ? jsonResponse(200, GRANTS) : jsonResponse(200, { links: [] })
    }))
    return { sent, answer: (body: unknown) => answer(jsonResponse(200, body)) }
  }
  const show = (card: React.ReactNode) => render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })}>{card}</QueryClientProvider>,
  )

  it("does not widen the next grant to every panel", async () => {
    const write = hold("PUT")
    show(<AccessCard workspaceId="ws-1" slug="fleet-201" panelIDs={pagePanelIDs(CREW_OWNED)} />)
    await waitFor(() => expect(grantRows()).toHaveLength(2))
    fireEvent.change(screen.getByLabelText("Level"), { target: { value: "produce" } })
    fireEvent.change(screen.getByLabelText("Panels"), { target: { value: "sluzby" } })
    fireEvent.change(screen.getByLabelText("Subject"), { target: { value: "ada@example.com" } })
    fireEvent.click(screen.getByRole("button", { name: /grant/i }))
    await waitFor(() => expect(write.sent).toHaveLength(1))
    for (const name of ["Subject kind", "Subject", "Level", "Panels"]) expect(screen.getByLabelText(name)).toBeDisabled()
    write.answer(GRANTS)
    await waitFor(() => expect(screen.getByLabelText("Subject")).toBeEnabled())
    expect(screen.getByLabelText("Subject")).toHaveValue("")
    expect(screen.getByLabelText("Panels")).toHaveValue("sluzby")
  })

  it.each([
    { on: "a document", documentContent: true, chosen: "write", next: "read" },
    { on: "a page", documentContent: false, chosen: "write", next: "write" },
    { on: "a page", documentContent: false, chosen: "read", next: "read" },
  ])("after $chosen on $on the next grant starts from $next", async ({ documentContent, chosen, next }) => {
    const write = hold("PUT")
    show(<AccessCard workspaceId="ws-1" slug="fleet-201" panelIDs={pagePanelIDs(CREW_OWNED)} documentContent={documentContent} />)
    await waitFor(() => expect(grantRows()).toHaveLength(2))
    fireEvent.change(screen.getByLabelText("Level"), { target: { value: chosen } })
    fireEvent.change(screen.getByLabelText("Subject"), { target: { value: "ada@example.com" } })
    fireEvent.click(screen.getByRole("button", { name: /grant/i }))
    await waitFor(() => expect(write.sent).toHaveLength(1))
    expect(write.sent[0]).toMatchObject({ level: chosen })
    write.answer(GRANTS)
    await waitFor(() => expect(screen.getByLabelText("Subject")).toHaveValue(""))
    expect(screen.getByLabelText("Level")).toHaveValue(next)
  })

  it("starts the next public link from the defaults", async () => {
    const write = hold("POST")
    show(<SharingCard workspaceId="ws-1" slug="fleet-201" />)
    const days = await screen.findByLabelText("Days until the link expires")
    const password = screen.getByLabelText("Password for the link")
    const provenance = screen.getByRole("checkbox", { name: /Show provenance/ })
    fireEvent.change(days, { target: { value: "7" } })
    fireEvent.change(password, { target: { value: "fixture" } })
    fireEvent.click(provenance)
    fireEvent.click(screen.getByRole("button", { name: "Publish" }))
    await waitFor(() => expect(write.sent).toEqual([{ expires_in_days: 7, password: "fixture", show_provenance: true }]))
    for (const field of [days, password, provenance]) expect(field).toBeDisabled()
    write.answer({ id: "l1", url: "https://example.com/p/1", live: true })
    await waitFor(() => expect(days).toBeEnabled())
    expect(days).toHaveValue("")
    expect(password).toHaveValue("")
    expect(provenance).not.toBeChecked()
  })
})

describe("a link shown once", () => {
  it.each([
    ["the public address of the server", "https://crew.example.com", "/p/tok", "https://crew.example.com/p/tok"],
    ["the address open now when the server has none", "", "/p/tok", `${window.location.origin}/p/tok`],
    ["nothing when it is already whole", "https://crew.example.com", "https://out.example.com/p/tok", "https://out.example.com/p/tok"],
    ["the public address, for a webhook", "https://crew.example.com", "/api/v1/page-webhooks/tok", "https://crew.example.com/api/v1/page-webhooks/tok"],
  ])("is shown and copied with %s", async (_, publicUrl, url, whole) => {
    const writeText = vi.fn(async () => {})
    Object.defineProperty(navigator, "clipboard", { value: { writeText }, configurable: true })
    setPublicOrigin(publicUrl)
    try {
      render(<cards.OneTimeSecret url={url} onDone={vi.fn()} />)
      expect(screen.getByText(whole)).toBeInTheDocument()
      fireEvent.click(screen.getByRole("button", { name: "Copy" }))
      expect(writeText).toHaveBeenCalledWith(whole)
      expect(await screen.findByRole("button", { name: "Copied" })).toBeInTheDocument()
    } finally { setPublicOrigin("") }
  })
})
