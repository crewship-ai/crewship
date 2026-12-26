// The reveal ceremony. This is the only surface in the product that puts a
// stored plaintext on screen, so the tests here are about what must NEVER
// happen as much as about what must.

import { describe, it, expect, vi, beforeEach } from "vitest"
import { render, screen, fireEvent, waitFor, act } from "@testing-library/react"
import { RevealDialog, MIN_REVEAL_REASON_LENGTH, REVEAL_VISIBLE_MS } from "../reveal-dialog"

const h = vi.hoisted(() => ({ apiFetch: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: (...args: unknown[]) => h.apiFetch(...args) }))

const GOOD_REASON = "Migrating the S3 bucket to the new account and pasting the key into Terraform"

function renderDialog(overrides: Partial<React.ComponentProps<typeof RevealDialog>> = {}) {
  const onOpenChange = vi.fn()
  const onRotateInstead = vi.fn()
  const utils = render(
    <RevealDialog
      workspaceId="ws1"
      credentialId="cred_1"
      credentialName="AWS_MAIN"
      open
      onOpenChange={onOpenChange}
      onRotateInstead={onRotateInstead}
      {...overrides}
    />,
  )
  return { ...utils, onOpenChange, onRotateInstead }
}

beforeEach(() => {
  h.apiFetch.mockReset()
  h.apiFetch.mockResolvedValue({ ok: true, status: 200, json: async () => ({ value: "ghp_secret" }) })
})

describe("bounded reveal lifetime", () => {
  it("hides the value when the tab becomes hidden", async () => {
    renderDialog()
    fireEvent.change(screen.getByLabelText(/reason/i), { target: { value: GOOD_REASON } })
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: /reveal for 30 s/i }))
    })
    await screen.findByTestId("revealed-value")
    const hidden = vi.spyOn(document, "hidden", "get").mockReturnValue(true)
    try {
      fireEvent(document, new Event("visibilitychange"))
      expect(screen.queryByTestId("revealed-value")).not.toBeInTheDocument()
    } finally { hidden.mockRestore() }
  })
  it("hides a value after 30 seconds and requires a new reason", async () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] })
    const { unmount } = renderDialog()
    try {
      fireEvent.change(screen.getByLabelText(/reason/i), { target: { value: GOOD_REASON } })
      // Flush the resolved request and React effects before measuring lifetime.
      await act(async () => {
        fireEvent.click(screen.getByRole("button", { name: /reveal for 30 s/i }))
      })
      expect(screen.getByTestId("revealed-value")).toBeInTheDocument()
      act(() => { vi.advanceTimersByTime(REVEAL_VISIBLE_MS - 1) })
      expect(screen.getByTestId("revealed-value")).toBeInTheDocument()
      act(() => { vi.advanceTimersByTime(1) })
      expect(screen.queryByTestId("revealed-value")).not.toBeInTheDocument()
      expect(screen.getByLabelText(/reason/i)).toHaveValue("")
      expect(screen.getByRole("button", { name: /reveal for 30 s/i })).toBeDisabled()
    } finally {
      unmount()
      vi.useRealTimers()
    }
  })

  it("does not carry a pending reveal into a different credential", async () => {
    let finish!: (response: unknown) => void
    h.apiFetch.mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
    const { rerender } = renderDialog()
    fireEvent.change(screen.getByLabelText(/reason/i), { target: { value: GOOD_REASON } })
    fireEvent.click(screen.getByRole("button", { name: /reveal for 30 s/i }))
    const signal = h.apiFetch.mock.calls[0][1].signal as AbortSignal
    rerender(<RevealDialog workspaceId="ws2" credentialId="other" credentialName="OTHER" open onOpenChange={() => {}} onRotateInstead={() => {}} />)
    expect(signal.aborted).toBe(true)
    await act(async () => { finish({ ok: true, json: async () => ({ value: "old-private-value" }) }) })
    expect(screen.queryByText("old-private-value")).not.toBeInTheDocument()
    expect(screen.getByLabelText(/reason/i)).toHaveValue("")
  })

  it("refuses a malformed successful response", async () => {
    h.apiFetch.mockResolvedValueOnce({ ok: true, json: async () => ({}) })
    renderDialog()
    fireEvent.change(screen.getByLabelText(/reason/i), { target: { value: GOOD_REASON } })
    fireEvent.click(screen.getByRole("button", { name: /reveal for 30 s/i }))
    expect(await screen.findByRole("alert")).toHaveTextContent("Invalid reveal response")
    expect(screen.queryByTestId("revealed-value")).not.toBeInTheDocument()
  })
})

