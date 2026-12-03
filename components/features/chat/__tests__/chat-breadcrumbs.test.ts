import { describe, expect, it } from "vitest"

import { chatBreadcrumbs, chatSubbarDescription } from "../chat-breadcrumbs"

describe("chatBreadcrumbs", () => {
  it("names the crew and the agent, and links each to where it lives", () => {
    expect(chatBreadcrumbs({ name: "Riley", slug: "riley", crew: { name: "Ops", slug: "ops" } })).toEqual([
      { label: "Crews", href: "/crews" },
      { label: "Ops", href: "/crews?crew=ops" },
      { label: "Riley", href: "/crews?agent=riley" },
    ])
  })

  it("skips the crew when the agent has none", () => {
    expect(chatBreadcrumbs({ name: "Loner", slug: "loner", crew: null }).map((c) => c.label)).toEqual(["Crews", "Loner"])
  })

  it("names the Guide without linking to a crew page that hides it", () => {
    const crumbs = chatBreadcrumbs({ name: "Crewship Guide", slug: "_crewship-setup-guide", crew: { name: "Crewship Setup", slug: "_crewship-setup" } })
    expect(crumbs).toEqual([{ label: "Crews", href: "/crews" }, { label: "Crewship Setup" }, { label: "Crewship Guide" }])
    for (const c of crumbs) expect(c.label).not.toMatch(/^_|-setup-guide/)
  })

  it("is empty until the agent resolves", () => {
    expect(chatBreadcrumbs(null)).toEqual([])
  })
})

describe("chatSubbarDescription", () => {
  it("names agents and sessions, no second count of conversations", () => {
    expect(chatSubbarDescription(9, 10)).toBe("9 agents · 10 sessions")
    expect(chatSubbarDescription(9, 10)).not.toMatch(/conversation/)
  })

  it("uses the singular for one", () => {
    expect(chatSubbarDescription(1, 1)).toBe("1 agent · 1 session")
    expect(chatSubbarDescription(0, 0)).toBe("0 agents · 0 sessions")
  })
})
