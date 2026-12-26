import { fireEvent, render, screen, waitFor } from "@testing-library/react"
import { expect, it, vi } from "vitest"
import { V5RenameDialog } from "../thread/v5-rename-dialog"

const request = vi.hoisted(() => vi.fn())
vi.mock("@/lib/api-fetch", () => ({ apiFetch: request }))

it.each(["other", "current"])("checks the saved session name belongs to %s", async id => {
  request.mockReset().mockResolvedValueOnce(new Response(null, { status: 502 }))
    .mockResolvedValueOnce(Response.json([{ id, title: "New" }]))
  const renamed = vi.fn()
  render(<V5RenameDialog open agentId="a" workspaceId="ws" sessionId="current" currentTitle="Old" onOpenChange={vi.fn()} onRenamed={renamed} />)
  fireEvent.change(screen.getByPlaceholderText("Session name"), { target: { value: "New" } })
  fireEvent.click(screen.getByRole("button", { name: "Rename" }))
  await waitFor(() => expect(request).toHaveBeenCalledTimes(2))
  expect(request.mock.calls[1][0]).toBe("/api/v1/agents/a/chats?workspace_id=ws")
  if (id === "current") await waitFor(() => expect(renamed).toHaveBeenCalledWith("New"))
  else {
    expect(await screen.findByText(/couldn’t confirm/i)).toBeTruthy()
    expect(renamed).not.toHaveBeenCalled()
  }
})
