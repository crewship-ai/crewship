import { render, screen } from "@testing-library/react"
import { describe, expect, it } from "vitest"
import { V5LoginExpired } from "../v5-run-blocked"
import { v5RunBlock } from "../v5-run-preflight"
import type { ChatRunPreflight } from "../../../run-preflight"

const preflight = (state: string): ChatRunPreflight => ({
  payer: { state, category: "connected_provider_account", label: "codex-login", provider: "OPENAI" },
  budgets: [],
  gate: { blocking: false },
} as unknown as ChatRunPreflight)

describe("an expired provider login", () => {
  it("holds the run as its own block", () => {
    expect(v5RunBlock(preflight("login_expired"))).toBe("login_expired")
    expect(v5RunBlock(preflight("ready"))).toBeNull()
  })

  it("names the login, offers a new login to admins and says the message waits", () => {
    render(<V5LoginExpired agentName="Codex" loginLabel="codex-login" canManage messageKept willAnswerAfter />)
    const block = screen.getByTestId("v5-login-expired")
    expect(block).toHaveTextContent("Codex can’t run: the provider login expired")
    expect(block).toHaveTextContent("“codex-login” expired and can no longer be renewed.")
    expect(block).toHaveTextContent("Your message is kept and will be answered after that.")
    expect(screen.getByRole("link", { name: "Log in again" })).toHaveAttribute("href", "/credentials?tab=providers")
  })

  it("asks a member to get an admin to log in again", () => {
    render(<V5LoginExpired agentName="Codex" loginLabel="codex-login" canManage={false} />)
    expect(screen.queryByRole("link", { name: "Log in again" })).toBeNull()
    expect(screen.getByTestId("v5-login-expired")).toHaveTextContent("Ask a workspace admin to log in again.")
  })
})
