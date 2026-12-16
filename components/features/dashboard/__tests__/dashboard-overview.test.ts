import { describe, expect, it } from "vitest"

import {
  attentionOverflow,
  attentionState,
  buildAttentionItems,
  expiringKeys,
  deriveFleetHealth,
  heldForWorkspace,
  kpisFromInsights,
} from "@/components/features/dashboard/dashboard-overview"
import type { AgentSummary, CrewSummary, RunInsightsResponse } from "@/app/(dashboard)/dashboard-types"
import type { InboxItem } from "@/hooks/use-inbox"

const crew: CrewSummary = { id: "crew-1", name: "Docs", slug: "docs", color: "blue", icon: null }
const agent = (status: string): AgentSummary => ({
  id: `agent-${status}`,
  name: status,
  slug: status.toLowerCase(),
  role_title: null,
  agent_role: "SPECIALIST",
  status,
  crew: { name: "Docs", slug: "docs", color: "blue" },
  crew_id: "crew-1",
  _count: { skills: 0, credentials: 0, chats: 0 },
})

describe("dashboard overview derivations", () => {
  it("uses the canonical inbox kinds and capacity holds for the attention strip", () => {
    const inbox = [
      { id: "w1", kind: "waitpoint", state: "unread" },
      { id: "f1", kind: "failed_run", state: "read" },
    ] as InboxItem[]
    // Takes holds already scoped to this workspace and deduped per crew —
    // see heldForWorkspace, which is what the page now feeds it.
    const items = buildAttentionItems({
      inbox,
      heldCrews: [{ crew_id: "crew-1", reason: "host_memory", since: "2026-01-01", waited_ms: 5000 }],
      reviewCount: 2,
    })

    expect(items.map((item) => item.id)).toEqual(["approvals", "failures", "reviews", "capacity"])
    expect(items[0].label).toBe("1 decision waiting")
    expect(items[0].href).toBe("/inbox?attention=approvals")
  })

  it("counts attention labels from the server aggregate when provided (#2187)", () => {
    // One failed run in the windowed rows, 6 active ones past it: the label
    // must read the aggregate, not the window, or the headline plateaus.
    const inbox = [{ id: "f1", kind: "failed_run", state: "read" }] as InboxItem[]
    const items = buildAttentionItems({
      inbox,
      heldCrews: [],
      reviewCount: 0,
      activeByKind: { failed_run: 6, schedule_missed: 2, waitpoint: 1 },
      decisionCount: 1,
    })
    expect(items.map((item) => item.id)).toEqual(["approvals", "failures", "schedules"])
    expect(items[0].label).toBe("1 decision waiting")
    expect(items[1].label).toBe("6 failed runs")
    expect(items[2].label).toBe("2 schedule alerts")
    expect(items[2].href).toBe("/inbox?attention=schedule-alerts")
  })

  it("links to every kind included in the failure count", () => {
    const base = { inbox: [] as InboxItem[], heldCrews: [], reviewCount: 0 }
    const circuitOnly = buildAttentionItems({ ...base, activeByKind: { schedule_circuit_breaker_tripped: 2 } })
    expect(circuitOnly[0].label).toBe("2 run alerts")
    expect(circuitOnly[0].href).toBe("/inbox?attention=run-alerts")

    const mixed = buildAttentionItems({ ...base, activeByKind: { failed_run: 1, schedule_circuit_breaker_tripped: 1 } })
    expect(mixed[0].label).toBe("2 run alerts")
    expect(mixed[0].href).toBe("/inbox?attention=run-alerts")
  })

  it("opens the approval category even when the window contains just one row", () => {
    const inbox = [{ id: "w1", kind: "waitpoint", state: "unread" }] as InboxItem[]
    const twoTotal = buildAttentionItems({
      inbox,
      heldCrews: [],
      reviewCount: 0,
      activeByKind: { waitpoint: 2 },
      decisionCount: 2,
    })
    expect(twoTotal[0].label).toBe("2 decisions waiting")
    expect(twoTotal[0].href).toBe("/inbox?attention=approvals")

    // The category remains selected when a single approval is waiting.
    const oneTotal = buildAttentionItems({
      inbox,
      heldCrews: [],
      reviewCount: 0,
      activeByKind: { waitpoint: 1 },
      decisionCount: 1,
    })
    expect(oneTotal[0].label).toBe("1 decision waiting")
    expect(oneTotal[0].href).toBe("/inbox?attention=approvals")

    // A windowed count uses the same navigation contract.
    const fallback = buildAttentionItems({ inbox, heldCrews: [], reviewCount: 0 })
    expect(fallback[0].href).toBe("/inbox?attention=approvals")
  })

  it("never calls an empty crew 100% healthy and gives concrete failures precedence", () => {
    const empty = deriveFleetHealth({ crews: [crew], agents: [], gapsByCrew: new Map(), servicesByCrew: new Map() })
    expect(empty[0]).toMatchObject({ status: "Empty", tone: "muted", agents: 0 })

    const errored = deriveFleetHealth({
      crews: [crew],
      agents: [agent("RUNNING"), agent("ERROR")],
      gapsByCrew: new Map([["crew-1", 3]]),
      servicesByCrew: new Map([["crew-1", { total: 2, running: 1, degraded: 1, checked: true }]]),
    })
    expect(errored[0]).toMatchObject({ status: "Agent error", tone: "danger", agents: 2, runningAgents: 1 })
  })

  it("computes success only over terminal verdicts and carries the denominator", () => {
    const insights: RunInsightsResponse = {
      window: "24h",
      totals: { total: 12, succeeded: 9, failed: 1, running: 2 },
      duration: { p50_ms: 1_000, p95_ms: 9_000 },
      by_trigger: [], by_model: [], by_crew: [], top_agents: [], truncated: false,
    }
    // No cost / budget fields: the tile they fed was removed, and carrying
    // them through a shape nothing renders is how a dead field starts looking
    // live to the next reader.
    expect(kpisFromInsights(insights)).toEqual({
      completed: 9,
      successPct: 90,
      successOk: 9,
      successTotal: 10,
      p95Ms: 9_000,
      p50Ms: 1_000,
    })
  })
})

