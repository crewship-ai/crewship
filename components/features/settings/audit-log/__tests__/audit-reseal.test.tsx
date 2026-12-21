import { describe, it, expect, vi, beforeEach, afterEach } from "vitest"
import { render, screen, fireEvent, cleanup, within, waitFor } from "@testing-library/react"

import { AuditResealBanner, AuditResealNotice, resetAuditResealStatusCache, type ResealStatus } from "../audit-reseal"

// #5985: after an upgrade a workspace's audit chain can need a new segment
// before agent runs and audited writes work again. Any member sees why; an
// OWNER starts it from the notice, attesting to the exact tail the head
// endpoint returned. The instance chain goes first when both need it.

const apiFetch = vi.fn()
vi.mock("@/lib/api-fetch", () => ({ apiFetch: (...a: unknown[]) => apiFetch(...a) }))
const nav = vi.hoisted(() => ({ pathname: "/" }))
vi.mock("next/navigation", () => ({ usePathname: () => nav.pathname }))
const ws = vi.hoisted(() => ({ role: "OWNER" as string | null }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "ws-1", role: ws.role, loading: false }) }))

const json = (status: number, body: unknown) => ({ ok: status >= 200 && status < 300, status, json: async () => body })

const healthy: ResealStatus = { workspace_id: "ws-1", workspace_name: "Acme", workspace: { needs_reseal: false, can_reseal: true } }
const wsNeeds = (can: boolean): ResealStatus => ({
  workspace_id: "ws-1",
  workspace_name: "Acme",
  workspace: { needs_reseal: true, reason: "signing_key_unavailable", tail_seq: 42, tail_at: "2026-12-01T10:00:00Z", can_reseal: can },
})
const bothNeed: ResealStatus = {
  ...wsNeeds(true),
  instance: { needs_reseal: true, reason: "chain_integrity", tail_seq: 7, tail_at: "2026-12-01T09:00:00Z", can_reseal: true },
}

type Route = (url: string, init?: { method?: string; body?: string }) => unknown
function serve(route: Route) {
  apiFetch.mockImplementation(async (url: string, init?: { method?: string; body?: string }) => route(url, init) ?? json(404, { error: "not found" }))
}
const posts = () => apiFetch.mock.calls.filter(([, i]) => i?.method === "POST").map(([u, i]) => ({ url: String(u), body: JSON.parse(i.body) }))
const urls = () => apiFetch.mock.calls.map(([u, i]) => `${i?.method ?? "GET"} ${String(u)}`)

async function openDialog() {
  fireEvent.click(await screen.findByRole("button", { name: "Start a new audit segment" }))
  return screen.findByRole("dialog")
}
async function fill(dialog: HTMLElement, reason = "keyring lost in the volume move") {
  fireEvent.change(within(dialog).getByRole("textbox", { name: /Reason/ }), { target: { value: reason } })
  const box = within(dialog).getByRole("checkbox")
  await waitFor(() => expect(box).toBeEnabled())
  fireEvent.click(box)
}
const primary = (dialog: HTMLElement) => within(dialog).getByRole("button", { name: /^Start new segment/ })

beforeEach(() => {
  cleanup()
  apiFetch.mockReset()
  resetAuditResealStatusCache()
  nav.pathname = "/"
  ws.role = "OWNER"
})
afterEach(() => cleanup())

