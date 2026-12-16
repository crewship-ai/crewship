import { test, expect, type Page } from "@playwright/test"

// Harbor 4 acceptance for the Vault on a real server: the section opens on its
// first list (Secrets), whose rows are quiet rows with the detail under the
// row (Open, Replace value, Give to agents there); the top bar reads
// Vault › Secrets › view › secret with every crumb a link; no visible h1
// repeats the path; the open secret is a level of the panel ("‹ list", its
// sections, the list's other secrets). No real secret is used: the spec makes
// two throwaway secrets with a dummy value and deletes them, and it asserts
// that the dummy value is never on the page.
// Run against a dev server:
//   PLAYWRIGHT_BASE_URL=https://crewship-devN.example E2E_EMAIL=… E2E_PASSWORD=… \
//     pnpm exec playwright test e2e/harbor4/vault.spec.ts --project=chromium

const PINNED = { crewship_sidebar_mode: "pinned", "crewship-appearance-sync": "0" }
const DUMMY = "h4-e2e-dummy-value-not-a-secret"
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

const panel = (page: Page) => page.locator("[data-slot=secondary-panel][data-panel-id=vault]")
const crumbs = (page: Page) => page.locator("[data-slot=sub-bar-crumb]")
const list = (page: Page) => page.getByRole("list", { name: "Secrets" })

/** h1s a person can see (an sr-only heading is a 1 px box for screen readers). */
async function seenH1(page: Page): Promise<string[]> {
  return page.evaluate(() =>
    [...document.querySelectorAll("h1")].filter((h) => { const r = h.getBoundingClientRect(); return r.width > 2 && r.height > 2 }).map((h) => h.textContent ?? ""),
  )
}

