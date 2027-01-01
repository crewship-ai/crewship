vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "member" } } }) }))
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest"
import { render, screen, fireEvent, cleanup, waitFor } from "@testing-library/react"

import type { InboxItem } from "@/hooks/use-inbox"

// KindActions is the part of the inbox that talks to the server, and its
// branches were learned from failures: an empty approve body that silently
// denied, a self-patch that 409s because the source cascades the row, a retry
// that posts to a slug the payload never carried. These tests pin the branches
// the surface-level suite does not reach — the rarer sources, and every path
// where the network says no.

const apiFetch = vi.fn()
const waitpointDecide = vi.fn()
const escalationResolve = vi.fn()
const toastWarning = vi.fn()
const toastError = vi.fn()
const toastSuccess = vi.fn()

vi.mock("@/lib/api-fetch", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/lib/api-fetch")>()),
  apiFetch: (...a: unknown[]) => apiFetch(...a),
}))
// Partial: kind-actions also imports isAlreadyDecidedError from here, and the
// tests want the REAL predicate — it is the thing under test when a 409 has to
// read as somebody else finishing rather than as a failure.
vi.mock("@/lib/api/waitpoints", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/lib/api/waitpoints")>()),
  waitpointDecide: (...a: unknown[]) => waitpointDecide(...a),
}))
vi.mock("@/lib/api/escalations", () => ({
  escalationResolve: (...a: unknown[]) => escalationResolve(...a),
}))
vi.mock("sonner", () => ({
  toast: {
    error: (...a: unknown[]) => toastError(...a),
    success: (...a: unknown[]) => toastSuccess(...a),
    warning: (...a: unknown[]) => toastWarning(...a),
    info: vi.fn(),
  },
}))

import { KindActions } from "../kind-actions"

function item(over: Partial<InboxItem> & Pick<InboxItem, "kind">): InboxItem {
  return {
    id: "i",
    workspace_id: "ws",
    source_id: "src",
    title: "t",
    state: "unread",
    priority: "medium",
    blocking: false,
    created_at: new Date().toISOString(),
    updated_at: new Date().toISOString(),
    ...over,
  } as InboxItem
}

const onResolve = vi.fn()
const onRefresh = vi.fn()

function mount(i: InboxItem, disabled = false) {
  return render(
    <KindActions item={i} onResolve={onResolve} onRefresh={onRefresh} disabled={disabled} />,
  )
}

beforeEach(() => {
  vi.clearAllMocks()
  apiFetch.mockResolvedValue({ ok: true, json: async () => ({}) })
  waitpointDecide.mockResolvedValue({ ok: true })
  escalationResolve.mockResolvedValue({ ok: true })
})
afterEach(cleanup)

describe("hire waitpoints ride a different endpoint", () => {
  const hire = item({ kind: "waitpoint", source_id: "agt-1", payload: { kind: "hire" } })

  it("approves through /agents/{id}/approve-hire, not the pipeline waitpoint route", async () => {
    mount(hire)
    fireEvent.click(screen.getByRole("button", { name: /Approve hire/ }))

    await waitFor(() =>
      expect(apiFetch).toHaveBeenCalledWith("/api/v1/agents/agt-1/approve-hire", expect.anything()),
    )
    expect(waitpointDecide).not.toHaveBeenCalled()
  })

  it("says where denial happens rather than hiding a missing button", () => {
    mount(hire)
    expect(screen.getByText(/fire the agent from its crew page/i)).toBeInTheDocument()
  })

  it("surfaces a network failure instead of looking like success", async () => {
    apiFetch.mockRejectedValueOnce(new Error("offline"))
    mount(hire)
    fireEvent.click(screen.getByRole("button", { name: /Approve hire/ }))

    await waitFor(() => expect(toastError).toHaveBeenCalledWith(expect.stringMatching(/offline/), { duration: Infinity }))
    expect(onRefresh).not.toHaveBeenCalled()
  })

  it("surfaces a server refusal", async () => {
    apiFetch.mockResolvedValueOnce({
      ok: false,
      status: 403,
      json: async () => ({ error: "nope" }),
    })
    mount(hire)
    fireEvent.click(screen.getByRole("button", { name: /Approve hire/ }))

    await waitFor(() => expect(toastError).toHaveBeenCalledWith("nope", { duration: Infinity }))
  })
})

