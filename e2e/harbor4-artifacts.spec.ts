import { test, expect, type Page } from "@playwright/test"

// Harbor 4 acceptance for Artifacts on a real server: the section opens on All
// artifacts (no Home); Kinds in the panel filter the list; a row opens its
// detail under the row (no side peek) and Open there opens the artifact; the
// open artifact is a level of the panel ("‹ Dashboards", its name, the list it
// came from) and the top bar reads Artifacts › Dashboards › name with every
// crumb a link. The spec makes two throwaway dashboards and deletes them.
// Run against a dev server:
//   PLAYWRIGHT_BASE_URL=https://crewship-devN.example E2E_EMAIL=… E2E_PASSWORD=… \
//     pnpm exec playwright test e2e/harbor4-artifacts.spec.ts --project=chromium

const PINNED = { crewship_sidebar_mode: "pinned", "crewship-appearance-sync": "0" }

async function seed(page: Page) {
  await page.addInitScript((e) => { for (const [key, v] of Object.entries(e)) localStorage.setItem(key, v) }, PINNED)
}

function watchErrors(page: Page): string[] {
  const errors: string[] = []
  page.on("console", (msg) => { if (msg.type() === "error") errors.push(msg.text()) })
  page.on("response", (res) => {
    const url = new URL(res.url())
    if (url.pathname.startsWith("/api/") && res.status() >= 500) errors.push(`${res.status()} ${url.pathname}`)
  })
  return errors
}

async function api<T = unknown>(page: Page, method: string, path: string, body?: unknown): Promise<{ status: number; json: T }> {
  return page.evaluate(
    async ({ method, path, body }) => {
      // eslint-disable-next-line no-restricted-syntax -- Browser-evaluated fixtures cannot capture the app apiFetch import.
      const res = await fetch(path, { method, headers: body ? { "Content-Type": "application/json" } : undefined, body: body ? JSON.stringify(body) : undefined })
      return { status: res.status, json: await res.json().catch(() => null) }
    },
    { method, path, body },
  ) as Promise<{ status: number; json: T }>
}

const panel = (page: Page) => page.locator("[data-slot=secondary-panel][data-panel-id=artifacts]")
const crumbs = (page: Page) => page.locator("[data-slot=sub-bar-crumb], [data-slot=frame-crumb]")

test.describe("Harbor 4 Artifacts", () => {
  test.use({ viewport: { width: 1440, height: 900 } })

  test("list → Kinds filter → detail under the row → open → panel level → crumbs back", async ({ page }) => {
    const errors = watchErrors(page)
    await seed(page)
    await page.goto("/artifacts")
    await expect(panel(page)).toBeVisible()

    const ws = (await api<{ id: string }[]>(page, "GET", "/api/v1/workspaces")).json[0].id
    const crews = (await api<{ id: string; slug: string }[]>(page, "GET", `/api/v1/crews?workspace_id=${ws}`)).json
    test.skip(!crews?.length, "environment prerequisite: no crew")
    const stamp = Date.now().toString(36)
    const made: { slug: string; id: string; name: string }[] = []
    const create = async (name: string) => {
      const slug = `h4-e2e-${stamp}-${made.length}`
      const owner = `crew/${crews[0].slug}`
      const r = await api<{ id: string }>(page, "POST", `/api/v1/pages?workspace_id=${ws}`, {
        slug, name, owner,
        panels: [{ id: "status", schema: "status.v1", title: "Status", owner, producer: "script/harbor4-e2e.sh", sla_seconds: 3600, span: 12 }],
      })
      expect(r.status, JSON.stringify(r.json)).toBeLessThan(300)
      made.push({ slug, id: r.json.id, name })
    }
    try {
      await create(`H4 e2e Alpha ${stamp}`)
      await create(`H4 e2e Beta ${stamp}`)
      const [alpha, beta] = made
      await page.reload()

      // The section opens on All artifacts: its place is selected and the path names it once.
      await expect(panel(page).getByRole("tab", { name: /All artifacts/ })).toHaveAttribute("aria-selected", "true")
      await expect(crumbs(page)).toHaveText(["All artifacts"])
      // No Home place and no side peek.
      await expect(panel(page).getByRole("tab", { name: /^Home/ })).toHaveCount(0)

      // Kinds filter the list from the panel.
      await panel(page).getByRole("button", { name: /^Dashboards/ }).click()
      await expect(page).toHaveURL(/kind=dashboard/)
      await expect(crumbs(page)).toHaveText(["Dashboards"])
      const list = page.getByRole("list", { name: "Artifacts" })
      await expect(list.getByRole("button", { name: new RegExp(alpha.name) })).toBeVisible()

      // The detail opens under the row; Open there opens the artifact.
      await list.getByRole("button", { name: new RegExp(alpha.name) }).click()
      const detail = page.getByRole("region", { name: alpha.name })
      await expect(detail).toBeVisible()
      await expect(page.getByRole("complementary", { name: "Preview" })).toHaveCount(0)
      await detail.getByRole("button", { name: /^Open$/ }).click()
      await expect(page).toHaveURL((u) => u.pathname === `/artifacts/${alpha.id}` && u.searchParams.get("kind") === "dashboard")

      // The open artifact is a level of the panel: ‹ Dashboards, its name, the list to move along.
      const level = panel(page).locator("[data-slot=artifact-level]")
      await expect(level.getByRole("heading", { name: alpha.name })).toBeVisible()
      await expect(level.getByRole("button", { name: "Back to Dashboards" })).toBeVisible()
      await expect(crumbs(page)).toHaveText(["Dashboards"])
      await expect(page.getByRole("button", { name: `${alpha.name}, artifact menu` })).toBeVisible()
      await level.getByRole("navigation", { name: "Dashboards" }).getByRole("button", { name: new RegExp(beta.name) }).click()
      await expect(page).toHaveURL((u) => u.pathname === `/artifacts/${beta.id}`)
      await expect(level.getByRole("heading", { name: beta.name })).toBeVisible()

      // The crumb leads back to the filtered list; Back returns to the artifact.
      await page.locator("[data-slot=frame-crumb]", { hasText: "Dashboards" }).click()
      await expect(page).toHaveURL((u) => u.pathname === "/artifacts" && u.searchParams.get("kind") === "dashboard")
      await page.goBack()
      await expect(page).toHaveURL((u) => u.pathname === `/artifacts/${beta.id}`)
      // ‹ in the panel does the same.
      await level.getByRole("button", { name: "Back to Dashboards" }).click()
      await expect(page).toHaveURL((u) => u.pathname === "/artifacts" && u.searchParams.get("kind") === "dashboard")
      await expect(crumbs(page)).toHaveText(["Dashboards"])

      // The section's name in the top bar opens its first list.
      await expect(page.locator("[data-slot=area-crumb-link]")).toHaveAttribute("href", "/artifacts")
      await page.locator("[data-slot=area-crumb-link]").click()
      await expect(page).toHaveURL((u) => u.pathname === "/artifacts" && !u.searchParams.has("kind"))
      await expect(crumbs(page)).toHaveText(["All artifacts"])
    } finally {
      for (const entry of made) {
        const r = await api(page, "DELETE", `/api/v1/pages/${encodeURIComponent(entry.slug)}?workspace_id=${ws}`)
        expect(r.status, `delete ${entry.slug}`).toBeLessThan(300)
      }
    }
    expect(errors, errors.join("\n")).toEqual([])
  })
})