async function shot(page: Page, name: string) {
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/${name}.png` })
}

async function withSecrets(page: Page, run: (names: { plain: string; soon: string }) => Promise<void>) {
  const ws = (await api<{ id: string }[]>(page, "GET", "/api/v1/workspaces")).json[0].id
  // Leftovers of an interrupted run go first.
  const old = (await api<{ id: string; name: string }[]>(page, "GET", `/api/v1/credentials?workspace_id=${ws}&limit=500`)).json ?? []
  for (const c of old.filter((c) => c.name.startsWith("H4 e2e "))) await api(page, "DELETE", `/api/v1/credentials/${c.id}?workspace_id=${ws}`)
  const stamp = Date.now().toString(36)
  const made: string[] = []
  const create = async (name: string, extra: Record<string, unknown> = {}) => {
    const r = await api<{ id: string }>(page, "POST", `/api/v1/credentials?workspace_id=${ws}`, {
      name, value: DUMMY, type: "API_KEY", provider: "GITHUB", scope: "WORKSPACE", ...extra,
    })
    expect(r.status, JSON.stringify(r.json)).toBeLessThan(300)
    made.push(r.json.id)
  }
  try {
    const plain = `H4 e2e plain ${stamp}`
    const soon = `H4 e2e expiring ${stamp}`
    await create(plain)
    await create(soon, { token_expires_at: new Date(Date.now() + 5 * 86400_000).toISOString() })
    await run({ plain, soon })
  } finally {
    for (const id of made) {
      const r = await api(page, "DELETE", `/api/v1/credentials/${id}?workspace_id=${ws}`)
      expect(r.status).toBeLessThan(300)
    }
  }
}

test.describe("Harbor 4 Vault", () => {
  test.setTimeout(120_000)
  test("desktop: Secrets list → detail under the row → open → panel level → crumbs back", async ({ page }) => {
    await page.setViewportSize({ width: 1440, height: 900 })
    const errors = watchErrors(page)
    await seed(page)
    await page.goto("/credentials?space=secrets")
    await expect(panel(page)).toBeVisible()

    await withSecrets(page, async ({ plain, soon }) => {
      await page.reload()
      // The first list, named once: the path, no visible h1.
      await expect(crumbs(page)).toHaveText(["Secrets"])
      await expect.poll(() => seenH1(page)).toEqual([])
      await expect(list(page).getByText(plain)).toBeVisible()
      await expect(page.locator("[data-slot=secrets-table]")).toHaveCount(0)
      await shot(page, "va-01-secrets")

      // The detail opens under the row; the row stays a list row (no page change, no side peek).
      await list(page).getByRole("button", { name: new RegExp(soon) }).click()
      const detail = page.getByRole("region", { name: soon })
      await expect(detail).toBeVisible()
      await expect(detail.getByText("Keeper tier")).toBeVisible()
      await expect(detail.getByRole("button", { name: "Open" })).toBeVisible()
      await expect(detail.getByRole("button", { name: /Replace value/ })).toBeVisible()
      await expect(page).not.toHaveURL(/[?&]id=/)
      await shot(page, "va-02-row-detail")

      // Needs attention from the panel: the expiring secret is there, and the view is a crumb.
      await panel(page).getByText("Needs attention", { exact: true }).click()
      await expect(crumbs(page)).toHaveText(["Secrets", "Needs attention"])
      await expect(list(page).getByText(soon)).toBeVisible()

      // The open row stays open while it is still in the list. Open: the secret is a
      // level of the panel, the path ends with its name.
      await expect(page.getByRole("region", { name: soon })).toBeVisible()
      await page.getByRole("region", { name: soon }).getByRole("button", { name: "Open" }).click()
      await expect(page).toHaveURL(/[?&]id=/)
      await expect(crumbs(page)).toHaveText(["Secrets", "Needs attention", soon])
      const level = panel(page).locator("[data-slot=vault-level]")
      await expect(level.getByRole("button", { name: "Back to Needs attention" })).toBeVisible()
      await expect(level.getByRole("heading", { name: soon })).toBeVisible()
      await expect.poll(() => seenH1(page)).toEqual([])
      // An owner may read the audit: Activity is one of its sections.
      await expect(level.getByTestId("vault-level-activity")).toBeVisible()
      await page.waitForTimeout(400)
      await shot(page, "va-03-open-secret")

      // A section from the panel.
      await level.getByTestId("vault-level-access").click()
      await expect(page).toHaveURL(/[?&]tab=access/)
      await expect(level.getByTestId("vault-level-access")).toHaveAttribute("aria-current", "page")
      await expect(level.getByTestId("vault-level-overview")).not.toHaveAttribute("aria-current", "page")
      await page.mouse.move(900, 600)
      await page.waitForTimeout(400)
      await shot(page, "va-04-access")

      // The view crumb is a link back to the list; Back returns to the secret.
      await page.locator("[data-slot=sub-bar-crumb]", { hasText: "Needs attention" }).click()
      await expect(page).not.toHaveURL(/[?&]id=/)
      await expect(crumbs(page)).toHaveText(["Secrets", "Needs attention"])
      await page.goBack()
      await expect(crumbs(page)).toHaveText(["Secrets", "Needs attention", soon])

      // ‹ goes up to the list; the space crumb leads to all secrets.
      await level.getByRole("button", { name: "Back to Needs attention" }).click()
      await expect(page).not.toHaveURL(/[?&]id=/)
      await page.locator("[data-slot=sub-bar-crumb]", { hasText: "Secrets" }).click()
      await expect(crumbs(page)).toHaveText(["Secrets"])

      // The dummy value is never on the page.
      expect(await page.content()).not.toContain(DUMMY)
    })
    expect(errors, errors.join("\n")).toEqual([])
  })

  test("AI providers: the space is the path's first crumb, no h1 repeats it", async ({ page }) => {
    await page.setViewportSize({ width: 1440, height: 900 })
    const errors = watchErrors(page)
    await seed(page)
    await page.goto("/credentials?space=providers")
    await expect(crumbs(page).first()).toHaveText("AI providers")
    await expect.poll(() => seenH1(page)).toEqual([])
    await panel(page).getByText("Needs attention", { exact: true }).click()
    await expect(crumbs(page)).toHaveText(["AI providers", "Needs attention"])
    await page.locator("[data-slot=sub-bar-crumb]", { hasText: "AI providers" }).click()
    await expect(crumbs(page)).toHaveText(["AI providers"])
    await shot(page, "va-05-providers")
    // The Secrets row in the panel switches the space back.
    await panel(page).getByText("Secrets", { exact: true }).click()
    await expect(crumbs(page)).toHaveText(["Secrets"])
    // Known before this change (UKLID): the paymaster usage endpoints answer 400 on
    // dev2, and the browser logs each as a console error. Everything else must be clean.
    expect(errors.filter((e) => !/status of 400/.test(e)), errors.join("\n")).toEqual([])
  })

  test("phone: rows, detail under the row and the secret page without sideways scroll", async ({ page }) => {
    await page.setViewportSize({ width: 390, height: 844 })
    const errors = watchErrors(page)
    await seed(page)
    await page.goto("/credentials?space=secrets")
    await withSecrets(page, async ({ plain }) => {
      await page.reload()
      await expect(list(page).getByText(plain)).toBeVisible()
      await shot(page, "va-20-phone-list")
      await list(page).getByRole("button", { name: new RegExp(plain) }).click()
      const detail = page.getByRole("region", { name: plain })
      await expect(detail.getByRole("button", { name: "Open" })).toBeVisible()
      await expect(detail.getByRole("button", { name: /Replace value/ })).toBeVisible()
      await shot(page, "va-21-phone-detail")
      const width = await page.evaluate(() => [document.documentElement.scrollWidth, window.innerWidth])
      expect(width[0]).toBeLessThanOrEqual(width[1])
      await detail.getByRole("button", { name: "Open" }).click()
      // A phone keeps the name and the tabs on the page.
      await expect(page.getByRole("heading", { level: 1, name: plain })).toBeVisible()
      await expect(page.getByRole("tablist", { name: "Secret sections" })).toBeVisible()
      await shot(page, "va-22-phone-secret")
      const w2 = await page.evaluate(() => [document.documentElement.scrollWidth, window.innerWidth])
      expect(w2[0]).toBeLessThanOrEqual(w2[1])
      expect(await page.content()).not.toContain(DUMMY)
    })
    expect(errors, errors.join("\n")).toEqual([])
  })
})
