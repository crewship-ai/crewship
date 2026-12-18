// Harbor 4 Vault: the Secrets quiet rows with the detail under the row, the
// row's actions gated by the server's access/me answer, and the open secret as
// a panel level.
import * as React from "react"
import { beforeEach, describe, expect, it, vi } from "vitest"
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react"

const h = vi.hoisted(() => ({ apiFetch: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: (...a: unknown[]) => h.apiFetch(...a) }))
vi.mock("../give-to-agents-dialog", () => ({
  GiveToAgentsDialog: ({ open }: { open: boolean }) => (open ? <div role="dialog" aria-label="Give to agents" /> : null),
}))

import { SecretsQuietList, secretReason, secretTone, type QuietSecret } from "../secrets-quiet-list"
import { CredentialLevelPanel } from "../credential-level-panel"

const DAY = 24 * 3600 * 1000
const NOW = Date.now()

function secret(over: Partial<QuietSecret> = {}): QuietSecret {
  return {
    id: "s1",
    name: "GitHub token",
    type: "API_KEY",
    provider: "GITHUB",
    status: "ACTIVE",
    scope: "WORKSPACE",
    last_used_at: new Date(NOW - DAY).toISOString(),
    agent_names: ["Scout", "Writer", "Fixer"],
    agent_ids: ["a1", "a2", "a3"],
    security_level: 2,
    sensitivity: "STANDARD",
    testable: true,
    ...over,
  }
}

function ok(body: unknown) {
  return { ok: true, status: 200, json: async () => body } as unknown as Response
}

function access(actions: Record<string, "allowed" | "denied">) {
  return ok({ actions: Object.fromEntries(Object.entries(actions).map(([k, state]) => [k, { state, reason: "" }])) })
}

function listProps(rows: QuietSecret[], over: Partial<React.ComponentProps<typeof SecretsQuietList>> = {}) {
  return {
    rows,
    group: "none" as const,
    onGroupChange: vi.fn(),
    selectable: false,
    selectedIds: new Set<string>(),
    onToggle: vi.fn(),
    onOpen: vi.fn(),
    onReplace: vi.fn(),
    onChanged: vi.fn(),
    workspaceId: "ws1",
    now: NOW,
    ...over,
  }
}

function renderList(rows: QuietSecret[], over: Partial<React.ComponentProps<typeof SecretsQuietList>> = {}) {
  const props = listProps(rows, over)
  render(<SecretsQuietList {...props} />)
  return props
}

beforeEach(() => {
  h.apiFetch.mockReset()
})

