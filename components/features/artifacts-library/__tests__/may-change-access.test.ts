import { expect, it } from "vitest"
import { toPageView } from "@/hooks/use-pages"
import { libraryItems } from "../library-items"
import { mayChangeAccess } from "../sharing/access-reason"

it.each([
  ["its owner", { ownedByMe: true, private: true }, "MEMBER", true],
  ["the workspace owner, a personal one", { private: true }, "OWNER", true],
  ["an administrator", { private: false }, "ADMIN", true],
  ["an administrator, a personal one", { private: true }, "ADMIN", false],
  ["a member of the crew that owns it", { ownedByMyCrew: true, private: false }, "MEMBER", true],
  ["a member", { private: false }, "MEMBER", false],
  ["nobody known yet", { private: false }, null, false],
] as const)("offers Share to the people the server lets share: %s", (_who, item, role, allowed) => {
  expect(mayChangeAccess(item, role)).toBe(allowed)
})

it.each([
  ["the crew that owns it", "crew/ops", ["crew:ops"], true],
  ["a crew that owns only a panel", "crew/ops", ["panel_crew:sales"], false],
  ["another crew than the owner", "crew/ops", ["crew:sales"], false],
  ["a crew it was shared with", "user/u2", ["crew_shared", "grant"], false],
] as const)("counts a crew as the owner only by the server's own record: %s", (_who, owner, reach, allowed) => {
  const [item] = libraryItems([toPageView({ id: "p1", slug: "plan", name: "Plan", owner, reach: [...reach] } as unknown as Parameters<typeof toPageView>[0])])
  expect(mayChangeAccess(item, "MEMBER")).toBe(allowed)
})
