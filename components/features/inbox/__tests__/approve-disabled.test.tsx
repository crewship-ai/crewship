import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"

import type { InboxItem } from "@/hooks/use-inbox"
import type { Escalation } from "@/lib/types/escalation"

// The server decides who may approve a credential request. The page only shows
// that answer: what came with the request ("nobody can"), or the refusal this
// person got. Rejecting always stays possible.

const apiFetch = vi.fn()
vi.mock("@/lib/api-fetch", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/lib/api-fetch")>()),
  apiFetch: (...a: unknown[]) => apiFetch(...a),
}))
const toastError = vi.fn()
vi.mock("@/lib/toast", () => ({ toast: { error: (...a: unknown[]) => toastError(...a), success: vi.fn(), info: vi.fn(), warning: vi.fn() } }))
vi.mock("../waitpoint-run-detail", () => ({ WaitpointRunDetail: () => null }))

import { InboxDetail } from "../inbox-detail"
import { EscalationResponseCard } from "@/components/features/escalations/escalation-response-card"

const answer = (status: number, body: unknown) =>
  new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } })

const PROPOSED = { escalation_type: "CREDENTIAL", has_pending_credential: true }
const ASKED = { escalation_type: "CREDENTIAL", needs_credential_value: true }
const KEEPER = { request_type: "access", request_id: "kr-1" }

const ITEM: InboxItem = {
  id: "in-1", workspace_id: "ws-test", kind: "escalation", source_id: "esc-1",
  title: "Credential approval: Deploy Key", sender_type: "agent", sender_name: "casey",
  state: "unread", priority: "high", blocking: true,
  created_at: "2026-07-30T10:00:00Z", updated_at: "2026-07-30T10:00:00Z",
  payload: PROPOSED,
}

function detail(over: Partial<InboxItem>) {
  return (
    <InboxDetail item={{ ...ITEM, ...over }} role="OWNER" onResolve={() => {}} onArchive={() => {}} onMarkUnread={() => {}} onRefresh={() => {}} />
  )
}

const ESCALATION: Escalation = {
  id: "esc-1", type: "CREDENTIAL", from_name: "Casey", from_slug: "casey", reason: "need a deploy key",
  context: null, metadata: null, peer_conversation_id: null, status: "PENDING", resolution: null, action: null,
  redirect_to: null, resolved_by: null, resolved_at: null, created_at: "2026-07-30T10:00:00Z",
  credential_id: "cred1", credential_status: "PENDING_APPROVAL",
  second_approver_required: true, second_approver_by_workspace: true, second_approver_by_tier: false,
  second_approver_owner_unknown: false, second_approver_requester_unknown: false, security_level_label: null,
}

const card = (over: Partial<Escalation>) => (
  <EscalationResponseCard escalation={{ ...ESCALATION, ...over }} workspaceId="ws-test" crewId="crew-1" onResolved={() => {}} />
)

const button = (name: string) => screen.getByRole("button", { name })
const required = { second_approver_required: true, second_approver_by_workspace: true }
const SELF = "You started the run, so somebody else has to approve this."

beforeEach(() => { apiFetch.mockReset(); toastError.mockReset() })
afterEach(() => cleanup())

describe("a request nobody can approve", () => {
  it.each([
    ["a proposed credential", PROPOSED, "Approve", "Reject"],
    ["a credential to supply", ASKED, "Supply credential", "Reject"],
    ["a Keeper request", KEEPER, "Approve", "Deny"],
  ])("offers only the refusal in the inbox: %s", async (_name, payload, approve, reject) => {
    apiFetch.mockImplementation(async () => answer(200, {}))
    render(detail({ ...required, second_approver_requester_unknown: true, payload }))
    expect(button(approve)).toBeDisabled()
    expect(button(approve)).toHaveAccessibleDescription(/Nobody can approve this.*not recorded who asked/)

    expect(button(reject)).toBeEnabled()
    fireEvent.click(button(reject))
    await waitFor(() => expect(apiFetch.mock.calls.some(([url]) => String(url).includes("/resolve"))).toBe(true))
  })

  it("does the same when nobody answered for the agent", () => {
    render(detail({ ...required, second_approver_owner_unknown: true }))
    expect(button("Approve")).toBeDisabled()
    expect(button("Approve")).toHaveAccessibleDescription(/Nobody answered for/)
  })

  it.each([
    ["Approve", { credential_status: "PENDING_APPROVAL" }],
    ["Supply", { credential_status: "REQUESTED" }],
  ])("offers only the refusal in the crew's panel: %s", (approve, over) => {
    render(card({ ...over, second_approver_requester_unknown: true } as Partial<Escalation>))
    const value = screen.queryByLabelText("Credential value")
    if (value) expect(value).toBeDisabled()
    expect(button(approve)).toBeDisabled()
    expect(button(approve)).toHaveAccessibleDescription(/Nobody can approve this/)
    expect(button("Reject")).toBeEnabled()
  })
})

describe("a request this person cannot approve", () => {
  it.each([
    ["a proposed credential", PROPOSED, "Reject", { error: SELF, code: "self_approval" }],
    ["a Keeper request", KEEPER, "Deny", { detail: SELF, status: 403, code: "self_approval" }],
  ])("is open until the server refuses, then says why: %s", async (_name, payload, reject, body) => {
    apiFetch.mockImplementation(async () => answer(403, body))
    const view = render(detail({ ...required, payload }))
    // The page does not guess who is excluded.
    expect(button("Approve")).toBeEnabled()
    fireEvent.click(button("Approve"))
    await waitFor(() => expect(button("Approve")).toBeDisabled())
    expect(button("Approve")).toHaveAccessibleDescription(SELF)
    expect(screen.getByText(SELF)).toBeVisible()
    expect(button(reject)).toBeEnabled()

    // The refusal belongs to that request only.
    view.rerender(detail({ ...required, payload, id: "in-2", source_id: "esc-2" }))
    expect(button("Approve")).toBeEnabled()
  })

  it("does the same in the crew's panel", async () => {
    apiFetch.mockImplementation(async () => answer(403, { error: SELF, code: "self_approval" }))
    render(card({}))
    expect(button("Approve")).toBeEnabled()
    fireEvent.click(button("Approve"))
    await waitFor(() => expect(button("Approve")).toHaveAccessibleDescription(SELF))
    expect(button("Approve")).toBeDisabled()
    expect(button("Reject")).toBeEnabled()
  })

  // A lost role is a 403 too, and says nothing about who may approve.
  it.each([
    ["another 403", PROPOSED, 403, { error: "Forbidden" }, "Forbidden"],
    ["a server error", PROPOSED, 500, { error: "Internal error" }, "Internal error"],
    ["another 403 to a Keeper request", KEEPER, 403, { detail: "Forbidden", status: 403 }, "Forbidden"],
    ["a server error to a Keeper request", KEEPER, 500, { detail: "Internal error", status: 500 }, "Internal error"],
  ])("stays open after %s and shows the error", async (_name, payload, status, body, message) => {
    apiFetch.mockImplementation(async () => answer(status, body))
    render(detail({ ...required, payload }))
    fireEvent.click(button("Approve"))
    await waitFor(() => expect(toastError).toHaveBeenCalledWith(message))
    await waitFor(() => expect(button("Approve")).toBeEnabled())
    expect(button("Approve")).not.toHaveAttribute("aria-describedby")
  })
})

it("leaves Approve open where one person may approve", () => {
  render(detail({}))
  expect(button("Approve")).toBeEnabled()
})
