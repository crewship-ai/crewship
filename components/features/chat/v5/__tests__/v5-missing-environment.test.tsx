import { cleanup, fireEvent, render, screen } from "@testing-library/react"
import { beforeEach, describe, expect, it, vi } from "vitest"
import type { ChatTurn } from "@/hooks/use-chat"

let role = "OWNER"
let cachedImage = "sha256:gone"
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "w1", role }) }))
vi.mock("@/hooks/use-provisioning-status", () => ({
  useProvisioningStatus: () => ({ detail: [{ id: "crew-1", slug: "operations", name: "Operations", status: "completed", featureIds: [], cachedImage }], acknowledge: vi.fn() }),
}))
vi.mock("../thread/v5-turn-actions", () => ({ V5TurnActions: () => <button type="button">Answer again</button> }))

import { V5Turn } from "../thread/v5-turn"

const at = new Date("2026-12-24T10:00:00Z")
const words = "Your message was saved but did not run: this crew's environment is missing from the server."
const metadata = { crew_id: "crew-1", crew_slug: "operations", status: "failed", reason: "environment_missing", missing_image: "sha256:gone", message_id: "m1", not_run_reason: "provision_failed" }
const base = { isLast: true, agentId: "a1", chatId: "c1", workspaceId: "w1", executionProfile: "trusted" as const, onCopy: async () => true, onAnswerAgain: vi.fn() }
const system = (id: string, type: "error" | "crew_provisioning", own?: object, part?: object) => ({
  id, role: "system", timestamp: at, isStreaming: false, metadata: own, parts: [{ id: "p", type, content: words, timestamp: at, metadata: part }],
} as unknown as ChatTurn)

describe("a missing crew environment in the main chat", () => {
  beforeEach(() => { cleanup(); role = "OWNER"; cachedImage = "sha256:gone" })

  it("shows one card with the rebuild, and Send again on the saved message", () => {
    const run = vi.fn()
    const { container } = render(<>
      <V5Turn {...base} isLast={false} turn={system("live", "crew_provisioning", undefined, metadata)} />
      <V5Turn {...base} sendAgain={{ run }} turn={system("notrun-m1", "error", metadata)} />
    </>)
    expect(screen.getAllByText("The environment of Operations is missing")).toHaveLength(1)
    expect(screen.getByRole("button", { name: "Rebuild environment" })).toBeTruthy()
    expect(container.textContent).not.toContain(words)
    fireEvent.click(screen.getByRole("button", { name: "Send again" }))
    expect(run).toHaveBeenCalledOnce()
  })

  it("tells a member whom to ask and shows no rebuild", () => {
    role = "MEMBER"
    render(<V5Turn {...base} sendAgain={{ run: vi.fn() }} turn={system("notrun-m1", "error", metadata)} />)
    expect(screen.getByText(/Ask a workspace owner, admin or manager to rebuild it/)).toBeTruthy()
    expect(screen.queryByRole("button", { name: "Rebuild environment" })).toBeNull()
  })

  it("shows the card on its own when the server saved nothing", () => {
    const unsaved = { crew_id: "crew-1", status: "failed", reason: "environment_missing" }
    render(<V5Turn {...base} turn={system("live", "crew_provisioning", undefined, unsaved)} />)
    expect(screen.getByRole("button", { name: "Rebuild environment" })).toBeTruthy()
  })

  // After a reload only the saved note is left, with what the server stored on it.
  const stored = { reason: "environment_missing", crew_id: "crew-1", crew_slug: "operations", missing_image: "sha256:gone" }

  it("still offers the rebuild after a reload", () => {
    render(<V5Turn {...base} sendAgain={{ run: vi.fn() }} turn={system("notrun-m1", "error", stored)} />)
    expect(screen.getByRole("button", { name: "Rebuild environment" })).toBeTruthy()
  })

  it("says the workspace is ready once the crew was rebuilt elsewhere", () => {
    cachedImage = "sha256:new"
    render(<V5Turn {...base} sendAgain={{ run: vi.fn() }} turn={system("notrun-m1", "error", stored)} />)
    expect(screen.getByText("Workspace ready — send your message again")).toBeTruthy()
    expect(screen.queryByRole("button", { name: "Rebuild environment" })).toBeNull()
    expect(screen.getByRole("button", { name: "Send again" })).toBeTruthy()
  })

  it("keeps an older note a sentence", () => {
    render(<V5Turn {...base} turn={system("notrun-m1", "error", stored)} />)
    expect(screen.getByRole("alert")).toHaveTextContent(words)
    expect(screen.queryByRole("button", { name: "Rebuild environment" })).toBeNull()
  })
})
