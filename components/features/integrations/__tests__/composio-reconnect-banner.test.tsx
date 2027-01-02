import { render, screen } from "@testing-library/react"
import { describe, expect, it, vi } from "vitest"

import { ComposioReconnectBanner } from "../tools-space"

const apps = [
  { agent_id: "a1", agent_name: "Mia", agent_slug: "mia", toolkit: "gmail", mode: "read" as const },
  { agent_id: "a1", agent_name: "Mia", agent_slug: "mia", toolkit: "slack", mode: "full" as const },
  { agent_id: "a2", agent_name: "Leo", agent_slug: "leo", toolkit: "", mode: "full" as const },
]

describe("ComposioReconnectBanner", () => {
  it("lists what each agent had and offers the key first", () => {
    render(<ComposioReconnectBanner canManage configured={false} apps={apps} onAddKey={vi.fn()} />)
    const items = screen.getAllByRole("listitem").map((li) => li.textContent)
    expect(items).toEqual(["Mia: Gmail (Read-only), Slack (Full)", "Leo: all apps"])
    expect(screen.getByRole("button", { name: /Add key/ })).toBeInTheDocument()
  })

  it("asks no key when one is saved", () => {
    render(<ComposioReconnectBanner canManage configured apps={apps} onAddKey={vi.fn()} />)
    expect(screen.queryByRole("button", { name: /Add key/ })).not.toBeInTheDocument()
  })

  it("sends other people to an admin", () => {
    render(<ComposioReconnectBanner canManage={false} configured={false} onAddKey={vi.fn()} />)
    expect(screen.getByText(/Ask an admin/)).toBeInTheDocument()
    expect(screen.queryByRole("list")).not.toBeInTheDocument()
  })
})
