import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"

const read = vi.hoisted(() => vi.fn())
vi.mock("@/components/features/chat/artifact-context/projects/client", async original => ({ ...await original<object>(), fetchArtifactProject: read }))

import { SharedArtifactPreview } from "@/components/features/artifacts-library/shared-artifact-preview"

afterEach(cleanup)

it("lets a guest of a short address try a failed page again", async () => {
  read.mockRejectedValue(new Error("offline"))
  render(<SharedArtifactPreview workspaceId="w" id="p1" name="sales" version={2} onDenied={() => {}} full />)
  fireEvent.click(await screen.findByRole("button", { name: "Try again" }))
  await waitFor(() => expect(read).toHaveBeenCalledTimes(2))
})