// The dashboard's job is to be believed. A green reassurance rendered over a
// failed fetch is worse than a blank panel: the operator stops looking.
describe("the strip distinguishes 'nothing is wrong' from 'we could not find out'", () => {
  it("does not claim all-clear while the inbox is still loading", () => {
    const s = attentionState({ items: [], inboxLoading: true, inboxError: null })
    expect(s.kind).toBe("unknown")
  })

  it("does not claim all-clear when the inbox fetch failed", () => {
    // useInbox throws on non-ok with retry:false, so a 403 on an
    // RBAC-gated workspace lands here permanently, not for a beat.
    const s = attentionState({ items: [], inboxLoading: false, inboxError: "403" })
    expect(s.kind).toBe("unknown")
  })

  it("says all-clear only when the inbox actually answered and was empty", () => {
    const s = attentionState({ items: [], inboxLoading: false, inboxError: null })
    expect(s.kind).toBe("clear")
  })

  it("shows the items whenever there are any, even mid-load", () => {
    const item = { id: "approvals", label: "2 approvals waiting", count: "2", title: "Approvals waiting", detail: "", href: "/inbox", tone: "warn" as const }
    expect(attentionState({ items: [item], inboxLoading: true, inboxError: null }).kind).toBe("items")
    expect(attentionState({ items: [item], inboxLoading: false, inboxError: "boom" }).kind).toBe("items")
  })
})