describe("credential escalations", () => {
  it("offers one-click approve when the agent already proposed a value", async () => {
    mount(
      item({
        kind: "escalation",
        source_id: "esc-1",
        payload: { escalation_type: "CREDENTIAL", has_pending_credential: true },
      }),
    )
    fireEvent.click(screen.getByRole("button", { name: /Approve/ }))

    await waitFor(() =>
      expect(escalationResolve).toHaveBeenCalledWith("esc-1", "approve", expect.any(String), "ws"),
    )
  })

  it("is reject-only when a human still has to supply the secret", () => {
    mount(
      item({ kind: "escalation", source_id: "esc-1", payload: { escalation_type: "CREDENTIAL" } }),
    )

    expect(screen.queryByRole("button", { name: /Approve/ })).not.toBeInTheDocument()
    expect(screen.getByRole("button", { name: /Reject/ })).toBeInTheDocument()
    expect(screen.getByText(/crew’s escalations panel/i)).toBeInTheDocument()
  })

  it("passes on the server's note that a rejected credential stays active", async () => {
    escalationResolve.mockResolvedValueOnce({ ok: true, note: "It was not removed." })
    mount(item({ kind: "escalation", source_id: "esc-1", payload: { escalation_type: "CREDENTIAL" } }))
    fireEvent.click(screen.getByRole("button", { name: /Reject/ }))
    await waitFor(() => expect(toastWarning).toHaveBeenCalledWith("It was not removed."))
  })

  it("points at the source when the row has no escalations record behind it", async () => {
    escalationResolve.mockResolvedValueOnce({ ok: false, status: 404, error: "not found" })
    mount(item({ kind: "escalation", source_id: "esc-1", payload: { escalation_type: "GENERAL" } }))
    fireEvent.click(screen.getByRole("button", { name: /Approve/ }))

    // A raw "404" tells the reader nothing about what to do next.
    await waitFor(() =>
      expect(toastError).toHaveBeenCalledWith(
        expect.stringMatching(/Resolve this from its source/), { duration: Infinity },
      ),
    )
  })
})

describe("escalations with no inline decision", () => {
  it("explains itself rather than offering a button that 409s", () => {
    // No escalation_type and no payload kind: keeper and persona rows.
    mount(item({ kind: "escalation", payload: { request_type: "access" } }))

    expect(screen.queryByRole("button")).not.toBeInTheDocument()
    expect(screen.getByText(/No decision to make here/i)).toBeInTheDocument()
  })
})

// A routine proposal used to land in that branch, and the inbox told the
// reviewer there was nothing to decide — while the routine sat at
// `proposed`, unable to run, with /approve and /reject waiting on the
// server. The queue said "your move" and the item said "not here", so
// the maker-checker loop dead-ended in the one surface built for it.

