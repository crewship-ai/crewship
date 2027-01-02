import { StrictMode } from "react"
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"
import { ConfirmHost } from "@/components/ui/confirm-host"
import { navigationAllowed } from "@/hooks/use-navigation-guard"
import { PhotoQueue } from "@/lib/pages/app-kit/photo-queue"
import { UnsentPhotos } from "../unsent-photos"

vi.mock("next/navigation", () => ({ useRouter: () => ({ push: vi.fn() }) }))
afterEach(cleanup)

it("only keeps the leave question for the same live upload queue", async () => {
  const queue = new PhotoQueue(async file => file)
  vi.spyOn(queue, "unsent").mockReturnValue(1)
  const stop = vi.spyOn(queue, "stop")
  const leave = vi.fn()
  render(<ConfirmHost />)
  const app = render(<UnsentPhotos queue={queue} />, { wrapper: StrictMode })
  act(() => { navigationAllowed(leave) })
  await screen.findByRole("alertdialog")
  app.rerender(<UnsentPhotos queue={queue} />)
  expect(screen.getByRole("alertdialog")).toBeTruthy()
  const other = new PhotoQueue(async file => file)
  vi.spyOn(other, "unsent").mockReturnValue(1)
  app.rerender(<UnsentPhotos queue={other} />)
  expect(screen.queryByRole("alertdialog")).toBeNull()
  act(() => { navigationAllowed(leave) })
  const button = await screen.findByRole("button", { name: "Leave without them" })
  await act(async () => { fireEvent.click(button); app.unmount() })
  expect(leave).not.toHaveBeenCalled()
  expect(stop).not.toHaveBeenCalled()
})