describe("capacity holds are this workspace's, counted per crew", () => {
  const crews = [
    { id: "crew-1", name: "Docs", slug: "docs", color: "blue", icon: null },
    { id: "crew-2", name: "Ops", slug: "ops", color: "amber", icon: null },
  ] as CrewSummary[]

  it("ignores holds belonging to another workspace's crews", () => {
    // /api/v1/runtime/capacity is deliberately instance-scoped — the host is
    // a property of the instance. On a multi-workspace instance that means
    // the raw list carries other tenants' crews, and this surface is
    // workspace-scoped, so rendering their detail string would leak it.
    const held = [
      { crew_id: "crew-1", crew_slug: "docs", reason: "host_memory", detail: "ours", since: "", waited_ms: 0 },
      { crew_id: "other-ws-crew", crew_slug: "theirs", reason: "host_memory", detail: "SOMEONE ELSE", since: "", waited_ms: 0 },
    ]
    const mine = heldForWorkspace(held, crews)
    expect(mine.map((h) => h.crew_id)).toEqual(["crew-1"])
    expect(JSON.stringify(mine)).not.toContain("SOMEONE ELSE")
  })

  it("counts crews, not queued starts", () => {
    // admission.Hold is appended per held START, so five queued starts on one
    // crew must not read as five crews.
    const held = Array.from({ length: 5 }, () => ({
      crew_id: "crew-1", crew_slug: "docs", reason: "concurrency", detail: "", since: "", waited_ms: 0,
    }))
    expect(heldForWorkspace(held, crews)).toHaveLength(1)
  })

  it("is empty when the capacity fetch failed, rather than guessing", () => {
    expect(heldForWorkspace(null, crews)).toHaveLength(0)
  })
})

// Nothing in the strip may be silently dropped — #2187.
describe("the tiles do not lose items past the fourth", () => {
  const item = (id: string) => ({
    id, label: id, count: "1", title: id, detail: "", href: "/x", tone: "warn" as const,
  })

  it("reports the overflow when there are more than it can show", () => {
    const o = attentionOverflow([item("a"), item("b"), item("c"), item("d"), item("e")])
    expect(o.map((i) => i.id)).toEqual(["e"])
  })

  it("reports none when everything fits", () => {
    expect(attentionOverflow([item("a"), item("b"), item("c"), item("d")])).toHaveLength(0)
  })

  it("keeps the dropped items addressable, not just counted", () => {
    // The badge already showed items.length while three rendered, so the
    // count was never the problem — reachability was. A credential gap is
    // fourth and "Open Inbox" does not cover it.
    const o = attentionOverflow([item("a"), item("b"), item("c"), item("d"), item("credentials")])
    expect(o[0]).toMatchObject({ id: "credentials", href: "/x" })
  })
})

// The strip's own fix had the defect it was fixing, one layer up.
describe("a partial answer is not presented as a complete one", () => {
  const item = (id: string) => ({
    id, label: id, count: "1", title: id, detail: "", href: "/x", tone: "warn" as const,
  })

  it("marks the list incomplete when items exist but the inbox failed", () => {
    // capacity and credentials come from their own endpoints, so items can be
    // non-empty while the inbox — which carries approvals and failures — was
    // never read. Rendering a confident count over that hides the half that
    // is missing.
    const s = attentionState({ items: [item("capacity")], inboxLoading: false, inboxError: "403" })
    expect(s.kind).toBe("items")
    expect(s.inboxKnown).toBe(false)
  })

  it("marks it incomplete while the inbox is still loading, too", () => {
    const s = attentionState({ items: [item("capacity")], inboxLoading: true, inboxError: null })
    expect(s.inboxKnown).toBe(false)
  })

  it("is complete when the inbox answered", () => {
    const s = attentionState({ items: [item("approvals")], inboxLoading: false, inboxError: null })
    expect(s.kind).toBe("items")
    expect(s.inboxKnown).toBe(true)
  })

  it("reports the inbox as known on a genuine all-clear", () => {
    expect(attentionState({ items: [], inboxLoading: false, inboxError: null }).inboxKnown).toBe(true)
  })
})

