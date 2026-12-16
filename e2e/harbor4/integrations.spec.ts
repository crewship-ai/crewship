import { test, expect, type Page } from "@playwright/test"

// Harbor 4 acceptance for Integrations on a real server: /integrations opens a
// space's first list (no home page), the rows are quiet rows whose detail
// opens under the row with the main actions, the open channel / webhook is a
// panel level ("‹ <list>", its sections, the list's other rows), every crumb
// is a working link and no page repeats the path as a visible heading.
//
// Throwaway data: one webhook to https://example.com/h4-e2e-…, made through
// the API and removed at the end (leftovers of an interrupted run go first).
// No test is sent and no secret is shown: a webhook's signing secret is never
// rendered. (An email channel needs the instance's mail settings, and a chat
// channel's row is named by its service, so the webhook is the one object
// whose row can be told apart on a shared server.)
// Run against a dev server:
//   PLAYWRIGHT_BASE_URL=https://crewship-devN.example E2E_EMAIL=… E2E_PASSWORD=… \
//     pnpm exec playwright test e2e/harbor4/integrations.spec.ts --project=chromium
// E2E_SHOTS=<dir> also saves screenshots of each step there.

const PINNED = { crewship_sidebar_mode: "pinned", "crewship-appearance-sync": "0" }
const SHOTS = process.env.E2E_SHOTS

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

