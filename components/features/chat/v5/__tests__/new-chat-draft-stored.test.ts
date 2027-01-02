import { beforeEach, describe, expect, it } from "vitest"
import { readNewChatDraft, writeNewChatDraft, type NewChatDraft } from "../new-chat/new-chat-draft"

const draft: NewChatDraft = {
  text: "Water the garden", recipient: "channel", agentId: null, fileNames: ["plan.pdf"], attempt: null, roomAttempt: null,
  room: { personId: "", members: ["u2"], channelName: "garden", visibility: "private", channelAgents: ["a1"], channelMembers: ["u2"] },
}

describe("what the New chat page keeps in the tab", () => {
  beforeEach(() => sessionStorage.clear())

  it.each(["agent", "person", "group", "channel"])("keeps a message for the %s choice", (recipient) => {
    writeNewChatDraft("k", { ...draft, recipient })
    expect(readNewChatDraft("k")).toEqual({ ...draft, recipient })
  })

  it("keeps no field and no choice the page does not know", () => {
    writeNewChatDraft("k", { ...draft, recipient: "90", extra: "not for storage" } as NewChatDraft)
    const kept = JSON.parse(sessionStorage.getItem("k") ?? "null")
    expect(kept.recipient).toBe("agent")
    expect(Object.keys(kept).sort()).toEqual(Object.keys(draft).sort())
  })
})
