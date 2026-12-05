// Delivery mode badge and the exception flow (credentials PRD 1.0 §1, M-02,
// M-04). The server decides the mode and who may approve; these tests pin
// that the UI shows the server's answer, never invents "Protected", asks for
// a reason before anything is sent, warns what an exception gives away, and
// offers the controls only to an admin and only where an exception exists.

import { describe, it, expect, vi, beforeEach } from "vitest"
import { render, screen, fireEvent, waitFor, act } from "@testing-library/react"
import { AllowExceptionDialog, DeliveryModeBadge, DeliveryModePanel } from "../credential-delivery-mode"
import { canApproveException, deliveryReasonText } from "@/lib/credentials/delivery-mode"

const h = vi.hoisted(() => ({ apiFetch: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: (...args: unknown[]) => h.apiFetch(...args) }))

const refused = {
  id: "cred_1",
  name: "CURSOR_API_KEY",
  sensitivity: "STANDARD",
  delivery_mode: "REFUSED",
  delivery_reason: "no_protected_path",
  delivery_consumers: ["agent_env"],
  agent_delivery_exception: null,
}

const approvedState = {
  credential_id: "cred_1",
  agent_delivery: "exception",
  reason: "Cursor CLI reads the key from env",
  approved_by: "u1",
  approved_at: "2026-12-05T10:00:00Z",
  delivery_mode: "EXCEPTION",
  delivery_reason: "admin_exception",
}

beforeEach(() => {
  h.apiFetch.mockReset()
  h.apiFetch.mockResolvedValue({ ok: true, status: 200, json: async () => approvedState })
})

describe("DeliveryModeBadge", () => {
  it.each([
    ["PROTECTED", "Protected"],
    ["EXCEPTION", "Exception"],
    ["REFUSED", "Refused"],
  ])("labels %s as %s with the reason in the tooltip", (mode, label) => {
    render(<DeliveryModeBadge mode={mode} reason="sidecar" />)
    const badge = screen.getByText(label)
    expect(badge.closest("[data-mode]")).toHaveAttribute("data-mode", mode)
    expect(badge.closest("[title]")?.getAttribute("title")).toContain(deliveryReasonText("sidecar"))
  })

  it("never shows an unknown mode as Protected", () => {
    render(<DeliveryModeBadge mode={undefined} />)
    expect(screen.queryByText("Protected")).not.toBeInTheDocument()
    expect(screen.getByText("Mode ?")).toBeInTheDocument()
  })
})

