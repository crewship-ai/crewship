import { test, expect, type Page } from "@playwright/test"

// Harbor 4 acceptance for Issues on a real server (round 79, issvar.js): a
// row opens the issue's page directly (no side peek); on the page the panel
// is the issue's own level — "‹ Issues" with the status mark and the issue's
// title (round 83: a place is named by its name, never its code), the path of
// its ancestors, sub-issues with done/total, Blocked by / Blocks / Related,
// Also in <project> and Move — and the top bar reads Issues › … › title with
// every crumb a link. The ID is said once, above the title in the content. The spec makes its own throwaway issues (a parent, a sub-issue and
// a blocker) and deletes them at the end.
// Run against a dev server:
//   PLAYWRIGHT_BASE_URL=https://crewship-devN.example E2E_EMAIL=… E2E_PASSWORD=… \
//     pnpm exec playwright test e2e/harbor4/issues.spec.ts --project=chromium

const PINNED = { crewship_sidebar_mode: "pinned", "crewship-appearance-sync": "0" }
const VIEW_MODE = "orchestration.issues.viewMode"

async function seed(page: Page) {
  await page.addInitScript(
    ({ e, k }) => {
      for (const [key, v] of Object.entries(e)) localStorage.setItem(key, v)
      localStorage.setItem(`crewship.pref.${k}`, JSON.stringify("list"))
    },
    { e: PINNED, k: VIEW_MODE },
  )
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

/** A JSON call from inside the signed-in page (its cookies, its origin). */
async function api<T = unknown>(page: Page, method: string, path: string, body?: unknown): Promise<{ status: number; json: T }> {
  return page.evaluate(
    async ({ method, path, body }) => {
      const res = await fetch(path, {
        method,
        headers: body ? { "Content-Type": "application/json" } : undefined,
        body: body ? JSON.stringify(body) : undefined,
      })
      return { status: res.status, json: await res.json().catch(() => null) }
    },
    { method, path, body },
  ) as Promise<{ status: number; json: T }>
}

const panel = (page: Page) => page.locator("[data-slot=secondary-panel][data-panel-id=issues]")
const crumbs = (page: Page) => page.locator("[data-slot=sub-bar-crumb]")

type Made = { id: string; identifier: string }

test.describe("Harbor 4 Issues", () => {
  test.use({ viewport: { width: 1440, height: 900 } })

  test("list → issue page → the issue's level in the panel → crumbs back", async ({ page }) => {
    const errors = watchErrors(page)
    await seed(page)
    await page.goto("/issues")
    await expect(panel(page)).toBeVisible()

    // Throwaway data: a parent, its sub-issue and an issue that blocks the parent.
    const ws = (await api<{ id: string }[]>(page, "GET", "/api/v1/workspaces")).json[0].id
    const crews = (await api<{ id: string }[]>(page, "GET", `/api/v1/crews?workspace_id=${ws}`)).json
    test.skip(!crews?.length, "environment prerequisite: no crew")
    const crew = crews[0].id
    const q = `workspace_id=${encodeURIComponent(ws)}`
    const stamp = Date.now().toString(36)
    const made: Made[] = []
    const create = async (body: Record<string, unknown>) => {
      const r = await api<Made>(page, "POST", `/api/v1/crews/${crew}/issues?${q}`, body)
      expect(r.status, JSON.stringify(r.json)).toBeLessThan(300)
      made.push(r.json)
      return r.json
    }
    try {
      const parent = await create({ title: `E2E H4 parent ${stamp}` })
      const child = await create({ title: `E2E H4 sub ${stamp}`, parent_issue_id: parent.id })
      const blocker = await create({ title: `E2E H4 blocker ${stamp}` })
      const rel = await api(page, "POST", `/api/v1/crews/${crew}/issues/${parent.identifier}/relations?${q}`, {
        target_identifier: blocker.identifier,
        relation_type: "blocked_by",
      })
      expect(rel.status, JSON.stringify(rel.json)).toBeLessThan(300)

      // The list: a click on the row opens the page directly; no peek.
      await page.reload()
      const row = page.locator("[data-slot=issue-row]").filter({ hasText: `E2E H4 parent ${stamp}` }).first()
      await expect(row).toBeVisible({ timeout: 15_000 })
      await row.locator("button").last().click()
      await expect(page).toHaveURL(new RegExp(`/issues/${parent.identifier}\\?`))
      await expect(page.locator("[data-slot=peek]")).toHaveCount(0)

      // Top bar: Issues › title. The area crumb is a link to the list.
      await expect(crumbs(page).last()).toHaveText(`E2E H4 parent ${stamp}`)

      // Panel: the issue's level, named by its title (the panel heading is an h2).
      const p = panel(page)
      await expect(p.getByRole("heading", { level: 2, name: `E2E H4 parent ${stamp}` })).toBeVisible()
      await expect(p.getByRole("heading", { level: 2, name: parent.identifier })).toHaveCount(0)
      await expect(p.getByRole("button", { name: "Back to Issues" })).toBeVisible()
      // The path lists only ancestors: the issue itself is the header.
      await expect(p.getByRole("group", { name: "Path" })).not.toContainText(`E2E H4 parent ${stamp}`)
      const subs = p.getByRole("group", { name: "Sub-issues" })
      await expect(subs).toContainText(`E2E H4 sub ${stamp}`)
      await expect(p.getByText("0/1")).toBeVisible()
      await expect(p.getByRole("group", { name: "Blocked by" })).toContainText(`E2E H4 blocker ${stamp}`)
      // The Issues views are not repeated on an issue's page.
      await expect(p.getByText("Saved views")).toHaveCount(0)

      // A sub-issue opens its own page; its path goes through the parent.
      await subs.getByText(`E2E H4 sub ${stamp}`).click()
      await expect(page).toHaveURL(new RegExp(`/issues/${child.identifier}`))
      await expect(crumbs(page).last()).toHaveText(`E2E H4 sub ${stamp}`)
      const parentCrumb = crumbs(page).filter({ hasText: `E2E H4 parent ${stamp}` })
      await expect(parentCrumb).toHaveCount(1)
      await expect(panel(page).getByRole("group", { name: "Path" })).toContainText(`E2E H4 parent ${stamp}`)

      // Crumb back to the parent, then ‹ Issues back to the list.
      await parentCrumb.click()
      await expect(page).toHaveURL(new RegExp(`/issues/${parent.identifier}`))
      await panel(page).getByRole("button", { name: "Back to Issues" }).click()
      await expect(page).toHaveURL(/\/issues(\?|$)/)
      await expect(page.locator("[data-slot=issue-row]").first()).toBeVisible()

      // An old ?issue= link (it opened the peek) opens the page now.
      await page.goto(`/issues?issue=${blocker.identifier}`)
      await expect(page).toHaveURL(new RegExp(`/issues/${blocker.identifier}`))
      await expect(panel(page).getByRole("group", { name: "Blocks" })).toContainText(`E2E H4 parent ${stamp}`)
    } finally {
      for (const m of [...made].reverse()) {
        const r = await api(page, "DELETE", `/api/v1/crews/${crew}/issues/${m.identifier}?${q}`)
        expect.soft(r.status, `delete ${m.identifier}`).toBeLessThan(300)
      }
    }
    expect(errors).toEqual([])
  })
})