describe("audit reseal notice", () => {
  it("renders nothing when no chain needs a new segment", async () => {
    serve((u) => (u.startsWith("/api/v1/audit/reseal-status") ? json(200, healthy) : undefined))
    const { container } = render(<AuditResealNotice workspaceId="ws-1" />)
    await waitFor(() => expect(apiFetch).toHaveBeenCalledWith("/api/v1/audit/reseal-status?workspace_id=ws-1"))
    await Promise.resolve()
    expect(container).toBeEmptyDOMElement()
  })

  it("OWNER: shows the workspace, last entry, reason and consequence, and reseals the exact tail it read", async () => {
    let status = wsNeeds(true)
    serve((u, i) => {
      if (u.startsWith("/api/v1/audit/reseal-status")) return json(200, status)
      if (u === "/api/v1/admin/audit/head?scope=workspace&workspace_id=ws-1") return json(200, { tail_seq: 42, tail_hash: "abcdef0123456789abcdef0123456789" })
      if (u === "/api/v1/admin/audit/reseal" && i?.method === "POST") { status = healthy; return json(200, {}) }
    })
    render(<AuditResealNotice workspaceId="ws-1" />)
    const notice = await screen.findByRole("region", { name: "Audit record needs a new segment" })
    expect(notice).toHaveTextContent("Acme")
    expect(notice).toHaveTextContent("#42")
    expect(notice).toHaveTextContent("2026")
    expect(notice).toHaveTextContent("signed with a key this server no longer has")
    expect(notice).toHaveTextContent("Earlier entries stay stored but are not verified again")
    expect(notice).toHaveTextContent("agent runs and audited changes in Acme are refused")
    expect(notice.querySelector("[data-scope=instance]")).toBeNull()

    const dialog = await openDialog()
    expect(await within(dialog).findByText("#42")).toBeInTheDocument()
    expect(dialog).toHaveTextContent("abcdef012345…6789")
    await fill(dialog)
    fireEvent.click(primary(dialog))

    await waitFor(() => expect(posts()).toHaveLength(1))
    expect(posts()[0]).toEqual({
      url: "/api/v1/admin/audit/reseal",
      body: { scope: "workspace", workspace_id: "ws-1", expected_tail_seq: 42, expected_tail_hash: "abcdef0123456789abcdef0123456789", reason: "keyring lost in the volume move" },
    })
    const order = urls()
    expect(order.indexOf("GET /api/v1/admin/audit/head?scope=workspace&workspace_id=ws-1")).toBeLessThan(order.indexOf("POST /api/v1/admin/audit/reseal"))
    // The status is read again and the notice goes.
    await waitFor(() => expect(screen.queryByRole("region", { name: "Audit record needs a new segment" })).toBeNull())
    expect(screen.queryByRole("dialog")).toBeNull()
  })

  it("the button stays off until the reason has 8 characters and the confirmation is checked", async () => {
    serve((u) => {
      if (u.startsWith("/api/v1/audit/reseal-status")) return json(200, wsNeeds(true))
      if (u.startsWith("/api/v1/admin/audit/head")) return json(200, { tail_seq: 42, tail_hash: "abc" })
    })
    render(<AuditResealNotice workspaceId="ws-1" />)
    const dialog = await openDialog()
    await within(dialog).findByText("#42")
    expect(primary(dialog)).toBeDisabled()
    const reason = within(dialog).getByRole("textbox", { name: /Reason/ })
    fireEvent.change(reason, { target: { value: "  short  " } })
    fireEvent.click(within(dialog).getByRole("checkbox"))
    expect(primary(dialog)).toBeDisabled()
    fireEvent.change(reason, { target: { value: "long enough" } })
    expect(primary(dialog)).toBeEnabled()
    fireEvent.click(within(dialog).getByRole("checkbox"))
    expect(primary(dialog)).toBeDisabled()
    expect(posts()).toHaveLength(0)
  })

  it("instance first, then the workspace, each with its own head", async () => {
    serve((u, i) => {
      if (u.startsWith("/api/v1/audit/reseal-status")) return json(200, bothNeed)
      if (u === "/api/v1/admin/audit/head?scope=instance") return json(200, { tail_seq: 7, tail_hash: "inst-hash" })
      if (u === "/api/v1/admin/audit/head?scope=workspace&workspace_id=ws-1") return json(200, { tail_seq: 42, tail_hash: "ws-hash" })
      if (u === "/api/v1/admin/audit/reseal" && i?.method === "POST") return json(200, {})
    })
    render(<AuditResealNotice workspaceId="ws-1" />)
    const notice = await screen.findByRole("region", { name: "Audit record needs a new segment" })
    expect(notice.querySelector("[data-scope=instance]")).toHaveTextContent("does not verify")

    const dialog = await openDialog()
    expect(dialog).toHaveTextContent("Step 1 of 2 · Instance record")
    await within(dialog).findByText("#7")
    await fill(dialog)
    fireEvent.click(primary(dialog))
    await waitFor(() => expect(dialog).toHaveTextContent("Step 2 of 2 · Workspace record · Acme"))
    await within(dialog).findByText("#42")
    expect(within(dialog).getByRole("checkbox")).not.toBeChecked()
    fireEvent.click(within(dialog).getByRole("checkbox"))
    fireEvent.click(primary(dialog))
    await waitFor(() => expect(posts()).toHaveLength(2))
    expect(posts()[0].body).toEqual({ scope: "instance", expected_tail_seq: 7, expected_tail_hash: "inst-hash", reason: "keyring lost in the volume move" })
    expect(posts()[1].body).toEqual({ scope: "workspace", workspace_id: "ws-1", expected_tail_seq: 42, expected_tail_hash: "ws-hash", reason: "keyring lost in the volume move" })
    const order = urls()
    expect(order.indexOf("GET /api/v1/admin/audit/head?scope=instance")).toBeLessThan(order.indexOf("POST /api/v1/admin/audit/reseal"))
    expect(order.indexOf("GET /api/v1/admin/audit/head?scope=workspace&workspace_id=ws-1")).toBeGreaterThan(order.indexOf("POST /api/v1/admin/audit/reseal"))
  })

  it("member: the same information, no button and no instance block", async () => {
    serve((u) => (u.startsWith("/api/v1/audit/reseal-status") ? json(200, wsNeeds(false)) : undefined))
    render(<AuditResealNotice workspaceId="ws-1" />)
    const notice = await screen.findByRole("region", { name: "Audit record needs a new segment" })
    expect(notice).toHaveTextContent("Acme")
    expect(notice).toHaveTextContent("#42")
    expect(notice).toHaveTextContent("A workspace OWNER can start the new segment in Settings › Audit log.")
    expect(notice.querySelector("[data-scope=instance]")).toBeNull()
    expect(notice).not.toHaveTextContent("Instance record")
    expect(screen.queryByRole("button", { name: "Start a new audit segment" })).toBeNull()
  })

  it("409: reads the tail again and says the record changed", async () => {
    let heads = 0
    serve((u, i) => {
      if (u.startsWith("/api/v1/audit/reseal-status")) return json(200, wsNeeds(true))
      if (u.startsWith("/api/v1/admin/audit/head")) { heads++; return json(200, heads === 1 ? { tail_seq: 42, tail_hash: "old" } : { tail_seq: 43, tail_hash: "new" }) }
      if (u === "/api/v1/admin/audit/reseal" && i?.method === "POST") return json(409, { error: "Audit tail changed; inspect it before retrying" })
    })
    render(<AuditResealNotice workspaceId="ws-1" />)
    const dialog = await openDialog()
    await within(dialog).findByText("#42")
    await fill(dialog)
    fireEvent.click(primary(dialog))
    expect(await within(dialog).findByText(/The audit record changed since you opened this/)).toBeInTheDocument()
    expect(await within(dialog).findByText("#43")).toBeInTheDocument()
    expect(heads).toBe(2)
    expect(within(dialog).getByRole("checkbox")).not.toBeChecked()
    expect(primary(dialog)).toBeDisabled()
  })

  it("other errors show the server's words", async () => {
    serve((u, i) => {
      if (u.startsWith("/api/v1/audit/reseal-status")) return json(200, wsNeeds(true))
      if (u.startsWith("/api/v1/admin/audit/head")) return json(200, { tail_seq: 42, tail_hash: "h" })
      if (u === "/api/v1/admin/audit/reseal" && i?.method === "POST") return json(403, { error: "Only a workspace OWNER can reseal" })
    })
    render(<AuditResealNotice workspaceId="ws-1" />)
    const dialog = await openDialog()
    await within(dialog).findByText("#42")
    await fill(dialog)
    fireEvent.click(primary(dialog))
    expect(await within(dialog).findByText("Only a workspace OWNER can reseal")).toBeInTheDocument()
  })
})