describe("routine proposals", () => {
  it("approves through the routine approve endpoint", async () => {
    apiFetch.mockResolvedValueOnce({ ok: true, json: async () => ({}) })
    mount(item({ kind: "escalation", payload: { kind: "routine_proposal", slug: "nightly" } }))
    fireEvent.click(screen.getByRole("button", { name: /Approve/ }))

    await waitFor(() => {
      expect(apiFetch.mock.calls[0][0]).toContain("/pipelines/nightly/approve")
      expect(apiFetch.mock.calls[0][1]).toMatchObject({ method: "POST" })
    })
  })

  const approveCall = () => apiFetch.mock.calls.find(([u]) => String(u).endsWith("/pipelines/nightly/approve"))

  it("approves the version the proposal was raised for", async () => {
    mount(item({ kind: "escalation", payload: { kind: "routine_proposal", slug: "nightly", definition_hash: "h-reviewed" } }))
    await waitFor(() => expect(screen.getByRole("button", { name: /Approve/ })).toBeEnabled())
    fireEvent.click(screen.getByRole("button", { name: /Approve/ }))

    await waitFor(() => {
      expect(approveCall()).toBeDefined()
      expect(JSON.parse(approveCall()![1].body)).toEqual({ expected_definition_hash: "h-reviewed" })
    })
  })

  // Security review 5, #4: the card lists what Approve approves — each http
  // credential step's destination and the credential it would send — and
  // sends those credential ids, so the server binds exactly what was shown.
  it("lists the credential destinations and approves the credentials shown", async () => {
    const dest = {
      step_id: "call", url: "https://api.partner.com/v1", origin: "https://api.partner.com:443",
      credential_type: "api_key", credential_id: "cred-vendor", credential_name: "vendor-key",
    }
    apiFetch.mockImplementation(async (u: string) =>
      String(u).endsWith("/pipelines/nightly")
        ? { ok: true, json: async () => ({ definition_hash: "h-reviewed", credential_destinations: [dest] }) }
        : String(u).endsWith("/approve") && apiFetch.mock.calls.filter(([x]) => String(x).endsWith("/approve")).length === 1
          ? { ok: false, status: 409, json: async () => ({ error: "credentials changed", definition_hash: "h-reviewed",
              credential_destinations: [{ ...dest, credential_id: "cred-newer", credential_name: "newer-key" }] }) }
          : { ok: true, json: async () => ({}) },
    )
    mount(item({ kind: "escalation", payload: { kind: "routine_proposal", slug: "nightly", definition_hash: "h-reviewed" } }))
    expect(await screen.findByTestId("routine-credential-destinations")).toHaveTextContent("vendor-key (api_key) → https://api.partner.com:443")
    fireEvent.click(screen.getByRole("button", { name: /Approve/ }))
    await waitFor(() => expect(screen.getByTestId("routine-credential-destinations")).toHaveTextContent("newer-key (api_key)"))
    const approvals = () => apiFetch.mock.calls.filter(([u]) => String(u).endsWith("/approve"))
    expect(JSON.parse(approvals()[0][1].body)).toEqual({ expected_definition_hash: "h-reviewed", expected_credential_ids: ["cred-vendor"] })
    expect(onRefresh).not.toHaveBeenCalled()

    fireEvent.click(screen.getByRole("button", { name: /Approve/ }))
    await waitFor(() => expect(approvals()).toHaveLength(2))
    expect(JSON.parse(approvals()[1][1].body)).toEqual({ expected_definition_hash: "h-reviewed", expected_credential_ids: ["cred-newer"] })
  })

  it("says the routine changed when the reviewed version is stale", async () => {
    apiFetch.mockImplementation(async (u: string) =>
      String(u).endsWith("/approve")
        ? { ok: false, status: 409, json: async () => ({ error: "routine changed since it was reviewed", status: "proposed", definition_hash: "h-new" }) }
        : { ok: true, json: async () => ({}) },
    )
    mount(item({ kind: "escalation", payload: { kind: "routine_proposal", slug: "nightly", definition_hash: "h-old" } }))
    await waitFor(() => expect(screen.getByRole("button", { name: /Approve/ })).toBeEnabled())
    fireEvent.click(screen.getByRole("button", { name: /Approve/ }))

    await waitFor(() =>
      expect(toastError).toHaveBeenCalledWith(expect.stringMatching(/changed since this request/i), { duration: Infinity }),
    )
  })

  it("rejects through the routine reject endpoint", async () => {
    apiFetch.mockResolvedValueOnce({ ok: true, json: async () => ({}) })
    mount(item({ kind: "escalation", payload: { kind: "routine_proposal", slug: "nightly" } }))
    fireEvent.click(screen.getByRole("button", { name: /Reject/ }))

    await waitFor(() => expect(apiFetch.mock.calls[0][0]).toContain("/pipelines/nightly/reject"))
  })

  it("says who already decided rather than reporting a bare 409", async () => {
    // Two managers open the same proposal. The second one's click is not
    // a failure — it is the queue having moved on.
    apiFetch.mockResolvedValueOnce({
      ok: false,
      status: 409,
      json: async () => ({ error: "routine is not awaiting approval", status: "active" }),
    })
    mount(item({ kind: "escalation", payload: { kind: "routine_proposal", slug: "nightly" } }))
    fireEvent.click(screen.getByRole("button", { name: /Approve/ }))

    await waitFor(() =>
      expect(toastError).toHaveBeenCalledWith(expect.stringMatching(/already decided/i), { duration: Infinity }),
    )
  })

  it("offers nothing when the payload carries no slug to act on", () => {
    // Without a slug there is no endpoint to call, and a button that
    // cannot work is worse than none.
    mount(item({ kind: "escalation", payload: { kind: "routine_proposal" } }))
    expect(screen.queryByRole("button", { name: /Approve/ })).not.toBeInTheDocument()
  })
})

