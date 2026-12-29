import { test, expect, type Page } from "@playwright/test"

// #5129: one address per artifact, /artifacts/<immutable page ID>. An old
// /pages/<slug> link from a chat, a notification or an e-mail resolves the
// slug with one page read and replaces itself with that address, so Back does
// not return to it. Every /api request is answered here; the spec needs only
// the static export (served by e2e/serve-restricted-ui.mjs).

const WORKSPACE = { id: "ws-a", name: "Alpha", slug: "alpha", currentUserRole: "OWNER" }
const PAGE = { id: "page-brief", slug: "q4-brief", name: "Q4 brief", owner: "user/u-t", reach: ["owner"], updated_at: "2026-11-08T08:00:00Z" }

async function trustedSession(page: Page, reads: string[]) {
  await page.route("**/api/**", async (route) => {
    const url = new URL(route.request().url())
    const path = url.pathname
    let body: unknown = []
    if (path === "/api/auth/session") body = { user: { id: "u-t", name: "Tom", email: "tom@example.test" }, expires: "2099-01-01T00:00:00Z" }
    else if (path === "/api/auth/csrf") body = { csrfToken: "t" }
    else if (path === "/api/v1/workspaces") body = [WORKSPACE]
    else if (path === "/api/v1/pages") body = [PAGE]
    else if (path === `/api/v1/pages/${PAGE.slug}` || path === `/api/v1/pages/%40${PAGE.id}` || path === `/api/v1/pages/@${PAGE.id}`) {
      reads.push(`${path}?${url.searchParams}`)
      body = PAGE
    } else if (path.startsWith("/api/v1/artifact-addresses/")) {
      // A segment that is not an ID may be a short address; here none is, so the server answers 404 and the slug is read as before.
      return route.fulfill({ status: 404, contentType: "application/json", body: JSON.stringify({ error: "artifact not found" }) })
    } else if (path.startsWith("/api/v1/")) body = {}
    await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(body) })
  })
}

for (const [name, link] of [
  ["a slug link", `/pages/${PAGE.slug}?workspace_id=${WORKSPACE.id}`],
  ["a slug link without its workspace", `/pages/${PAGE.slug}`],
  ["an @<id> link", `/pages/%40${PAGE.id}?workspace_id=${WORKSPACE.id}`],
  ["a reference link", `/pages?ref=${PAGE.id}&workspace_id=${WORKSPACE.id}`],
] as const) {
  test(`${name} ends on the artifact's one address`, async ({ page }) => {
    const reads: string[] = []
    await trustedSession(page, reads)
    await page.goto("/routines")
    await page.goto(link)
    await page.waitForURL(url => url.pathname === `/artifacts/${PAGE.id}`, { timeout: 20_000 })
    expect(new URL(page.url()).searchParams.get("workspace_id")).toBe(WORKSPACE.id)
    expect(reads.length).toBeGreaterThan(0)
    // Replaced, not pushed: Back returns to where the person was before the link.
    await page.goBack()
    await page.waitForURL(url => url.pathname === "/routines", { timeout: 10_000 })
  })
}

// G04 (#5240): the old Artifacts forms. `/artifacts/<slug>` resolves inside the
// person's own catalog; `/artifacts/@<id>` moves by address alone.
for (const [name, link, kept] of [
  ["an /artifacts/<slug> link", `/artifacts/${PAGE.slug}?workspace_id=${WORKSPACE.id}&ref=chat`, { ref: "chat" }],
  ["an /artifacts/@<id> link", `/artifacts/%40${PAGE.id}?workspace_id=${WORKSPACE.id}&version=2`, { version: "2" }],
] as const) {
  test(`${name} ends on the artifact's one address`, async ({ page }) => {
    await trustedSession(page, [])
    await page.goto("/routines")
    await page.goto(link)
    await page.waitForURL(url => url.pathname === `/artifacts/${PAGE.id}`, { timeout: 20_000 })
    const params = new URL(page.url()).searchParams
    expect(params.get("workspace_id")).toBe(WORKSPACE.id)
    for (const [key, value] of Object.entries(kept)) expect(params.get(key)).toBe(value)
    await page.goBack()
    await page.waitForURL(url => url.pathname === "/routines", { timeout: 10_000 })
  })
}

test("an /artifacts/<slug> outside the catalog answers like one that does not exist", async ({ page }) => {
  const probes: string[] = []
  await trustedSession(page, [])
  // The server answers 404 alike for a page that is missing and one that is not the caller's.
  await page.route("**/api/v1/pages/%40*", async route => { probes.push(new URL(route.request().url()).pathname); await route.fulfill({ status: 404, contentType: "application/json", body: JSON.stringify({ error: "not found" }) }) })
  for (const slug of ["someone-elses-doc", "never-existed"]) {
    await page.goto(`/artifacts/${slug}?workspace_id=${WORKSPACE.id}`)
    await expect(page.getByText("This artifact doesn’t exist")).toBeVisible({ timeout: 20_000 })
    expect(new URL(page.url()).pathname).toBe(`/artifacts/${slug}`)
  }
  expect([...new Set(probes)]).toEqual(["/api/v1/pages/%40someone-elses-doc", "/api/v1/pages/%40never-existed"])
})

test("the public share address is not touched", async ({ page }) => {
  await page.clock.install()
  await trustedSession(page, [])
  await Promise.all([
    page.waitForResponse(response => new URL(response.url()).pathname === "/api/v1/public/pages/_"),
    page.goto("/p/_"),
  ])
  await page.clock.runFor(1_000)
  expect(new URL(page.url()).pathname).toMatch(/^\/p\//)
})
