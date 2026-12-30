import { act, cleanup, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"

import BootstrapPage from "../bootstrap/page"
import { serverFetch } from "@/lib/server-base"

// jsdom has no IndexedDB; the slot has its own tests in a browser.
vi.mock("@/lib/browser-sign-in", async original => ({
  ...await original<typeof import("@/lib/browser-sign-in")>(),
  beginSignIn: async () => ({ address: "", slot: "s".repeat(43), n: 4, revision: "r", attempt: "t".repeat(43) }), keepSignIn: async () => "kept", settleSignIn: async () => true,
}))

// First-run setup in the Harbor 2 auth card (#3410): the gate, the field
// errors and the server band. The request body and the redirect targets are
// unchanged and pinned here so the redesign cannot move them.

const nav = vi.hoisted(() => ({ router: { replace: vi.fn(), push: vi.fn() } }))
const auth = vi.hoisted(() => ({ refresh: vi.fn(), acceptSignIn: vi.fn(async () => true) }))
vi.mock("next/navigation", () => ({ useRouter: () => nav.router }))
vi.mock("@/hooks/use-auth", () => ({ useAuth: () => ({ refresh: auth.refresh, acceptSignIn: auth.acceptSignIn }) }))
vi.mock("@/lib/server-base", () => ({ serverFetch: vi.fn() }))

beforeEach(() => {
  vi.mocked(serverFetch).mockReset()
  nav.router.replace.mockReset()
  auth.refresh.mockReset()
})
afterEach(() => cleanup())

async function renderOpen() {
  vi.mocked(serverFetch).mockResolvedValueOnce(Response.json({ needs_bootstrap: true }))
  render(<BootstrapPage />)
  await screen.findByRole("heading", { name: "Create the administrator account" })
}

const setupCode = "a".repeat(64)

function fill(name = "Alex Johnson", password = "long-enough-pw", confirmation = password) {
  fireEvent.change(screen.getByLabelText("Setup code"), { target: { value: setupCode } })
  fireEvent.change(screen.getByLabelText("Full name"), { target: { value: name } })
  fireEvent.change(screen.getByLabelText("Email"), { target: { value: "admin@example.test" } })
  fireEvent.change(screen.getByLabelText("Password", { exact: true }), { target: { value: password } })
  fireEvent.change(screen.getByLabelText("Confirm password"), { target: { value: confirmation } })
}

async function submit() {
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Continue" })) })
}

describe("bootstrap card", () => {
  it("redirects to /login when setup is not needed", async () => {
    vi.mocked(serverFetch).mockResolvedValueOnce(Response.json({ needs_bootstrap: false }))
    render(<BootstrapPage />)
    await vi.waitFor(() => expect(nav.router.replace).toHaveBeenCalledWith("/login"))
    expect(screen.queryByLabelText("Full name")).not.toBeInTheDocument()
  })

  it("renders one primary Continue", async () => {
    await renderOpen()
    // One primary; the other buttons are the two password fields' show/hide.
    const buttons = screen.getAllByRole("button").filter((b) => b.getAttribute("type") === "submit")
    expect(buttons).toHaveLength(1)
    expect(buttons[0]).toHaveAccessibleName("Continue")
  })

  it.each([
    ["A", "long-enough-pw", "long-enough-pw", "Full name", "Name must be at least 2 characters."],
    ["Alex Johnson", "short", "short", "Password", "Password must be at least 8 characters."],
    ["Alex Johnson", "long-enough-pw", "long-enough-px", "Confirm password", "Those passwords don't match."],
  ])("shows a wrong value under its field (%s / %s)", async (name, password, confirmation, field, message) => {
    await renderOpen()
    vi.mocked(serverFetch).mockClear()
    fill(name, password, confirmation)
    await submit()
    const alert = screen.getByRole("alert")
    expect(alert).toHaveTextContent(message)
    const input = screen.getByLabelText(field, { exact: true })
    expect(input).toHaveAttribute("aria-invalid", "true")
    expect(input).toHaveAttribute("aria-describedby", alert.id)
    expect(serverFetch).not.toHaveBeenCalled()
  })

  it("puts a server refusal in the band above the footer", async () => {
    await renderOpen()
    vi.mocked(serverFetch).mockResolvedValueOnce(Response.json({ error: "Bootstrap is closed" }, { status: 410 }))
    fill()
    await submit()
    const alert = screen.getByRole("alert")
    expect(alert).toHaveTextContent("Bootstrap is closed")
    expect(document.querySelector("[data-slot=auth-card-body]")!.contains(alert)).toBe(false)
  })

  it("rejects a malformed setup code locally", async () => {
    await renderOpen()
    vi.mocked(serverFetch).mockClear()
    fill()
    const field = screen.getByLabelText("Setup code")
    fireEvent.change(field, { target: { value: "invalid" } })
    await submit()
    expect(field).toHaveAttribute("aria-invalid", "true")
    expect(field).toHaveFocus()
    expect(serverFetch).not.toHaveBeenCalled()
  })

  it("sends the setup code in the request body and goes on to /onboarding", async () => {
    await renderOpen()
    vi.mocked(serverFetch).mockResolvedValueOnce(Response.json({ ok: true }))
    fill()
    await submit()
    expect(serverFetch).toHaveBeenLastCalledWith("/api/v1/bootstrap", expect.objectContaining({
      method: "POST",
      redirect: "error",
      body: JSON.stringify({ full_name: "Alex Johnson", email: "admin@example.test", password: "long-enough-pw", setup_token: setupCode, sign_in: { slot: "s".repeat(43), n: 4, attempt: "t".repeat(43) } }),
    }))
    expect(auth.refresh).toHaveBeenCalledTimes(1)
    expect(nav.router.replace).toHaveBeenCalledWith("/onboarding")
  })

  it("sends the person to sign in when the browser did not keep the session", async () => {
    await renderOpen()
    vi.mocked(serverFetch).mockResolvedValueOnce(Response.json({ ok: true }))
    auth.acceptSignIn.mockResolvedValueOnce(false)
    fill()
    await submit()
    expect(nav.router.replace).toHaveBeenCalledWith("/login?registered=true")
    expect(auth.refresh).not.toHaveBeenCalled()
  })

  it("hands a pending session to /login?registered=true", async () => {
    await renderOpen()
    vi.mocked(serverFetch).mockResolvedValueOnce(Response.json({ session_pending: true }))
    fill()
    await submit()
    expect(nav.router.replace).toHaveBeenCalledWith("/login?registered=true")
  })
})

it("keeps bootstrap closed during a status outage and retries after reload", async () => {
  vi.mocked(serverFetch).mockRejectedValueOnce(Error("offline")).mockResolvedValueOnce(Response.json({})).mockResolvedValueOnce(Response.json({ needs_bootstrap: false }))
  const view = render(<BootstrapPage />)
  await screen.findByRole("button", { name: "Try again" })
  expect(screen.queryByLabelText("Setup code")).toBeNull()
  view.unmount()
  render(<BootstrapPage />)
  fireEvent.click(await screen.findByRole("button", { name: "Try again" }))
  await vi.waitFor(() => expect(nav.router.replace).toHaveBeenCalledWith("/login"))
})