const panel = (page: Page) => page.locator("[data-slot=secondary-panel][data-panel-id=integrations]")
const crumbs = (page: Page) => page.locator("[data-slot=sub-bar-crumb]")
const rowNamed = (page: Page, name: string) => page.locator("[data-slot=quiet-row]").filter({ has: page.getByRole("button", { name: new RegExp(name.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")) }) })

/** h1s a person can see (an sr-only heading is a 1 px box for screen readers). */
async function seenH1(page: Page): Promise<string[]> {
  return page.evaluate(() =>
    [...document.querySelectorAll("h1")].filter((h) => { const r = h.getBoundingClientRect(); return r.width > 2 && r.height > 2 }).map((h) => h.textContent ?? ""),
  )
}

async function shot(page: Page, name: string) {
  if (!SHOTS) return
  // Panel rows animate their selection; let it settle so the picture shows the state.
  await page.waitForTimeout(400)
  await page.screenshot({ path: `${SHOTS}/${name}.png` })
}

type Channel = { id: string; to?: string; url?: string }

async function withWebhook(page: Page, run: (hook: string) => Promise<void>) {
  const ws = (await api<{ id: string }[]>(page, "GET", "/api/v1/workspaces")).json[0].id
  const list = async () => (await api<{ channels: Channel[] }>(page, "GET", `/api/v1/notification-channels?workspace_id=${ws}`)).json?.channels ?? []
  for (const c of (await list()).filter((c) => `${c.to ?? ""}${c.url ?? ""}`.includes("h4-e2e-"))) {
    await api(page, "DELETE", `/api/v1/notification-channels/${c.id}?workspace_id=${ws}`)
  }
  const stamp = Date.now().toString(36)
  const made: string[] = []
  const create = async (body: Record<string, unknown>) => {
    const r = await api<{ id?: string; channel?: { id: string }; error?: string; detail?: string }>(page, "POST", `/api/v1/notification-channels?workspace_id=${ws}`, body)
    // The answer of a refused create names the reason (it never carries a secret).
    expect(r.status, `${r.status} ${r.json?.error ?? ""} ${r.json?.detail ?? ""}`).toBeLessThan(300)
    const id = r.json.id ?? r.json.channel?.id
    if (id) made.push(id)
  }
  try {
    const hook = `https://example.com/h4-e2e-${stamp}`
    await create({ type: "webhook", url: hook })
    // Ids from the list too, in case the create answer did not carry one.
    for (const c of (await list()).filter((c) => `${c.to ?? ""}${c.url ?? ""}`.includes(`h4-e2e-${stamp}`))) if (!made.includes(c.id)) made.push(c.id)
    await run(hook.replace(/^https?:\/\//, ""))
  } finally {
    for (const id of made) {
      const r = await api(page, "DELETE", `/api/v1/notification-channels/${id}?workspace_id=${ws}`)
      expect(r.status).toBeLessThan(300)
    }
  }
}

test.describe("Harbor 4 Integrations", () => {
  test.setTimeout(120_000)

  test("desktop: first list → detail under the row → webhook as a panel level → sections → crumbs and ‹ back", async ({ page }) => {
    await page.setViewportSize({ width: 1440, height: 900 })
    const errors = watchErrors(page)
    await seed(page)
    await page.goto("/integrations?space=tools")
    await expect(panel(page)).toBeVisible()

    // Tools: the first list (no home page), the path says the space, no visible h1 repeats it.
    await expect(crumbs(page).last()).toHaveText("Tools")
    expect(await seenH1(page)).toEqual([])
    await expect(page.getByRole("columnheader")).toHaveCount(0)
    await shot(page, "in-01-tools")

    // Channels: switch space from the panel; the path follows, no visible h1.
    await panel(page).getByRole("tab", { name: /Channels/ }).click()
    await expect(crumbs(page).last()).toHaveText("Channels")
    expect(await seenH1(page)).toEqual([])
    await expect(page.getByRole("columnheader")).toHaveCount(0)
    await shot(page, "in-02-channels")

    await withWebhook(page, async (hook) => {
      // The list was read before the webhook existed.
      await page.reload()
      await panel(page).getByRole("tab", { name: /Webhooks/ }).click()
      await expect(crumbs(page).last()).toHaveText("Webhooks")
      const row = rowNamed(page, hook)
      await expect(row).toBeVisible()
      expect(await seenH1(page)).toEqual([])

      // The detail opens under the row with the facts and the main actions.
      await row.getByRole("button", { expanded: false }).click()
      const detail = row.locator("[data-slot=quiet-row-detail]")
      await expect(detail).toBeVisible()
      await expect(page.locator("[data-slot=quiet-row-detail]")).toHaveCount(1)
      await expect(detail.getByRole("button", { name: "Open", exact: true })).toBeVisible()
      await expect(detail.getByRole("button", { name: "Events" })).toBeVisible()
      await shot(page, "in-03-webhook-detail-under-row")

      // Open: the webhook is a panel level; the path ends with it; no visible h1, no tabs.
      await detail.getByRole("button", { name: "Open", exact: true }).click()
      await expect(page).toHaveURL(/id=/)
      const level = panel(page).locator("[data-slot=integrations-level]")
      await expect(level.getByRole("heading", { name: hook })).toBeVisible()
      await expect(level.getByRole("button", { name: "Back to Webhooks" })).toBeVisible()
      await expect(crumbs(page).last()).toHaveText(hook)
      await expect(crumbs(page).nth(-2)).toHaveText("Webhooks")
      expect(await seenH1(page)).toEqual([])
      await expect(page.locator("[data-slot=integrations-object] [role=tablist]")).toBeHidden()
      await shot(page, "in-04-webhook-level")

      // A section from the panel level.
      await level.getByTestId("integrations-level-events").click()
      await expect(page).toHaveURL(/pane=events/)
      await expect(level.getByTestId("integrations-level-events")).toHaveAttribute("aria-current", "page")
      await shot(page, "in-05-webhook-events")

      // The space crumb closes the webhook and goes back to the list.
      await crumbs(page).filter({ hasText: /^Webhooks$/ }).click()
      await expect(page).not.toHaveURL(/id=/)
      await expect(level).toHaveCount(0)
      await expect(crumbs(page).last()).toHaveText("Webhooks")

      // ‹ on the level goes back too.
      await row.getByRole("button", { expanded: false }).click()
      await row.locator("[data-slot=quiet-row-detail]").getByRole("button", { name: "Open", exact: true }).click()
      await expect(crumbs(page).last()).toHaveText(hook)
      await panel(page).getByRole("button", { name: "Back to Webhooks" }).click()
      await expect(page).not.toHaveURL(/id=/)
      await expect(crumbs(page).last()).toHaveText("Webhooks")
    })

    // Triggers: the list or its empty state; the path names the space.
    await panel(page).getByRole("tab", { name: /Triggers/ }).click()
    await expect(crumbs(page).last()).toHaveText("Triggers")
    expect(await seenH1(page)).toEqual([])
    await shot(page, "in-07-triggers")

    // An artifact's row opens its webhooks; the space crumb leaves them again.
    const pageRow = page.locator("[data-slot=quiet-row]").filter({ hasText: "webhooks kept on the page" }).first()
    if (await pageRow.count()) {
      await pageRow.getByRole("button", { expanded: false }).click()
      await pageRow.locator("[data-slot=quiet-row-detail]").getByRole("button", { name: "Open webhooks" }).click()
      await expect(crumbs(page)).toHaveCount(2)
      await shot(page, "in-08-trigger-artifact-webhooks")
      await crumbs(page).filter({ hasText: /^Triggers$/ }).click()
      await expect(crumbs(page)).toHaveCount(1)
      await expect(crumbs(page).last()).toHaveText("Triggers")
    }

    expect(errors, errors.join("\n")).toEqual([])
  })

  test("phone: quiet rows, detail under the row, the webhook page keeps its name and sections", async ({ page }) => {
    await page.setViewportSize({ width: 390, height: 844 })
    const errors = watchErrors(page)
    await seed(page)
    await page.goto("/integrations?space=webhooks")
    await withWebhook(page, async (hook) => {
      await page.reload()
      const row = rowNamed(page, hook)
      await expect(row).toBeVisible()
      expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390)
      await shot(page, "in-20-phone-webhooks")
      await row.getByRole("button", { expanded: false }).click()
      const detail = row.locator("[data-slot=quiet-row-detail]")
      await expect(detail).toBeVisible()
      await shot(page, "in-21-phone-detail")
      await detail.getByRole("button", { name: "Open", exact: true }).click()
      await expect(page.getByRole("heading", { level: 1, name: hook })).toBeVisible()
      await expect(page.locator("[data-slot=integrations-object] [role=tablist]")).toBeVisible()
      expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390)
      await shot(page, "in-22-phone-webhook")
    })
    expect(errors, errors.join("\n")).toEqual([])
  })
})