describe("DeliveryModePanel", () => {
  it("shows the mode, the reason and the delivery path", () => {
    render(<DeliveryModePanel workspaceId="ws1" credential={refused} canManage={false} />)
    expect(screen.getByText("Refused")).toBeInTheDocument()
    expect(screen.getByText(deliveryReasonText("no_protected_path"))).toBeInTheDocument()
    expect(screen.getByText(/agent environment/)).toBeInTheDocument()
  })

  it("offers no exception controls below ADMIN", () => {
    render(<DeliveryModePanel workspaceId="ws1" credential={refused} canManage={false} />)
    expect(screen.queryByRole("button", { name: /allow exception/i })).not.toBeInTheDocument()
  })

  it("offers Allow exception to an admin on a refused credential", () => {
    render(<DeliveryModePanel workspaceId="ws1" credential={refused} canManage />)
    expect(screen.getByRole("button", { name: /allow exception/i })).toBeInTheDocument()
  })

  it("never offers an exception for a SEALED or handle-only credential (M-03)", () => {
    const { rerender } = render(<DeliveryModePanel workspaceId="ws1" credential={{ ...refused, sensitivity: "SEALED", delivery_reason: "sealed_agent_plaintext" }} canManage />)
    expect(screen.queryByRole("button", { name: /allow exception/i })).not.toBeInTheDocument()
    expect(screen.getByText(/no exception is possible/i)).toBeInTheDocument()
    rerender(<DeliveryModePanel workspaceId="ws1" credential={{ ...refused, delivery_reason: "handle_only" }} canManage />)
    expect(screen.queryByRole("button", { name: /allow exception/i })).not.toBeInTheDocument()
  })

  it("offers nothing for a protected credential", () => {
    render(<DeliveryModePanel workspaceId="ws1" credential={{ ...refused, delivery_mode: "PROTECTED", delivery_reason: "sidecar" }} canManage />)
    expect(screen.queryByRole("button")).not.toBeInTheDocument()
  })

  it("approves through the dialog and shows the server's answer", async () => {
    const onChanged = vi.fn()
    render(<DeliveryModePanel workspaceId="ws1" credential={refused} canManage onChanged={onChanged} />)
    fireEvent.click(screen.getByRole("button", { name: /allow exception/i }))
    fireEvent.change(screen.getByLabelText(/reason/i), { target: { value: "  Cursor CLI reads the key from env  " } })
    await act(async () => {
      fireEvent.click(screen.getAllByRole("button", { name: /allow exception/i }).at(-1)!)
    })
    expect(h.apiFetch).toHaveBeenCalledWith(
      "/api/v1/credentials/cred_1/agent-delivery/exception?workspace_id=ws1",
      expect.objectContaining({ method: "PUT", body: JSON.stringify({ reason: "Cursor CLI reads the key from env" }) }),
    )
    await waitFor(() => expect(screen.getByText("Exception")).toBeInTheDocument())
    expect(screen.getByTestId("delivery-exception")).toHaveTextContent("Cursor CLI reads the key from env")
    expect(onChanged).toHaveBeenCalledWith(approvedState)
    expect(screen.getByRole("button", { name: /withdraw exception/i })).toBeInTheDocument()
  })

  it("withdraws an approved exception with DELETE", async () => {
    h.apiFetch.mockResolvedValue({ ok: true, status: 200, json: async () => ({ ...approvedState, agent_delivery: "", reason: "", approved_by: "", approved_at: "", delivery_mode: "REFUSED", delivery_reason: "no_protected_path" }) })
    render(
      <DeliveryModePanel
        workspaceId="ws1"
        credential={{ ...refused, delivery_mode: "EXCEPTION", delivery_reason: "admin_exception", agent_delivery_exception: { reason: "needed", approved_by: "u1", approved_at: "2026-12-05T10:00:00Z" } }}
        canManage
      />,
    )
    expect(screen.getByTestId("delivery-exception")).toHaveTextContent("needed")
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: /withdraw exception/i }))
    })
    expect(h.apiFetch).toHaveBeenCalledWith("/api/v1/credentials/cred_1/agent-delivery/exception?workspace_id=ws1", { method: "DELETE" })
    await waitFor(() => expect(screen.getByText("Refused")).toBeInTheDocument())
    expect(screen.queryByTestId("delivery-exception")).not.toBeInTheDocument()
  })

  it("shows the server's refusal message unchanged", async () => {
    h.apiFetch.mockResolvedValue({ ok: false, status: 422, json: async () => ({ error: "A SEALED credential can never be delivered to an agent in plaintext" }) })
    render(<DeliveryModePanel workspaceId="ws1" credential={refused} canManage />)
    fireEvent.click(screen.getByRole("button", { name: /allow exception/i }))
    fireEvent.change(screen.getByLabelText(/reason/i), { target: { value: "x" } })
    await act(async () => {
      fireEvent.click(screen.getAllByRole("button", { name: /allow exception/i }).at(-1)!)
    })
    expect(await screen.findByText(/can never be delivered to an agent in plaintext/)).toBeInTheDocument()
  })
})

describe("AllowExceptionDialog", () => {
  function renderDialog() {
    const onApproved = vi.fn()
    render(<AllowExceptionDialog workspaceId="ws1" credentialId="cred_1" credentialName="CURSOR_API_KEY" open onOpenChange={vi.fn()} onApproved={onApproved} />)
    return { onApproved, submit: () => screen.getByRole("button", { name: /allow exception/i }) }
  }

  it("warns that every agent of the crew can read and exfiltrate the value", () => {
    renderDialog()
    expect(screen.getByRole("note")).toHaveTextContent(/can read the value/i)
    expect(screen.getByRole("note")).toHaveTextContent(/audit timeline/i)
  })

  it("requires a reason: nothing is sent while it is blank", () => {
    const { submit } = renderDialog()
    expect(submit()).toBeDisabled()
    fireEvent.change(screen.getByLabelText(/reason/i), { target: { value: "   " } })
    expect(submit()).toBeDisabled()
    expect(h.apiFetch).not.toHaveBeenCalled()
  })

  it("refuses an over-long reason before sending", () => {
    const { submit } = renderDialog()
    fireEvent.change(screen.getByLabelText(/reason/i), { target: { value: "x".repeat(1001) } })
    fireEvent.click(submit())
    expect(h.apiFetch).not.toHaveBeenCalled()
    expect(screen.getByText(/under 1000 characters/i)).toBeInTheDocument()
  })
})

describe("canApproveException", () => {
  it("is false for SEALED and handle-only, true otherwise", () => {
    expect(canApproveException({ sensitivity: "SEALED" })).toBe(false)
    expect(canApproveException({ delivery_reason: "handle_only" })).toBe(false)
    expect(canApproveException({ delivery_reason: "sealed_agent_plaintext" })).toBe(false)
    expect(canApproveException({ sensitivity: "STANDARD", delivery_reason: "no_protected_path" })).toBe(true)
  })
})