describe("skill proposals", () => {
  it("rejects through the proposed-skills endpoint", async () => {
    mount(
      item({
        kind: "escalation",
        payload: { kind: "skill_proposal", crew_id: "c1", file_name: "f.md" },
      }),
    )
    fireEvent.click(screen.getByRole("button", { name: /Reject/ }))

    await waitFor(() => {
      expect(apiFetch.mock.calls[0][0]).toContain("/api/v1/skills/proposed/reject")
    })
  })

  it("reports a refusal from the server", async () => {
    apiFetch.mockResolvedValueOnce({
      ok: false,
      status: 500,
      json: async () => ({ error: "boom" }),
    })
    mount(
      item({
        kind: "escalation",
        payload: { kind: "skill_proposal", crew_id: "c1", file_name: "f.md" },
      }),
    )
    fireEvent.click(screen.getByRole("button", { name: /Approve/ }))

    await waitFor(() => expect(toastError).toHaveBeenCalledWith("boom", { duration: Infinity }))
  })
})

describe("waitpoints are source-managed", () => {
  it("refreshes rather than patching the inbox after a decision", async () => {
    mount(item({ kind: "waitpoint", source_id: "tok" }))
    fireEvent.click(screen.getByRole("button", { name: /Approve/ }))

    // CompleteApproval cascades the row server-side; a self-patch to resolved
    // is rejected with a 409 for exactly this kind.
    await waitFor(() => expect(onRefresh).toHaveBeenCalled())
    expect(onResolve).not.toHaveBeenCalled()
  })

  it("treats 'already decided' as somebody else finishing, not as a failure", async () => {
    waitpointDecide.mockResolvedValueOnce({
      ok: false,
      status: 409,
      error: "already decided or expired",
    })
    mount(item({ kind: "waitpoint", source_id: "tok" }))
    fireEvent.click(screen.getByRole("button", { name: /Deny/ }))

    // The gate was closed from /activity, or it timed out. Both are outcomes.
    // A red toast for one made the button look broken; the trace surface has
    // always shown this as a graceful resolution, and now both agree.
    await waitFor(() => expect(onRefresh).toHaveBeenCalled())
    expect(toastError).not.toHaveBeenCalled()
  })

  it("still reports a decision that genuinely failed", async () => {
    waitpointDecide.mockResolvedValueOnce({
      ok: false,
      status: 500,
      error: "waitpoint store unavailable",
    })
    mount(item({ kind: "waitpoint", source_id: "tok" }))
    fireEvent.click(screen.getByRole("button", { name: /Deny/ }))

    await waitFor(() => expect(toastError).toHaveBeenCalledWith("waitpoint store unavailable", { duration: Infinity }))
    expect(onRefresh).not.toHaveBeenCalled()
  })
})

describe("failed runs", () => {
  it("opens the failed run from the scheduler payload without guessing a slug", () => {
    mount(item({ kind: "failed_run", sender_name: "Nightly", payload: { schedule_id: "s1", pipeline_id: "p1", run_id: "r1" } }))
    expect(screen.getByRole("link", { name: "Open run" })).toHaveAttribute("href", "/activity?run=r1")
    expect(screen.queryByRole("button", { name: "Retry" })).toBeNull()
    expect(apiFetch).not.toHaveBeenCalled()
  })

  it("offers routines when the scheduler could not create a run", () => {
    mount(item({ kind: "failed_run", payload: { schedule_id: "s1", pipeline_id: "", run_id: "" } }))
    expect(screen.getByRole("link", { name: "Open routines" })).toHaveAttribute("href", "/routines")
    expect(screen.queryByRole("button", { name: "Retry" })).toBeNull()
  })

  it("cancels without touching the routine", async () => {
    mount(item({ kind: "failed_run", payload: { pipeline_slug: "nightly" } }))
    fireEvent.click(screen.getByRole("button", { name: /^Cancel$/ }))

    await waitFor(() => expect(onResolve).toHaveBeenCalledWith("cancelled"))
    expect(apiFetch).not.toHaveBeenCalled()
  })

  it("reports a retry the server rejected", async () => {
    apiFetch.mockResolvedValueOnce(Response.json(item({ kind: "failed_run", payload: { pipeline_slug: "nightly" } })))
    apiFetch.mockResolvedValueOnce({
      ok: false,
      status: 400,
      json: async () => ({ error: "bad inputs" }),
    })
    mount(item({ kind: "failed_run", payload: { pipeline_slug: "nightly" } }))
    fireEvent.click(screen.getByRole("button", { name: /Retry/ }))

    await waitFor(() => expect(toastError).toHaveBeenCalledWith("bad inputs", { duration: Infinity }))
  })
})

