import { describe, it, expect, vi } from "vitest"
import { render, screen, fireEvent, waitFor } from "@testing-library/react"
import { CreateCrewDialog } from "@/components/features/crews/create-crew-dialog"

vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn(), info: vi.fn(), warning: vi.fn() } }))

function renderSuggestDialog() {
  vi.stubGlobal("fetch", vi.fn(async () => ({ ok: true, status: 200, json: async () => ({}), text: async () => "" }) as Response))
  return render(<CreateCrewDialog workspaceId="ws_test" open onOpenChange={vi.fn()} onCreated={vi.fn()} />)
}

describe("New crew without the AI suggestion", () => {
  it("shows how the crew starts right under its name, before icon and description", () => {
    renderSuggestDialog()
    const start = screen.getByRole("radiogroup", { name: "Start with" })
    const icon = screen.getByTestId("crew-icon-picker")
    expect(start.compareDocumentPosition(icon) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
  })

  it("lets a person leave the suggestion and add the agents themselves", async () => {
    renderSuggestDialog()
    fireEvent.change(screen.getByPlaceholderText("Engineering"), { target: { value: "Testovac" } })
    fireEvent.click(screen.getByRole("button", { name: /Suggest a team/ }))
    fireEvent.click(await screen.findByRole("button", { name: /Add agents myself/ }))
    await waitFor(() => expect(screen.getByTestId("crew-start-empty")).toBeTruthy())
    const next = screen.getByRole("button", { name: /Continue/ })
    expect((next as HTMLButtonElement).disabled).toBe(false)
  })
})
