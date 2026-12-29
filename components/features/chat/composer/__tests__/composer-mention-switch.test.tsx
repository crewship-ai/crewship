import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { cleanup, fireEvent, render, screen } from "@testing-library/react"

// The composer stays mounted when the person switches chats. The mention
// picker belongs to the chat it was opened in, also when the other chat's
// draft holds the very same text.
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "user-a" } } }) }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "ws-test", loading: false }) }))

import { composerDraftKey, useComposerStore } from "@/stores/composer-store"
import { ChatComposer } from "../chat-composer"

const members = [{ id: "m1", name: "Riley", slug: "riley" }, { id: "m2", name: "Rita", slug: "rita" }]
const Chat = ({ id, variant }: { id: string; variant: "desktop" | "mobile" }) => <ChatComposer agentId="agent-1" sessionId={id} agentName="Riley" variant={variant}
  isStreaming={false} connectionStatus="connected" stopGeneration={vi.fn()} ensureSession={async () => true} sendMessage={vi.fn(() => true)} mentionMembers={members as never} />
const box = () => screen.getByRole<HTMLTextAreaElement>("textbox")
const type = (value: string) => fireEvent.input(box(), { target: { value, selectionStart: value.length } })

beforeEach(() => useComposerStore.setState({ attachments: {}, pageContexts: {}, drafts: { [composerDraftKey("user-a", "two")]: "@ri" } }))
afterEach(cleanup)

it.each(["desktop", "mobile"] as const)("does not carry an open mention picker to another chat with the same draft (%s)", (variant) => {
  const view = render(<Chat id="one" variant={variant} />)
  type("@ri")
  expect(screen.getByRole("listbox")).toBeInTheDocument()
  const before = box()

  view.rerender(<Chat id="two" variant={variant} />)
  expect(box()).toBe(before)
  expect(box()).toHaveValue("@ri")
  expect(screen.queryByRole("listbox")).toBeNull()
  expect(box()).not.toHaveAttribute("aria-controls")

  // It opens here as soon as the person types here.
  type("@ril")
  expect(screen.getAllByRole("option")).toHaveLength(1)

  // Back in the first chat its draft is there, without a picker.
  view.rerender(<Chat id="one" variant={variant} />)
  expect(box()).toHaveValue("@ri")
  expect(screen.queryByRole("listbox")).toBeNull()
})
