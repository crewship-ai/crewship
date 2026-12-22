import { expect, it } from "vitest"
import { mayChangeAccess } from "../sharing/access-reason"

it.each([
  ["its owner", { ownedByMe: true, private: true }, "MEMBER", true],
  ["the workspace owner, a personal one", { private: true }, "OWNER", true],
  ["an administrator", { private: false }, "ADMIN", true],
  ["an administrator, a personal one", { private: true }, "ADMIN", false],
  ["a member", { private: false }, "MEMBER", false],
  ["nobody known yet", { private: false }, null, false],
] as const)("offers Share to the people the server lets share: %s", (_who, item, role, allowed) => {
  expect(mayChangeAccess(item, role)).toBe(allowed)
})
