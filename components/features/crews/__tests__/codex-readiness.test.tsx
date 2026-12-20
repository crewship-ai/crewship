import { act, cleanup, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"
import { RuntimeSection } from "../agent-canvas-tabs/runtime-section"
import type { AgentRecord } from "../agent-canvas-tabs/types"
import { apiFetch } from "@/lib/api-fetch"
import { CodexReadinessNotice, useCodexReadiness } from "../codex-readiness"

vi.mock("@/lib/api-fetch", () => ({ apiFetch: vi.fn() }))

function View({ crew = "one", adapter = "CODEX_CLI", profile = "FULL" }) {
  const report = useCodexReadiness("ws", crew, adapter, profile, "a")
  return <CodexReadinessNotice report={report} />
}

afterEach(() => {
  cleanup()
  vi.resetAllMocks()
})

it("skips other adapters and read-only Codex", () => {
  const { rerender } = render(<View adapter="CLAUDE_CODE" />)
  rerender(<View profile="MINIMAL" />)
  expect(apiFetch).not.toHaveBeenCalled()
  expect(screen.queryByRole("status")).toBeNull()
})

it("never reuses verified evidence across crews or after closing", async () => {
  const reply = (state: string) => new Response(JSON.stringify({ codex_readiness: { agent_id: "a", state, path: "nested" } }))
  vi.mocked(apiFetch).mockResolvedValueOnce(reply("shell_verified")).mockResolvedValueOnce(reply("offline_startup")).mockResolvedValueOnce(reply("blocked"))
  const { rerender } = render(<View />)
  await screen.findByText(/verified on this runtime/)
  rerender(<View crew="" />)
  rerender(<View />)
  expect(screen.queryByText(/verified on this runtime/)).toBeNull()
  await screen.findByText(/started offline. Shell unverified/)
  rerender(<View crew="two" />)
  expect(screen.queryByText(/started offline/)).toBeNull()
  await screen.findByText(/shell blocked/)
})

vi.mock("../model-library-picker", () => ({
  getCompatibleAdapters: () => [],
  ModelLibraryPicker: ({ onPick }: { onPick: (patch: Record<string, string>) => void }) =>
    <button onClick={() => onPick({ cli_adapter: "CODEX_CLI", llm_model: "example" })}>Pick Codex</button>,
}))

it("previews a blocked model change without patching the agent", async () => {
  vi.mocked(apiFetch).mockResolvedValueOnce(new Response(JSON.stringify({
    codex_readiness: { state: "blocked", path: "outer", reasons: ["Launcher mount missing"] },
  })))
  const patch = vi.fn()
  const agent = { id: "agent", workspace_id: "ws", crew_id: "crew", cli_adapter: "CLAUDE_CODE", tool_profile: "FULL" } as AgentRecord
  render(<RuntimeSection agent={agent} safePatch={patch} customModelOpen={false}
    setCustomModelOpen={vi.fn()} customModelDraft="" setCustomModelDraft={vi.fn()} />)
  fireEvent.click(screen.getByText("Pick Codex"))
  await screen.findByText("Launcher mount missing")
  fireEvent.click(screen.getByText("Switch to Codex"))
  expect(patch).not.toHaveBeenCalled()
  fireEvent.click(screen.getByText("Cancel"))
  expect(screen.queryByRole("status")).toBeNull()
})

it("does not display another agent's shell observation", async () => {
  vi.mocked(apiFetch).mockResolvedValueOnce(new Response(JSON.stringify({
    codex_readiness: { state: "shell_verified", agent_id: "b", path: "nested" },
  })))
  render(<View />)
  await act(async () => { await Promise.resolve() })
  expect(apiFetch).toHaveBeenCalledWith(expect.stringContaining("codex_agent=a"), expect.anything())
  expect(screen.queryByText(/verified on this runtime/)).toBeNull()
  expect(screen.getByText(/Codex shell unverified/)).toBeTruthy()
})
