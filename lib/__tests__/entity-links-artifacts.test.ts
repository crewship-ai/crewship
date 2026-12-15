import { expect, it } from "vitest"
import { entityHref } from "@/lib/entity-links"
import { refHref } from "@/lib/entity-refs"
import { entityHref as panelEntityHref } from "@/components/features/pages/panels/entity-href"

// Owner, 8 Nov 2026: saved work lives only in Artifacts. No cross-link points at /pages.

it.each<[string, () => string | null, string]>([
  ["an entity link", () => entityHref({ kind: "page", slug: "q4 plan" }), "/artifacts?item=q4%20plan"],
  ["a stored page/ ref", () => refHref("page/watch"), "/artifacts?item=watch"],
  ["a panel's entity ref", () => panelEntityHref({ kind: "page", id: "weekly-report" }), "/artifacts?item=weekly-report"],
])("opens %s in Artifacts", (_name, href, expected) => {
  expect(href()).toBe(expected)
})