describe("audit reseal banner", () => {
  it("says agent runs are refused and links to Settings › Audit log", async () => {
    serve((u) => (u.startsWith("/api/v1/audit/reseal-status") ? json(200, wsNeeds(true)) : undefined))
    render(<AuditResealBanner workspaceId="ws-1" />)
    const banner = await screen.findByRole("status")
    expect(banner).toHaveTextContent("The audit record of Acme needs a new segment.")
    expect(banner).toHaveTextContent("agent runs and audited changes in Acme are refused")
    expect(within(banner).getByRole("link", { name: "Review and fix" })).toHaveAttribute("href", "/settings/audit")
  })

  it("names instance records, not agent runs, when only the instance record needs a segment", async () => {
    const instanceOnly: ResealStatus = { ...healthy, instance: { needs_reseal: true, reason: "signing_key_unavailable", tail_seq: 7, tail_at: "2026-12-01T09:00:00Z", can_reseal: true } }
    serve((u) => (u.startsWith("/api/v1/audit/reseal-status") ? json(200, instanceOnly) : undefined))
    render(<AuditResealBanner workspaceId="ws-1" />)
    const banner = await screen.findByRole("status")
    expect(banner).toHaveTextContent("The instance audit record needs a new segment.")
    expect(banner).toHaveTextContent("instance records such as new CLI tokens")
    expect(banner).not.toHaveTextContent("agent runs")
  })

  it("is quiet when healthy and on the audit page itself", async () => {
    serve((u) => (u.startsWith("/api/v1/audit/reseal-status") ? json(200, healthy) : undefined))
    const { unmount } = render(<AuditResealBanner workspaceId="ws-1" />)
    await waitFor(() => expect(apiFetch).toHaveBeenCalled())
    expect(screen.queryByRole("status")).toBeNull()
    unmount()

    resetAuditResealStatusCache()
    serve((u) => (u.startsWith("/api/v1/audit/reseal-status") ? json(200, wsNeeds(true)) : undefined))
    nav.pathname = "/settings/audit"
    render(<AuditResealBanner workspaceId="ws-1" />)
    await waitFor(() => expect(apiFetch).toHaveBeenCalledTimes(2))
    await Promise.resolve()
    expect(screen.queryByRole("status")).toBeNull()
  })

  it("a member without the audit page gets the words and no link", async () => {
    ws.role = "MEMBER"
    serve((u) => (u.startsWith("/api/v1/audit/reseal-status") ? json(200, wsNeeds(false)) : undefined))
    render(<AuditResealBanner workspaceId="ws-1" />)
    const banner = await screen.findByRole("status")
    expect(banner).toHaveTextContent("A workspace OWNER can start it in Settings › Audit log.")
    expect(within(banner).queryByRole("link")).toBeNull()
  })
})