describe("the reason floor", () => {
  it("reason under 20 keeps dialog open with field error", async () => {
    const { onOpenChange } = renderDialog()
    const button = screen.getByRole("button", { name: /reveal for 30 s/i })
    expect(button).toBeDisabled()

    fireEvent.change(screen.getByLabelText(/reason/i), { target: { value: "test" } })
    expect(button).not.toBeDisabled()
    fireEvent.click(button)
    expect(screen.getByRole("alert")).toHaveTextContent(/at least 20 characters/i)
    expect(screen.getByLabelText(/reason/i)).toHaveAttribute("aria-invalid", "true")
    expect(h.apiFetch).not.toHaveBeenCalled()
    expect(onOpenChange).not.toHaveBeenCalled()

    fireEvent.change(screen.getByLabelText(/reason/i), { target: { value: GOOD_REASON } })
    expect(screen.queryByRole("alert")).not.toBeInTheDocument()
    await act(async () => fireEvent.click(button))
    expect(h.apiFetch).toHaveBeenCalledTimes(1)
  })

  it("shows a server refusal at the field and keeps the dialog open", async () => {
    h.apiFetch.mockResolvedValueOnce({ ok: false, status: 400, json: async () => ({ error: "The reason is too generic." }) })
    const { onOpenChange } = renderDialog()
    fireEvent.change(screen.getByLabelText(/reason/i), { target: { value: GOOD_REASON } })
    await act(async () => fireEvent.click(screen.getByRole("button", { name: /reveal for 30 s/i })))
    expect(screen.getByRole("alert")).toHaveTextContent("The reason is too generic.")
    expect(screen.getByLabelText(/reason/i)).toHaveValue(GOOD_REASON)
    expect(onOpenChange).not.toHaveBeenCalled()
  })

  it("uses the same floor the server does", () => {
    expect(MIN_REVEAL_REASON_LENGTH).toBe(20)
  })

  it("sends the trimmed reason in the request body", async () => {
    renderDialog()
    fireEvent.change(screen.getByLabelText(/reason/i), { target: { value: `  ${GOOD_REASON}  ` } })
    fireEvent.click(screen.getByRole("button", { name: /reveal for 30 s/i }))

    await waitFor(() => expect(h.apiFetch).toHaveBeenCalled())
    const [url, init] = h.apiFetch.mock.calls[0]
    expect(String(url)).toContain("/api/v1/credentials/cred_1/reveal")
    expect(JSON.parse(String((init as { body?: string }).body))).toEqual({ reason: GOOD_REASON })
  })
})

describe("SEALED", () => {
  // L0 has no escape hatch, for any role. Offering the button and letting the
  // server 403 would be exactly the render-then-403 pattern this codebase has
  // been removing.
  it("cannot be revealed, and the dialog says so instead of trying", () => {
    renderDialog({ sensitivity: "SEALED" })
    expect(screen.queryByLabelText(/reason/i)).not.toBeInTheDocument()
    expect(screen.getByRole("button", { name: /reveal for 30 s/i })).toBeDisabled()
    expect(screen.getByRole("alert")).toHaveTextContent(/can never be revealed/i)
  })

  it("allows a RESTRICTED credential through the same form", () => {
    renderDialog({ sensitivity: "RESTRICTED" })
    fireEvent.change(screen.getByLabelText(/reason/i), { target: { value: GOOD_REASON } })
    expect(screen.getByRole("button", { name: /reveal for 30 s/i })).not.toBeDisabled()
  })

  // GET /credentials does not return `sensitivity` (see the report), so the
  // sheet often cannot pre-check this layer. Saying the server will is honest;
  // pretending it is satisfied is not.
  it("leaves an unreported classification to the server rather than assuming one", () => {
    renderDialog({ sensitivity: null })
    expect(screen.getByLabelText(/reason/i)).toBeInTheDocument()
    expect(screen.queryByText(/can never be revealed/i)).not.toBeInTheDocument()
  })
})

describe("the offered better path", () => {
  it("puts rotation on the same screen and hands off when it is chosen", () => {
    const { onRotateInstead } = renderDialog()
    expect(screen.getByText(/already have a new value/i)).toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: /replace value instead/i }))
    expect(onRotateInstead).toHaveBeenCalled()
  })
})

