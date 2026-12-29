import { describe, expect, it } from "vitest"
import { chatAskHref } from "../artifact-detail"
import { askAdvice } from "../ask-advice"

describe("asking an agent about an artifact", () => {
  it("always addresses a new chat with the chosen agent", () => {
    const url = new URL(chatAskHref("ws-1", "header app", { version: 3, agentSlug: "riley", draftKey: "k-1" }), "http://x")
    expect(url.pathname).toBe("/chat/riley")
    expect(Object.fromEntries(url.searchParams)).toEqual({ new: "1", workspace_id: "ws-1", page: "header app", version: "3", ask: "k-1" })
    expect(chatAskHref("ws-1", "doc")).toBe("/chat?new=1&workspace_id=ws-1&page=doc")
  })

  it("reads the server's agents, or its reason in words", () => {
    expect(askAdvice({ ask: { agents: [{ id: "a", slug: "riley", name: "Riley" }] } })).toEqual({ agents: [{ slug: "riley", name: "Riley" }], refusal: null })
    expect(askAdvice({ ask: { agents: [], reason: "agent_access_off" } }).refusal).toMatch(/turned off in this workspace/)
    expect(askAdvice({ ask: { agents: [], reason: "personal_only" } }).refusal).toBe("None of your agents has access to this document. Its owner can give one access in Share.")
    expect(askAdvice({ ask: { agents: [], reason: "new_reason" } }).refusal).toMatch(/No agent can read/)
    expect(() => askAdvice({ paths: ["owner"] })).toThrow()
  })
})
