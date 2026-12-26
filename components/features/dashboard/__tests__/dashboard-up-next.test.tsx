import { cleanup, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"
import { DashboardUpNext } from "../dashboard-overview"

afterEach(cleanup)

it("says the schedules did not load instead of that nothing is scheduled", () => {
  const onRetry = vi.fn()
  render(<DashboardUpNext schedules={[]} error="500" onRetry={onRetry} />)
  expect(screen.getByText("Could not load the schedules")).toBeInTheDocument()
  expect(screen.queryByText("Nothing scheduled.")).not.toBeInTheDocument()
  fireEvent.click(screen.getByRole("button", { name: "Retry" }))
  expect(onRetry).toHaveBeenCalledOnce()
})

it("an empty answer still says nothing is scheduled", () => {
  render(<DashboardUpNext schedules={[]} error={null} />)
  expect(screen.getByText("Nothing scheduled.")).toBeInTheDocument()
})
