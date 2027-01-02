import { expect, it } from "vitest"
import { artifactsEditHref, artifactsItemHref, artifactsRefHref } from "../artifacts-href"

it("sends every chat link to the item's own Artifacts address", () => {
  expect(artifactsItemHref("ws 1", "p/1")).toBe("/artifacts/p%2F1?workspace_id=ws+1")
  expect(artifactsItemHref(null, "p1")).toBe("/artifacts/p1")
  expect(artifactsItemHref("ws", "p1")).toBe("/artifacts/p1?workspace_id=ws")
})

it.each<[string, string | null, string, string]>([
  ["an @<id> reference", "ws 1", "@page-1", "/artifacts/page-1?workspace_id=ws+1"],
  ["a slug", "ws1", "q&a plan", "/artifacts?item=q%26a+plan&workspace_id=ws1"],
  ["a slug without a workspace", null, "brief", "/artifacts?item=brief"],
])("opens %s in Artifacts, never on /pages", (_name, workspace, reference, href) => {
  expect(artifactsRefHref(workspace, reference)).toBe(href)
})

it("opens the editor inside the item's Artifacts frame", () => {
  expect(artifactsEditHref("ws 1", "page/1")).toBe("/artifacts/page%2F1?workspace_id=ws+1&edit=1")
})