describe("secrets quiet list", () => {
  it("a row is dot · name · reason · who · last used; colour only for what needs a person", () => {
    h.apiFetch.mockResolvedValue(access({}))
    renderList([
      secret(),
      secret({ id: "s2", name: "Linear token", status: "REVOKED", last_error: "401 Unauthorized" }),
      secret({ id: "s3", name: "TLS cert", type: "CERTIFICATE", token_expires_at: new Date(NOW + 5 * DAY).toISOString(), agent_names: [], agent_ids: [] }),
    ])
    const list = within(screen.getByRole("list", { name: "Secrets" }))
    expect(list.getAllByRole("listitem")).toHaveLength(3)
    expect(list.getAllByText("Scout, Writer +1")).toHaveLength(2)
    expect(list.getByText("No one")).toBeInTheDocument()
    expect(list.getByText("Rejected · 401 Unauthorized")).toBeInTheDocument()
    expect(list.getByText(/^Expires in [45] days · /)).toBeInTheDocument()
    expect(list.getByText("Problem:")).toHaveClass("sr-only")
    // No coloured brand tile in a row (rule 5).
    expect(document.querySelector("[data-slot=secrets-list] [style*=color]")).toBeNull()
  })

  it("tone and reason follow the state", () => {
    expect(secretTone(secret({ status: "EXPIRED" }), NOW)).toBe("bad")
    expect(secretTone(secret({ token_expires_at: new Date(NOW + 3 * DAY).toISOString() }), NOW)).toBe("attention")
    expect(secretTone(secret({ replace_due: true }), NOW)).toBe("attention")
    expect(secretTone(secret(), NOW)).toBe("neutral")
    expect(secretReason(secret(), NOW)).toMatch(/ · GitHub$/)
    expect(secretReason(secret({ replace_due: true }), NOW)).toMatch(/^Due to be replaced · /)
  })

  it("the detail opens under the row, one at a time, and never shows a value", async () => {
    h.apiFetch.mockResolvedValue(access({}))
    const props = renderList([secret(), secret({ id: "s2", name: "Slack bot" })])
    fireEvent.click(screen.getByRole("button", { name: /GitHub token/ }))
    const detail = screen.getByRole("region", { name: "GitHub token" })
    expect(within(detail).getByText("Keeper tier")).toBeInTheDocument()
    expect(within(detail).getByText("Scout")).toBeInTheDocument()
    expect(detail.textContent).not.toMatch(/•{4}|ghp_/)
    fireEvent.click(within(detail).getByRole("button", { name: "Open" }))
    expect(props.onOpen).toHaveBeenCalledWith("s1")
    fireEvent.click(screen.getByRole("button", { name: /Slack bot/ }))
    expect(screen.queryByRole("region", { name: "GitHub token" })).not.toBeInTheDocument()
    expect(screen.getByRole("region", { name: "Slack bot" })).toBeInTheDocument()
  })

  it("Replace value, Give to agents and Test appear only when the server allows them", async () => {
    h.apiFetch.mockImplementation(async (url: string, init?: RequestInit) => {
      if (url.includes("/access/me")) return access({ edit: "allowed", rotate: "allowed", manage_bindings: "allowed" })
      if (url.includes("/test") && init?.method === "POST") return ok({ valid: true, supported: true })
      return ok({})
    })
    const props = renderList([secret()])
    fireEvent.click(screen.getByRole("button", { name: /GitHub token/ }))
    const detail = screen.getByRole("region", { name: "GitHub token" })
    fireEvent.click(await within(detail).findByRole("button", { name: /Replace value/ }))
    expect(props.onReplace).toHaveBeenCalledWith(expect.objectContaining({ id: "s1" }), "rotate")
    fireEvent.click(within(detail).getByRole("button", { name: /Give to agents/ }))
    expect(screen.getByRole("dialog", { name: "Give to agents" })).toBeInTheDocument()
    fireEvent.click(within(detail).getByRole("button", { name: /Test/ }))
    expect(await within(detail).findByRole("status")).toHaveTextContent("Test passed")
  })

  it("a manager who may edit but not rotate replaces without grace; a denied answer offers only Open", async () => {
    h.apiFetch.mockResolvedValueOnce(access({ edit: "allowed", rotate: "denied" }))
    const props = renderList([secret()])
    fireEvent.click(screen.getByRole("button", { name: /GitHub token/ }))
    fireEvent.click(await screen.findByRole("button", { name: /Replace value/ }))
    expect(props.onReplace).toHaveBeenCalledWith(expect.anything(), "patch")
    expect(screen.queryByRole("button", { name: /Give to agents/ })).not.toBeInTheDocument()
  })

  it("a probe that did not run is never shown as a pass", async () => {
    h.apiFetch.mockImplementation(async (url: string) =>
      url.includes("/access/me") ? access({ edit: "allowed" }) : ok({ valid: true, supported: false }),
    )
    renderList([secret()])
    fireEvent.click(screen.getByRole("button", { name: /GitHub token/ }))
    fireEvent.click(await screen.findByRole("button", { name: /Test/ }))
    expect(await screen.findByRole("status")).toHaveTextContent("nothing was checked")
  })

  it("rows tick for the bulk bar; Load 50 more shows the next page", () => {
    h.apiFetch.mockResolvedValue(access({}))
    const rows = Array.from({ length: 63 }, (_, i) => secret({ id: `k${i}`, name: `KEY_${i}` }))
    const props = renderList(rows, { selectable: true })
    expect(screen.getAllByRole("listitem")).toHaveLength(50)
    fireEvent.click(screen.getByRole("checkbox", { name: "Select KEY_3" }))
    expect(props.onToggle).toHaveBeenCalledWith("k3")
    fireEvent.click(screen.getByRole("button", { name: /Load 50 more/ }))
    expect(screen.getAllByRole("listitem")).toHaveLength(63)
  })

  it("keeps a click before passive effects run and resets only for a new list", () => {
    const rows = Array.from({ length: 63 }, (_, i) => secret({ id: `k${i}`, name: `KEY_${i}` }))
    function ClickOnMount() {
      React.useLayoutEffect(() => {
        expect(screen.getAllByRole("listitem")).toHaveLength(50)
        screen.getByRole("button", { name: /Load 50 more/ }).click()
      }, [])
      return null
    }
    const { rerender } = render(<><SecretsQuietList {...listProps(rows)} /><ClickOnMount /></>)
    expect(screen.getAllByRole("listitem")).toHaveLength(63)
    rerender(<><SecretsQuietList {...listProps([...rows])} /><ClickOnMount /></>)
    expect(screen.getAllByRole("listitem")).toHaveLength(63)
    rerender(<><SecretsQuietList {...listProps(rows.slice(1))} /><ClickOnMount /></>)
    expect(screen.getAllByRole("listitem")).toHaveLength(50)
    expect(screen.getByText("Showing 50 of 62")).toBeInTheDocument()
  })

  it("Select all shown picks the rows on screen; Shift+click picks a range", () => {
    h.apiFetch.mockResolvedValue(access({}))
    const rows = Array.from({ length: 63 }, (_, i) => secret({ id: `k${i}`, name: `KEY_${i}` }))
    const onSelectMany = vi.fn()
    const props = renderList(rows, { selectable: true, onSelectMany })
    fireEvent.click(screen.getByRole("checkbox", { name: "Select all 50 shown" }))
    expect(onSelectMany).toHaveBeenCalledWith(rows.slice(0, 50).map((r) => r.id), true)
    fireEvent.click(screen.getByRole("checkbox", { name: "Select KEY_2" }))
    expect(props.onToggle).toHaveBeenCalledWith("k2")
    fireEvent.click(screen.getByRole("checkbox", { name: "Select KEY_5" }), { shiftKey: true })
    expect(onSelectMany).toHaveBeenLastCalledWith(["k2", "k3", "k4", "k5"], true)
  })

  it("grouped by type: a quiet heading with a count and Show all", () => {
    h.apiFetch.mockResolvedValue(access({}))
    const rows = Array.from({ length: 7 }, (_, i) => secret({ id: `k${i}`, name: `KEY_${i}` }))
    renderList(rows, { group: "type" })
    const group = screen.getByRole("region", { name: /· 7$/ })
    expect(within(group).getAllByRole("listitem")).toHaveLength(5)
    fireEvent.click(within(group).getByRole("button", { name: "Show all 7 ›" }))
    expect(within(group).getAllByRole("listitem")).toHaveLength(7)
  })
})

