/** The notice for rules that wait for a person — docs/specs/pages.md §7.1d. */
import { afterEach, describe, expect, it, vi } from "vitest"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"

import { PageRulesOnHold, PageRulesWaiting, rulesStillOnHold } from "@/components/features/pages/page-rules-on-hold"
import type { PageRuleOnHoldWire } from "@/lib/pages/editor-contract"

const WAKE: PageRuleOnHoldWire = {
  panel: "sluzby",
  panel_title: "Services",
  rule: "wake",
  hash: "h1",
  effect: "Creates an issue for crew/devops when this is true: value > 1.",
  reason: "nobody approved it",
  can_approve: true,
  who_can_approve: "someone who can create issues",
}
const PUBLIC: PageRuleOnHoldWire = {
  ...WAKE,
  panel: "memory",
  panel_title: undefined,
  rule: "public",
  hash: "h2",
  effect: "Shows this panel's data to anyone who has a public link to the page.",
  can_approve: false,
  who_can_approve: "the page's owner or a workspace admin",
}

function mount(rules: PageRuleOnHoldWire[] | undefined, status = 200, body: unknown = {}) {
  const sent: Array<{ url: string; method?: string; body: unknown }> = []
  vi.stubGlobal("fetch", vi.fn(async (url: string, init?: RequestInit) => {
    sent.push({ url: String(url), method: init?.method, body: JSON.parse(String(init?.body)) })
    return new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } })
  }))
  const client = new QueryClient()
  const invalidated = vi.spyOn(client, "invalidateQueries")
  render(
    <QueryClientProvider client={client}>
      <PageRulesOnHold workspaceId="ws-1" slug="fleet" rules={rules} />
    </QueryClientProvider>,
  )
  return { sent, invalidated }
}

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

describe("<PageRulesOnHold>", () => {
  it("is absent when no rule waits", () => {
    mount(undefined)
    expect(screen.queryByRole("region")).toBeNull()
  })

  it("lists each rule and gives a button only to someone who may set it", () => {
    mount([WAKE, PUBLIC])
    const [wake, shown] = screen.getAllByRole("listitem")
    expect(wake.textContent).toContain("Services")
    expect(wake.textContent).toContain(WAKE.effect)
    expect(wake.textContent).toContain("nobody approved it")
    expect(wake.textContent).toContain("it will act with your rights")
    expect(shown.textContent).toContain("memory")
    expect(shown.textContent).toContain("It can be allowed by the page's owner or a workspace admin.")
    expect(screen.getAllByRole("button")).toHaveLength(1)
  })

  it("names exactly the rule that was allowed and saves nothing else", async () => {
    const { sent, invalidated } = mount([WAKE, { ...PUBLIC, can_approve: true }])
    fireEvent.click(screen.getByRole("button", { name: /^Allow: Services/ }))
    await waitFor(() => expect(invalidated).toHaveBeenCalled())
    expect(sent).toHaveLength(1)
    expect(sent[0].method).toBe("PATCH")
    expect(sent[0].url).toContain("/api/v1/pages/fleet?workspace_id=ws-1")
    expect(sent[0].body).toEqual({ approve_rules: [{ panel: "sluzby", rule: "wake", hash: "h1" }] })
  })

  it("shows the server's sentence when the rule has changed", async () => {
    const { invalidated } = mount([WAKE], 409, { error: "The rule has changed. Nothing was saved." })
    fireEvent.click(screen.getByRole("button", { name: /^Allow/ }))
    expect((await screen.findByRole("alert")).textContent).toContain("Nothing was saved.")
    expect(invalidated).not.toHaveBeenCalled()
  })
})

describe("a list the server could not read", () => {
  it("is not shown as no rules on hold", () => {
    render(
      <QueryClientProvider client={new QueryClient()}>
        <PageRulesOnHold workspaceId="ws-1" slug="fleet" rules={undefined} unavailable />
      </QueryClientProvider>,
    )
    expect(screen.getByRole("status").textContent).toContain("could not be loaded")
    expect(rulesStillOnHold({ rules_on_hold_unavailable: true })).toContain("could not be loaded")
  })
})

describe("<PageRulesWaiting>", () => {
  it("is absent for a page without waiting rules and for a reader", () => {
    render(<><PageRulesWaiting page={null} /><PageRulesWaiting page={{ slug: "fleet" }} /><PageRulesWaiting page={{ slug: "fleet", rules_on_hold: [] }} /></>)
    expect(screen.queryByRole("status")).toBeNull()
  })

  it("links to the editor", () => {
    render(<PageRulesWaiting page={{ slug: "fleet", rules_on_hold: [WAKE, PUBLIC] }} />)
    expect(screen.getByRole("status").textContent).toContain("2 rules on this page are waiting to be allowed.")
    expect(screen.getByRole("link", { name: "Review rules" }).getAttribute("href")).toBe("/pages/fleet?mode=edit")
  })

  it("opens the editor in place when it can, also when the list is missing", () => {
    const open = vi.fn()
    render(<PageRulesWaiting page={{ slug: "fleet", rules_on_hold_unavailable: true }} onOpen={open} />)
    expect(screen.getByRole("status").textContent).toContain("could not be loaded")
    fireEvent.click(screen.getByRole("button", { name: "Review rules" }))
    expect(open).toHaveBeenCalledOnce()
  })
})

describe("rulesStillOnHold", () => {
  it("speaks only when a rule still waits", () => {
    expect(rulesStillOnHold(undefined)).toBeNull()
    expect(rulesStillOnHold({ rules_on_hold: [] })).toBeNull()
    expect(rulesStillOnHold({ rules_on_hold: [WAKE, PUBLIC] })).toBe("Saving did not allow the 2 rules that are on hold.")
  })
})