describe("crews that need a rebuild", () => {
  const held = [{ crew_id: "crew-1", reason: "host_memory", since: "2026-01-01", waited_ms: 5000 }]
  const rebuild = [
    { id: "c2", slug: "web", name: "Web" },
    { id: "c3", slug: "data", name: "Data" },
  ]

  it.each([
    { name: "none", crews: [], ids: [] as string[] },
    { name: "one", crews: rebuild.slice(0, 1), ids: ["rebuild"], label: "1 crew needs a rebuild", detail: "Web" },
    { name: "several", crews: rebuild, ids: ["rebuild"], label: "2 crews need a rebuild", detail: "Web" },
  ])("$name", ({ crews, ids, label, detail }) => {
    const items = buildAttentionItems({ inbox: [], heldCrews: [], rebuildCrews: crews })
    expect(items.map((i) => i.id)).toEqual(ids)
    if (!label) return
    expect(items[0]).toMatchObject({ label, detail, href: "/crews?status=needs", tone: "warn", count: String(crews.length) })
  })

  it("comes after capacity and before schedule alerts", () => {
    const inbox = [{ id: "s1", kind: "schedule_missed", state: "unread" }] as InboxItem[]
    const items = buildAttentionItems({ inbox, heldCrews: held, rebuildCrews: rebuild })
    expect(items.map((i) => i.id)).toEqual(["capacity", "rebuild", "schedules"])
  })

  it("is enough on its own for the strip not to say nothing needs you", () => {
    const items = buildAttentionItems({ inbox: [], heldCrews: [], rebuildCrews: rebuild })
    expect(attentionState({ items, inboxLoading: false, inboxError: null }).kind).toBe("items")
  })
})

describe("keys that are about to expire", () => {
  const NOW = Date.parse("2026-10-19T10:00:00Z")
  const day = (n: number) => new Date(NOW + n * 86_400_000).toISOString()
  const cred = (id: string, name: string, expires: string | null, status = "ACTIVE") => ({ id, name, status, token_expires_at: expires })

  it("lists active keys that expire within 7 days, soonest first, and names the days", () => {
    const keys = expiringKeys(
      [
        cred("a", "OpenAI production", day(3)),
        cred("b", "Later", day(20)),
        cred("c", "Never", null),
        cred("d", "Already expired", day(-1)),
        cred("e", "Soonest", day(1.2)),
        cred("f", "Revoked", day(2), "REVOKED"),
        cred("g", "Junk date", "not a date"),
      ],
      NOW,
    )
    expect(keys.map((k) => [k.name, k.days])).toEqual([["Soonest", 1], ["OpenAI production", 3]])
  })

  it("is a tile after the rebuild tile with the first key and its days", () => {
    const keys = [{ id: "a", name: "OpenAI production", days: 3 }, { id: "b", name: "GitHub app", days: 5 }]
    const items = buildAttentionItems({
      inbox: [{ id: "s1", kind: "schedule_missed", state: "unread" }] as InboxItem[],
      heldCrews: [],
      rebuildCrews: [{ id: "c", name: "Web" }],
      expiringKeys: keys,
    })
    expect(items.map((i) => i.id)).toEqual(["rebuild", "keys", "schedules"])
    expect(items[1]).toMatchObject({ label: "2 keys expiring", detail: "OpenAI production · 3 days", href: "/credentials?view=expiring", tone: "warn", count: "2" })
    expect(buildAttentionItems({ inbox: [], heldCrews: [], expiringKeys: [keys[0]] })[0]).toMatchObject({ label: "1 key expiring" })
  })

  it("says today and tomorrow in words", () => {
    const one = (days: number) => buildAttentionItems({ inbox: [], heldCrews: [], expiringKeys: [{ id: "a", name: "K", days }] })[0].detail
    expect([one(0), one(1), one(2)]).toEqual(["K · today", "K · tomorrow", "K · 2 days"])
  })
})
