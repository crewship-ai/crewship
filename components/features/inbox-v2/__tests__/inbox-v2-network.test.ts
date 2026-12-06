import { describe, expect, it } from "vitest"

import type { NetworkRequest } from "@/components/features/crews/network-access-requests"
import {
  entryAgentRef, entryAttention, entryCrewId, entryKindPill, entryType, entryVerb, networkEntry, selectEntry,
} from "../inbox-v2-derive"

const base: NetworkRequest = {
  id: "r1",
  crew_id: "c1",
  crew_name: "Research",
  host: "api.stripe.com",
  port: 443,
  state: "pending_approval",
  can_approve: true,
  recipients: [],
  agent_name: "Scout",
  agent_slug: "scout",
  attempts: 3,
  created_at: "2026-12-06T10:00:00Z",
  last_requested_at: "2026-12-06T10:12:00Z",
}

describe("a site request in the Inbox", () => {
  it("is a decision for an approver while it waits", () => {
    const entry = networkEntry(base)
    expect(entry).toMatchObject({
      key: "network:r1",
      source: "network",
      title: "Research wants to reach api.stripe.com",
      actionable: true,
      historical: false,
      unread: true,
    })
    expect(entry.summary).toContain("3 attempts")
    expect(entryAttention(entry)).toBe("decision")
    expect(entryType(entry)).toBe("network")
    expect(entryVerb(entry)).toBe("Allow")
    expect(entryKindPill(entry)).toEqual({ label: "Site access", tone: "warn" })
    expect(entryCrewId(entry)).toBe("c1")
    expect(entryAgentRef(entry)).toMatchObject({ slug: "scout" })
  })

  it("becomes an update once approved, and a record once live", () => {
    const waiting = networkEntry({ ...base, state: "pending_idle", can_approve: false, approved_at: "2026-12-06T10:20:00Z" })
    expect(waiting).toMatchObject({ actionable: false, historical: false })
    expect(entryAttention(waiting)).toBeNull()
    const live = networkEntry({ ...base, state: "active", can_approve: false, approved_at: "2026-12-06T10:20:00Z" })
    expect(live).toMatchObject({ actionable: false, historical: true, outcome: "approved", createdAt: "2026-12-06T10:20:00Z" })
  })

  it("opens from an ?item= link that only knows the request id", () => {
    expect(selectEntry([networkEntry(base)], "request:r1")?.key).toBe("network:r1")
  })
})