describe("messages", () => {
  it("links to the chat and to the issue when the payload carries them", () => {
    mount(
      item({ kind: "message", payload: { chat_url: "/chat/atlas", issue_identifier: "ENG-6" } }),
    )

    expect(screen.getByRole("link", { name: /Open chat/ })).toHaveAttribute("href", "/chat/atlas")
    expect(screen.getByRole("link", { name: /Open ENG-6/ })).toHaveAttribute(
      "href",
      "/issues/ENG-6",
    )
  })

  it("ignores a chat_url that is not an in-app path", () => {
    mount(item({ kind: "message", payload: { chat_url: "https://evil.example/x" } }))
    expect(screen.queryByRole("link", { name: /Open chat/ })).not.toBeInTheDocument()
  })
})

describe("schedule kinds", () => {
  it("dismisses a missed-occurrence notice", async () => {
    mount(item({ kind: "schedule_missed", payload: { schedule_id: "sch-1" } }))
    fireEvent.click(screen.getByRole("button", { name: /Dismiss/ }))

    await waitFor(() => expect(onResolve).toHaveBeenCalledWith("dismissed"))
  })
})

describe("memory consolidation", () => {
  it("falls back to Dismiss when it carries no proposal id", async () => {
    mount(item({ kind: "memory_consolidation", payload: {} }))
    fireEvent.click(screen.getByRole("button", { name: /Dismiss/ }))

    await waitFor(() => expect(onResolve).toHaveBeenCalledWith("dismissed"))
  })

  it("reports a consolidation the server refused", async () => {
    apiFetch.mockResolvedValueOnce({
      ok: false,
      status: 403,
      json: async () => ({ error: "owner only" }),
    })
    mount(item({ kind: "memory_consolidation", payload: { proposal_id: "p1" } }))
    fireEvent.click(screen.getByRole("button", { name: /Reject/ }))

    await waitFor(() => expect(toastError).toHaveBeenCalledWith("owner only", { duration: Infinity }))
  })
})

describe("schedules reach the endpoints the CLI already uses", () => {
  it("re-enables a tripped schedule with the same PATCH as `routine schedules enable`", async () => {
    mount(item({ kind: "schedule_circuit_breaker_tripped", payload: { schedule_id: "sch-1" } }))
    fireEvent.click(screen.getByRole("button", { name: /Re-enable schedule/ }))

    await waitFor(() =>
      expect(apiFetch).toHaveBeenCalledWith(
        "/api/v1/workspaces/ws/pipeline-schedules/sch-1",
        expect.objectContaining({ method: "PATCH" }),
      ),
    )
    expect(JSON.parse((apiFetch.mock.calls[0][1] as { body: string }).body)).toEqual({
      enabled: true,
    })
    await waitFor(() => expect(onResolve).toHaveBeenCalledWith("reenabled"))
  })

  it("reports a refused re-enable — it is OWNER/ADMIN only", async () => {
    apiFetch.mockResolvedValueOnce({
      ok: false,
      status: 403,
      json: async () => ({ error: "Forbidden" }),
    })
    mount(item({ kind: "schedule_circuit_breaker_tripped", payload: { schedule_id: "sch-1" } }))
    fireEvent.click(screen.getByRole("button", { name: /Re-enable schedule/ }))

    await waitFor(() => expect(toastError).toHaveBeenCalledWith("Forbidden", { duration: Infinity }))
    expect(onResolve).not.toHaveBeenCalled()
  })

  it("fires a missed schedule out of cycle", async () => {
    mount(item({ kind: "schedule_missed", payload: { schedule_id: "sch-2" } }))
    fireEvent.click(screen.getByRole("button", { name: /Run now/ }))

    await waitFor(() =>
      expect(apiFetch).toHaveBeenCalledWith(
        "/api/v1/workspaces/ws/pipeline-schedules/sch-2/run",
        expect.objectContaining({ method: "POST" }),
      ),
    )
    await waitFor(() => expect(onResolve).toHaveBeenCalledWith("ran"))
  })

  it("offers only Dismiss when the payload carries no schedule id", () => {
    mount(item({ kind: "schedule_circuit_breaker_tripped", payload: {} }))
    expect(screen.queryByRole("button", { name: /Re-enable/ })).not.toBeInTheDocument()
    expect(screen.getByRole("button", { name: /Dismiss/ })).toBeInTheDocument()
  })
})