describe("the result", () => {
  it("shows the value exactly once and drops the request form", async () => {
    renderDialog()
    fireEvent.change(screen.getByLabelText(/reason/i), { target: { value: GOOD_REASON } })
    fireEvent.click(screen.getByRole("button", { name: /reveal for 30 s/i }))

    expect(await screen.findByTestId("revealed-value")).toHaveTextContent("ghp_secret")
    // No second bite: the reason field and the reveal button are gone.
    expect(screen.queryByLabelText(/reason/i)).not.toBeInTheDocument()
    expect(screen.queryByRole("button", { name: /reveal for 30 s/i })).not.toBeInTheDocument()
    expect(screen.getByText(/hidden automatically after 30 seconds/i)).toBeInTheDocument()
  })

  it("takes Copied back when a second copy fails", async () => {
    const execCommand = vi.fn().mockReturnValueOnce(true).mockReturnValue(false)
    vi.stubGlobal("navigator", { ...navigator, clipboard: undefined })
    Object.defineProperty(document, "execCommand", { value: execCommand, configurable: true })
    try {
      renderDialog()
      fireEvent.change(screen.getByLabelText(/reason/i), { target: { value: GOOD_REASON } })
      fireEvent.click(screen.getByRole("button", { name: /reveal for 30 s/i }))
      fireEvent.click(await screen.findByRole("button", { name: "Copy" }))
      fireEvent.click(await screen.findByRole("button", { name: "Copied" }))
      expect(await screen.findByRole("alert")).toHaveTextContent("Could not copy the value.")
      expect(screen.getByRole("button", { name: "Copy" })).toBeInTheDocument()
      expect(screen.queryByRole("button", { name: "Copied" })).not.toBeInTheDocument()
    } finally { vi.unstubAllGlobals(); Reflect.deleteProperty(document, "execCommand") }
  })

  it("forgets the value when the dialog closes", async () => {
    const { rerender } = renderDialog()
    fireEvent.change(screen.getByLabelText(/reason/i), { target: { value: GOOD_REASON } })
    fireEvent.click(screen.getByRole("button", { name: /reveal for 30 s/i }))
    await screen.findByTestId("revealed-value")

    rerender(
      <RevealDialog
        workspaceId="ws1"
        credentialId="cred_1"
        credentialName="AWS_MAIN"
        open={false}
        onOpenChange={() => {}}
        onRotateInstead={() => {}}
      />,
    )
    rerender(
      <RevealDialog
        workspaceId="ws1"
        credentialId="cred_1"
        credentialName="AWS_MAIN"
        open
        onOpenChange={() => {}}
        onRotateInstead={() => {}}
      />,
    )

    expect(screen.queryByTestId("revealed-value")).not.toBeInTheDocument()
    expect((screen.getByLabelText(/reason/i) as HTMLTextAreaElement).value).toBe("")
  })
})

describe("refusals", () => {
  // Each layer's message names the wall that stopped you and what to do about
  // it. Flattening them all to "Forbidden" is how a user ends up asking in
  // chat instead of opening Settings.
  it("shows the server's own refusal text verbatim", async () => {
    h.apiFetch.mockResolvedValue({
      ok: false,
      status: 403,
      json: async () => ({
        error:
          "Reveal is disabled for this workspace. An OWNER must enable it in Settings → Access & Secrets first.",
      }),
    })
    renderDialog()
    fireEvent.change(screen.getByLabelText(/reason/i), { target: { value: GOOD_REASON } })
    fireEvent.click(screen.getByRole("button", { name: /reveal for 30 s/i }))

    expect(await screen.findByRole("alert")).toHaveTextContent(/an owner must enable it in settings/i)
    expect(screen.queryByTestId("revealed-value")).not.toBeInTheDocument()
  })

  it("falls back to the status code when the body carries no message", async () => {
    h.apiFetch.mockResolvedValue({ ok: false, status: 500, json: async () => ({}) })
    renderDialog()
    fireEvent.change(screen.getByLabelText(/reason/i), { target: { value: GOOD_REASON } })
    fireEvent.click(screen.getByRole("button", { name: /reveal for 30 s/i }))
    expect(await screen.findByRole("alert")).toHaveTextContent(/http 500/i)
  })

  it("says nothing was revealed when the request never lands", async () => {
    h.apiFetch.mockRejectedValue(new TypeError("offline"))
    renderDialog()
    fireEvent.change(screen.getByLabelText(/reason/i), { target: { value: GOOD_REASON } })
    fireEvent.click(screen.getByRole("button", { name: /reveal for 30 s/i }))
    expect(await screen.findByRole("alert")).toHaveTextContent(/nothing was revealed/i)
  })
})