describe("the open secret as a panel level", () => {
  const level = (over = {}) => ({
    credential: { id: "s1", name: "GitHub token", provider: "GITHUB" },
    seat: false,
    listLabel: "Needs attention",
    siblings: [
      { id: "s1", name: "GitHub token", provider: "GITHUB", tone: "neutral" as const },
      { id: "s2", name: "Linear token", provider: "LINEAR", tone: "bad" as const },
    ],
    tab: "overview" as const,
    onTab: vi.fn(),
    onBack: vi.fn(),
    onOpen: vi.fn(),
    ...over,
  })

  it("‹ list + name, the sections the server allows, and the list's other secrets", async () => {
    h.apiFetch.mockResolvedValue(access({ edit: "allowed" }))
    const l = level()
    render(<CredentialLevelPanel level={l} workspaceId="ws1" />)
    expect(screen.getByRole("heading", { name: "GitHub token" })).toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: "Back to Needs attention" }))
    expect(l.onBack).toHaveBeenCalled()
    expect(await screen.findByText("Activity")).toBeInTheDocument()
    fireEvent.click(screen.getByText("Value history"))
    expect(l.onTab).toHaveBeenCalledWith("history")
    fireEvent.click(screen.getByText("Linear token"))
    expect(l.onOpen).toHaveBeenCalledWith("s2")
  })

  it("an AI provider account has Pays for and no value history; Activity needs edit rights", async () => {
    h.apiFetch.mockResolvedValue(access({}))
    render(<CredentialLevelPanel level={level({ seat: true })} workspaceId="ws1" />)
    await waitFor(() => expect(h.apiFetch).toHaveBeenCalled())
    expect(screen.getByText("Pays for")).toBeInTheDocument()
    expect(screen.queryByText("Value history")).not.toBeInTheDocument()
    expect(screen.queryByText("Activity")).not.toBeInTheDocument()
  })
})
