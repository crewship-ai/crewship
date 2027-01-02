import { beforeEach, expect, it, vi } from "vitest"
import { fireEvent, render, screen } from "@testing-library/react"

vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "user-a" } } }) }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "ws-test", loading: false }) }))
vi.mock("../mention-autocomplete", () => ({ MentionAutocomplete: () => null }))

import { useComposerStore } from "@/stores/composer-store"
import { ChatComposer } from "../chat-composer"

beforeEach(() => { useComposerStore.setState({ attachments: {}, drafts: {}, pageContexts: {} }) })

it.each(["desktop", "mobile"] as const)("an empty box offers Stop while the message waits for the environment, a new text offers Send (%s)", (variant) => {
  const stop = vi.fn()
  const composer = (waitingForBuild: boolean) => <ChatComposer agentId="agent-1" sessionId="sess-1" agentName="Riley" variant={variant} isStreaming={false} queueWhileStreaming
    waitingForBuild={waitingForBuild} connectionStatus="connected" stopGeneration={stop} ensureSession={async () => true} sendMessage={vi.fn()} />
  const view = render(composer(true))
  fireEvent.click(screen.getByRole("button", { name: "Stop" }))
  expect(stop).toHaveBeenCalledOnce()
  fireEvent.change(screen.getByPlaceholderText("Message Riley..."), { target: { value: "One more thing" } })
  expect(screen.queryByRole("button", { name: "Stop" })).toBeNull()
  expect(screen.getByRole("button", { name: "Submit" })).toBeEnabled()
  fireEvent.change(screen.getByPlaceholderText("Message Riley..."), { target: { value: "" } })
  view.rerender(composer(false))
  expect(screen.queryByRole("button", { name: "Stop" })).toBeNull()
})