describe("resolved items", () => {
  it("disables every action once the row is closed", () => {
    mount(item({ kind: "message" }), true)
    expect(screen.getByRole("button", { name: /Dismiss/ })).toBeDisabled()
  })
})

// The credential escalation is the one decision the tier system defers to a
// person, so the button that carries it gets the closest reading: what it
// posts, what it does when the server refuses, and what it does when the
// request never arrives at all.
describe("keeper credential escalations", () => {
  const keeperItem = () =>
    item({
      kind: "escalation",
      payload: { request_type: "access", request_id: "kr_1" },
    })

  it("posts the verdict to the keeper resolve route", async () => {
    mount(keeperItem())
    expect(screen.queryByText(/The command is not shown/)).toBeNull()
    fireEvent.click(screen.getByRole("button", { name: /Approve/ }))

    await waitFor(() => {
      expect(apiFetch.mock.calls[0][0]).toContain("/api/v1/admin/keeper/requests/kr_1/resolve")
      expect(JSON.parse(apiFetch.mock.calls[0][1].body).decision).toBe("ALLOW")
    })
    await waitFor(() => expect(onRefresh).toHaveBeenCalled())
  })

  it.each([[/Approve/, "ALLOW", "Command approved"], [/Deny/, "DENY", "Command denied"]])(
    "decides a request to run a command (%s)",
    async (name, decision, said) => {
      mount(item({ kind: "escalation", payload: { request_type: "execute", request_id: "kr_2" } }))
      // Nobody may approve a command without being told that it is not shown.
      const hidden = /^The command is not shown here, because it may quote a private chat\. Ask the person/
      expect(screen.getByText(hidden)).toBeVisible()
      expect(screen.getByRole("button", { name: /Approve/ })).toHaveAccessibleDescription(hidden)
      fireEvent.click(screen.getByRole("button", { name }))

      await waitFor(() => expect(onRefresh).toHaveBeenCalled())
      expect(apiFetch.mock.calls[0][0]).toContain("/api/v1/admin/keeper/requests/kr_2/resolve")
      expect(JSON.parse(apiFetch.mock.calls[0][1].body).decision).toBe(decision)
      expect(toastSuccess).toHaveBeenCalledWith(said)
    },
  )

  it("sends DENY, not a bare rejection, when the operator refuses", async () => {
    mount(keeperItem())
    fireEvent.click(screen.getByRole("button", { name: /Deny/ }))

    await waitFor(() => expect(JSON.parse(apiFetch.mock.calls[0][1].body).decision).toBe("DENY"))
  })

  // A 403 here is normally the four-eyes rule, not a permissions mistake, and
  // the server says which. Replacing that with a generic refusal would send the
  // operator hunting for a role problem that does not exist.
  it("shows the server's own reason when it refuses", async () => {
    apiFetch.mockResolvedValueOnce({
      ok: false,
      status: 403,
      json: async () => ({
        detail:
          "critical credential tier requires a second approver: this escalation was raised by an agent you own",
      }),
    })
    mount(keeperItem())
    fireEvent.click(screen.getByRole("button", { name: /Approve/ }))

    await waitFor(() =>
      expect(toastError).toHaveBeenCalledWith(expect.stringContaining("second approver"), { duration: Infinity }),
    )
    expect(onRefresh).not.toHaveBeenCalled()
  })

  // apiFetch rejects on a transport failure rather than resolving non-ok, and
  // the click handler discards the promise. Uncaught, the operator gets nothing
  // at all — and cannot tell a refused approval from an unsent one.
  it("reports a network failure instead of silently doing nothing", async () => {
    apiFetch.mockRejectedValueOnce(new Error("Failed to fetch"))
    mount(keeperItem())
    fireEvent.click(screen.getByRole("button", { name: /Approve/ }))

    await waitFor(() =>
      expect(toastError).toHaveBeenCalledWith(expect.stringContaining("Failed to fetch"), { duration: Infinity }),
    )
    expect(toastSuccess).not.toHaveBeenCalled()
    expect(onRefresh).not.toHaveBeenCalled()
  })
})

