import { describe, expect, it } from "vitest"
import { accessSubjects, alsoVia } from "../sharing/access-reason"
import type { AccessEntry } from "../sharing/sharing-api"

const path = (over: Partial<AccessEntry>): AccessEntry => ({ subjectType: "user", subjectId: "ada", label: "Ada", level: "read", via: "role", ...over })

describe("accessSubjects", () => {
  it("keeps the strongest way in and names the others", () => {
    const [ada, ...rest] = accessSubjects([path({}), path({ via: "folder", level: "write", folderName: "Sales" }), path({ via: "grant", level: "comment" })])
    expect(rest).toEqual([])
    expect(ada.entry).toMatchObject({ via: "folder", level: "write" })
    expect(ada.grant).toMatchObject({ via: "grant", level: "comment" })
    expect(alsoVia(ada.also)).toBe("Also: Shared directly (Comment), Workspace role (Read)")
  })

  it("prefers the direct grant at the same level, because it can be changed here", () => {
    expect(accessSubjects([path({}), path({ via: "grant" })])[0].entry.via).toBe("grant")
  })

  it("never lets a grant that is not in effect name the level", () => {
    const [ada] = accessSubjects([path({ via: "grant", level: "write", inactive: "Not a member" }), path({})])
    expect(ada.entry).toMatchObject({ via: "role", level: "read" })
    expect(ada.grant?.inactive).toBe("Not a member")
  })

  it("does not merge people the server does not name, nor a person with a crew of the same id", () => {
    expect(accessSubjects([path({ subjectId: "withheld" }), path({ subjectId: "withheld" })])).toHaveLength(2)
    expect(accessSubjects([path({}), path({ subjectType: "crew" })])).toHaveLength(2)
    expect(alsoVia([])).toBeNull()
  })
})