// Owner decision D6: a Claude subscription setup-token is a long-lived token
// the agent process receives; its exception and mode are named with one label.
describe("Claude setup-token (long-lived token)", () => {
  const label = "Long-lived token available to the agent process"
  const claude = {
    id: "cred_claude",
    name: "CLAUDE_CODE_OAUTH_TOKEN",
    sensitivity: "STANDARD",
    delivery_mode: "EXCEPTION",
    delivery_reason: "long_lived_agent_token_exception",
    delivery_consumers: ["agent_env"],
    agent_delivery_exception: { reason: "Claude Max seat", approved_by: "u1", approved_at: "2026-12-05T10:00:00Z" },
  }

  it("labels the approved exception with the long-lived token label, not Exception", () => {
    render(<DeliveryModeBadge mode="EXCEPTION" reason="long_lived_agent_token_exception" />)
    const badge = screen.getByText(label)
    expect(badge.closest("[data-mode]")).toHaveAttribute("data-mode", "EXCEPTION")
    expect(screen.queryByText("Exception")).not.toBeInTheDocument()
  })

  it("names the approved exception with the label in the panel", () => {
    render(<DeliveryModePanel workspaceId="ws1" credential={claude} canManage />)
    expect(screen.getByTestId("delivery-exception")).toHaveTextContent(`${label}: exception approved`)
  })

  it("offers the exception under the label when it is refused for lack of one", () => {
    render(
      <DeliveryModePanel
        workspaceId="ws1"
        credential={{ ...claude, delivery_mode: "REFUSED", delivery_reason: "long_lived_agent_token_no_exception", agent_delivery_exception: null }}
        canManage
      />,
    )
    expect(screen.getByText(deliveryReasonText("long_lived_agent_token_no_exception"))).toHaveTextContent(label)
    fireEvent.click(screen.getByRole("button", { name: /allow exception/i }))
    expect(screen.getByText(`${label}?`)).toBeInTheDocument()
  })

  it("never offers an exception for a sealed Claude token", () => {
    expect(canApproveException({ delivery_reason: "sealed_long_lived_agent_token" })).toBe(false)
    render(
      <DeliveryModePanel
        workspaceId="ws1"
        credential={{ ...claude, delivery_mode: "REFUSED", delivery_reason: "sealed_long_lived_agent_token", agent_delivery_exception: null }}
        canManage
      />,
    )
    expect(screen.queryByRole("button", { name: /allow exception/i })).not.toBeInTheDocument()
    expect(screen.getByText(/cannot be given to the agent process/i)).toBeInTheDocument()
  })
})

// Security review 4, finding 2: an agent-to-agent query is its own line. A
// routed LLM key stays Protected (the crew's runs keep it in the sidecar);
// the line says what a peer query does with it.
describe("DeliveryModePanel: agent-to-agent query line", () => {
  const protectedKey = {
    id: "cred_2",
    name: "ANTHROPIC_API_KEY",
    sensitivity: "STANDARD",
    delivery_mode: "PROTECTED",
    delivery_reason: "sidecar",
    delivery_consumers: ["sidecar_proxy"],
    agent_delivery_exception: null,
  }

  it.each([
    ["refused", "refused – the key would have to go into the queried agent's environment"],
    ["warned", "with a warning in the audit timeline"],
  ])("shows the %s line without changing the mode", (outcome, text) => {
    render(
      <DeliveryModePanel
        workspaceId="ws_1"
        credential={{ ...protectedKey, delivery_peer_query: { consumer: "peer_query_agent_env", mode: "REFUSED", reason: "no_protected_path", outcome } }}
        canManage={false}
      />,
    )
    expect(screen.getByText("Protected")).toBeInTheDocument()
    expect(screen.getByTestId("delivery-peer-query")).toHaveTextContent(text)
  })

  it("shows no line when a peer query does not move the key", () => {
    render(<DeliveryModePanel workspaceId="ws_1" credential={protectedKey} canManage={false} />)
    expect(screen.queryByTestId("delivery-peer-query")).not.toBeInTheDocument()
  })
})

// Security review 5, finding 2: a crew service whose env_refs name the key is
// its own line, with what the crew-service delivery really does.
describe("DeliveryModePanel: crew service line", () => {
  const protectedKey = {
    id: "cred_3",
    name: "ANTHROPIC_API_KEY",
    sensitivity: "STANDARD",
    delivery_mode: "PROTECTED",
    delivery_reason: "sidecar",
    delivery_consumers: ["sidecar_proxy"],
    agent_delivery_exception: null,
  }

  it.each([
    ["refused", "withheld – a service's env_refs name it"],
    ["warned", "delivered in plaintext to the service image (the crew service container's environment), with a warning in the audit timeline; refused once credentials.delivery_v2 is on"],
    ["exception", "under the approved exception"],
  ])("shows the %s line", (outcome, text) => {
    render(
      <DeliveryModePanel
        workspaceId="ws_1"
        credential={{ ...protectedKey, delivery_crew_service: { consumer: "crew_service", mode: "REFUSED", reason: "no_protected_path", outcome } }}
        canManage={false}
      />,
    )
    expect(screen.getByTestId("delivery-crew-service")).toHaveTextContent(text)
  })

  it("shows no line when no crew service references the key", () => {
    render(<DeliveryModePanel workspaceId="ws_1" credential={protectedKey} canManage={false} />)
    expect(screen.queryByTestId("delivery-crew-service")).not.toBeInTheDocument()
  })
})