it("answers a rich waitpoint through the shared decision route", async () => {
  mount(
    item({
      kind: "waitpoint",
      payload: {
        decision_form: {
          fields: [{ name: "count", type: "integer", required: true, default: 0 }],
          actions: [
            { id: "ship", label: "Ship", approved: true },
            { id: "stop", label: "Stop", approved: false },
          ],
        },
      },
    }),
  )
  expect(screen.queryByRole("button", { name: "Approve" })).not.toBeInTheDocument()
  fireEvent.click(screen.getByRole("button", { name: "Ship" }))
  await waitFor(() =>
    expect(waitpointDecide).toHaveBeenCalledWith("ws", "src", true, {
      action_id: "ship",
      data: { count: 0 },
    }),
  )
  expect(onResolve).not.toHaveBeenCalled()
  await waitFor(() => expect(onRefresh).toHaveBeenCalledWith("approved"))
})

describe("backup incidents reach instance admins as message cards", () => {
  const incident = item({
    kind: "message",
    source_id: "backup_incident:bin_1:boss",
    title: "Backup needs attention",
    payload: {
      subkind: "backup_incident", incident_id: "bin_1", plan_id: "bp_1", run_id: "br_1",
      view_url: "/admin?run=br_1&section=history&tab=backups",
    },
  })

  it("links View failure to the run in Backup history", () => {
    mount(incident)
    expect(screen.getByRole("link", { name: /View failure/ })).toHaveAttribute("href", "/admin?run=br_1&section=history&tab=backups")
  })

  it("retries the plan through the run endpoint and leaves the card for the server to clear", async () => {
    mount(incident)
    fireEvent.click(screen.getByRole("button", { name: /Retry/ }))
    await waitFor(() => expect(apiFetch).toHaveBeenCalledWith("/api/v1/admin/instance/backups/run", expect.objectContaining({
      method: "POST", body: JSON.stringify({ plan_id: "bp_1" }),
    })))
    await waitFor(() => expect(toastSuccess).toHaveBeenCalled())
    expect(onResolve).not.toHaveBeenCalled()
  })

  it("says why a retry was refused", async () => {
    apiFetch.mockResolvedValue({ ok: false, status: 403, json: async () => ({ error: "Only an instance administrator can do this" }) })
    mount(incident)
    fireEvent.click(screen.getByRole("button", { name: /Retry/ }))
    await waitFor(() => expect(toastError).toHaveBeenCalledWith("Only an instance administrator can do this", { duration: Infinity }))
  })

  it("follows no link that is not an in-app admin page", () => {
    mount(item({ ...incident, payload: { ...incident.payload, view_url: "https://evil.example/admin?x" } }))
    expect(screen.queryByRole("link", { name: /View failure/ })).toBeNull()
    expect(screen.getByRole("button", { name: /Retry/ })).toBeInTheDocument()
  })
})


describe("work run failure notice", () => {
  it("can be dismissed without offering to replay a routine", async () => {
    mount(item({ kind: "failed_run", payload: { subkind: "work_run_failure" } }))
    expect(screen.queryByRole("button", { name: /^retry$/i })).toBeNull()
    fireEvent.click(screen.getByRole("button", { name: /^dismiss$/i }))
    await waitFor(() => expect(onResolve).toHaveBeenCalledWith("dismissed"))
  })
})

describe("an approval while the queue is paused", () => {
  const PAUSED = "Approved. Waiting for an administrator to resume the queue."
  const form = { decision_form: { fields: [], actions: [{ id: "ship", label: "Ship", approved: true }, { id: "stop", label: "Stop", approved: false }] } }
  it.each([
    ["Approve", undefined, true, 1], ["Approve", undefined, false, 0], ["Approve", undefined, undefined, 0], ["Deny", undefined, true, 0],
    ["Ship", form, true, 1], ["Ship", form, undefined, 0], ["Stop", form, true, 0],
  ] as const)("%s with a form %o, paused %s: says it %i times", async (name, payload, queuePaused, times) => {
    waitpointDecide.mockResolvedValueOnce({ ok: true, queuePaused })
    mount(item({ kind: "waitpoint", payload }))
    fireEvent.click(screen.getByRole("button", { name }))
    await waitFor(() => expect(onRefresh).toHaveBeenCalled())
    expect(toastSuccess.mock.calls.filter(([text]) => text === PAUSED)).toHaveLength(times)
  })
})
