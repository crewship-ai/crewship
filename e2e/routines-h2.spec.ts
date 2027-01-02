import { test, expect } from "@playwright/test"
import { expectInlineFacets } from "./helpers/inline-facets"

// Routines on the shared shell: the top bar carries the path and the page
// actions, the SecondaryPanel carries the views and the places (folders or
// crews), and the routines themselves are the quiet list in the content. An
// open routine turns the panel into its sections, an open run into its runs.

const TIMEOUT = 20_000

test("R01 panel order views card→crews, keys 1-4 switch views and keep ?view=", async ({ page }) => {
  await page.goto("/routines")
  const panel = page.locator('[data-slot="secondary-panel"][data-panel-id="routines"]')
  await expect(panel).toBeVisible({ timeout: TIMEOUT })
  const views = panel.getByRole("tablist", { name: "Routines" })
  await expect(views.getByRole("tab")).toHaveText([/^All routines/, /^Needs you/, /^Running now/, /^Drafts/])
  // The views' card comes before any crew group.
  await expect(panel.locator("[data-slot=panel-spaces], [role=group]").first()).toHaveAttribute("data-slot", "panel-spaces")

  await page.locator("body").press("2")
  await expect(page).toHaveURL(/view=needs/)
  await page.locator("body").press("3")
  await expect(page).toHaveURL(/view=live/)
  await page.locator("body").press("4")
  await expect(page).toHaveURL(/view=drafts/)
  await page.reload()
  await expect(page.getByRole("region", { name: "Drafts", exact: true })).toBeVisible({ timeout: TIMEOUT })
  await expect(views.getByRole("tab", { name: /^Drafts/ })).toHaveAttribute("aria-selected", "true")
  await page.locator("body").press("1")
  await expect(page).not.toHaveURL(/view=/)
})

test("R01 C opens New routine for a Manager or above", async ({ page }) => {
  await page.goto("/routines")
  await expect(page.getByRole("button", { name: "New routine" }).first()).toBeEnabled({ timeout: TIMEOUT })
  await page.locator("body").press("c")
  await expect(page.getByRole("dialog", { name: "New routine" })).toBeVisible()
})

test("R01 a Member gets New routine disabled with the reason", async ({ browser, baseURL }) => {
  const email = process.env.E2E_MEMBER_EMAIL
  const password = process.env.E2E_MEMBER_PASSWORD
  test.skip(!email || !password, "set E2E_MEMBER_EMAIL / E2E_MEMBER_PASSWORD to a MEMBER account")
  const context = await browser.newContext({ storageState: { cookies: [], origins: [] } })
  const page = await context.newPage()
  // Sign in the way global-setup does, and only then open the page: a
  // goto racing the form submit lands back on /login.
  await page.goto(`${baseURL}/login`)
  const result = await page.evaluate(
    async ({ email, password }) => {
      const csrf = (await (await fetch("/api/auth/csrf")).json()).csrfToken as string
      const res = await fetch("/api/auth/callback/credentials", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ email, password, csrfToken: csrf, redirect: "false", sign_in: { slot: btoa(String.fromCharCode(...crypto.getRandomValues(new Uint8Array(32)))).replace(/\+/g, "-").replace(/\//g, "_").replace("=", ""), n: 0, attempt: btoa(String.fromCharCode(...crypto.getRandomValues(new Uint8Array(32)))).replace(/\+/g, "-").replace(/\//g, "_").replace("=", "") } }),
      })
      return res.json()
    },
    { email: email!, password: password! },
  )
  expect(result?.error, "member sign-in").toBeFalsy()
  await page.goto(`${baseURL}/routines`)
  await expect(page.locator('[data-slot="secondary-panel"][data-panel-id="routines"]')).toBeVisible({ timeout: TIMEOUT })
  const create = page.getByRole("button", { name: "New routine" }).first()
  await expect(create).toBeDisabled({ timeout: TIMEOUT })
  await expect(create).toHaveAccessibleDescription(/Manager or above/)
  await page.locator("body").press("c")
  await expect(page.getByRole("dialog", { name: "New routine" })).toHaveCount(0)
  await context.close()
})

test("R01 no custom aside width (the shared panel owns it)", async ({ page }) => {
  await page.goto("/routines")
  const panel = page.locator('[data-slot="secondary-panel"][data-panel-id="routines"]')
  await expect(panel).toBeVisible({ timeout: TIMEOUT })
  const box = await panel.boundingBox()
  expect(Math.round(box!.width)).toBe(272)
  await expect(page.getByRole("button", { name: "Back to routines" })).toHaveCount(0)
})

test.describe("R01 phone 390", () => {
  test.use({ viewport: { width: 390, height: 844 }, hasTouch: true, isMobile: true })
  test("the All routines chip opens the panel sheet", async ({ page }) => {
    await page.goto("/routines")
    await page.getByRole("button", { name: "All routines" }).click()
    const sheet = page.getByRole("dialog", { name: "Routine list" })
    await expect(sheet).toBeVisible()
    await expect(sheet.getByRole("tablist", { name: "Routines" })).toBeVisible()
  })
})

// ---------------------------------------------------------------------------
// The routine page and the run page. These open the first routine of the
// list, so they need a workspace with at least one routine (the demo seed has
// several).

type Page = import("@playwright/test").Page

/**
 * All runs, open and read. Skips only when the server answered that the
 * workspace has no run and the page says the same; a failed read, or a list
 * that never comes up, fails the test.
 */
async function openAllRuns(page: Page) {
  const answer = page.waitForResponse((r) => {
    const url = new URL(r.url())
    return url.pathname.endsWith("/pipeline-runs") && !url.searchParams.has("status")
  }, { timeout: TIMEOUT })
  await page.goto("/routines?view=runs")
  const response = await answer
  expect(response.status(), "reading the runs").toBe(200)
  const { rows } = (await response.json()) as { rows: unknown[] | null }
  expect(rows === null || Array.isArray(rows), "the answer carries a list of runs, or null").toBe(true)
  const region = page.getByRole("region", { name: "All runs" })
  if (!rows?.length) await expect(region.getByText("No runs yet")).toBeVisible({ timeout: TIMEOUT })
  test.skip(!rows?.length, "no runs in this workspace")
  const list = region.getByRole("list", { name: "All runs" })
  await expect(list).toBeVisible({ timeout: TIMEOUT })
  return list
}

/** The run's steps. Skips only when the page says the run's recipe was not kept. */
async function runSteps(page: Page) {
  const steps = page.getByRole("list", { name: "Steps of this run" })
  const gone = page.getByText("The historical recipe is unavailable.")
  await expect(steps.or(gone)).toBeVisible({ timeout: TIMEOUT })
  test.skip(await gone.isVisible(), "the run's recipe is not available")
  return steps
}

const routinesPanel = (page: Page) => page.locator('[data-slot="secondary-panel"][data-panel-id="routines"]')
const routineList = (page: Page) => page.getByTestId("routines-quiet-list")
const routineRows = (page: Page) => routineList(page).locator("[data-slot=quiet-row] > button")

/** Open the first row of the list on screen, then the routine from its detail. */
async function openFirstRow(page: Page): Promise<string> {
  await expect(routineRows(page).first()).toBeVisible({ timeout: TIMEOUT })
  await routineRows(page).first().click()
  await routineList(page).getByTestId("routine-row-detail").getByRole("button", { name: "Open routine" }).click()
  await expect(page).toHaveURL(/slug=/, { timeout: TIMEOUT })
  await expect(page.getByTestId("routine-page-header")).toBeVisible({ timeout: TIMEOUT })
  return new URL(page.url()).searchParams.get("slug")!
}

async function openFirstRoutine(page: Page): Promise<string> {
  await page.goto("/routines")
  return openFirstRow(page)
}

/** The open routine's sections: rows of the panel (a phone keeps them as tabs on the page). */
const routineSections = (page: Page) => routinesPanel(page).getByRole("group", { name: "Routine", exact: true }).getByRole("button")
const openSection = (page: Page, name: RegExp) => routineSections(page).filter({ hasText: name }).click()

test("R05 tabs Overview/Steps/Triggers/Settings, Versions only in Full detail, depth persists after reload", async ({ page }) => {
  await openFirstRoutine(page)
  const tabs = routineSections(page)
  await page.getByRole("radio", { name: "Simple" }).click()
  await expect(tabs).toHaveText([/^Overview/, /^Steps/, /^Triggers/, /^Settings/])
  await page.getByRole("radio", { name: "Full detail" }).click()
  await expect(tabs).toHaveText([/^Overview/, /^Steps/, /^Triggers/, /^Versions/, /^Settings/])
  await page.reload()
  await expect(page.getByRole("radio", { name: "Full detail" })).toHaveAttribute("aria-checked", "true", { timeout: TIMEOUT })
  await openSection(page, /^Settings/)
  await expect(page).toHaveURL(/tab=settings/)
  // The page actions live in the top bar, with the ⋯ menu.
  await expect(page.getByRole("button", { name: "Routine options" })).toBeVisible()
  await page.getByRole("radio", { name: "Simple" }).click()
})

test("R05 the ⋯ menu offers Duplicate as draft, never a live copy", async ({ page }) => {
  await openFirstRoutine(page)
  await page.getByRole("button", { name: "Routine options" }).click()
  await expect(page.getByRole("menuitem", { name: "Duplicate as draft" })).toBeVisible()
  await expect(page.getByRole("menuitem", { name: "Copy CLI command" })).toBeVisible()
  await expect(page.getByRole("menuitem", { name: /^Copy$/ })).toHaveCount(0)
})

test("Z27 legacy ?view= links land on the right tab and keep the slug", async ({ page }) => {
  const slug = await openFirstRoutine(page)
  for (const [view, tab] of [["plan", "triggers"], ["edit", "settings"], ["settings", "settings"], ["versions", "versions"]] as const) {
    await page.goto(`/routines?slug=${encodeURIComponent(slug)}&view=${view}`)
    await expect(page).toHaveURL(new RegExp(`tab=${tab}`), { timeout: TIMEOUT })
    await expect(page).toHaveURL(new RegExp(`slug=${encodeURIComponent(slug)}`))
    await expect(page).not.toHaveURL(/view=/)
  }
})

test("R06 ?view=history lands on the routine's runs in Activity", async ({ page }) => {
  const slug = await openFirstRoutine(page)
  await page.goto(`/routines?slug=${encodeURIComponent(slug)}&view=history`)
  await expect(page).toHaveURL(new RegExp(`/activity\\?pipeline=${encodeURIComponent(slug)}`), { timeout: TIMEOUT })
})

test("R08 Triggers lists everything that starts the routine in one list", async ({ page }) => {
  await openFirstRoutine(page)
  await openSection(page, /^Triggers/)
  const list = page.getByTestId("routine-trigger-list")
  await expect(list).toBeVisible({ timeout: TIMEOUT })
  // The Run button is always there.
  await expect(list.locator('[data-kind="manual"]')).toHaveCount(1)
})

test("R09 leaving Settings with unsaved changes asks in the app's dialog", async ({ page }) => {
  await openFirstRoutine(page)
  await openSection(page, /^Settings/)
  const name = page.locator("#routine-edit-name")
  await expect(name).toBeEnabled({ timeout: TIMEOUT })
  await name.fill(`${await name.inputValue()} (edited)`)
  await expect(page.getByRole("region", { name: "Unsaved changes" })).toBeVisible()
  await routinesPanel(page).getByRole("button", { name: "Back to Routines" }).click()
  await expect(page.getByRole("alertdialog")).toContainText("unsaved change")
  await page.getByRole("button", { name: "Stay" }).click()
  await page.getByRole("region", { name: "Unsaved changes" }).getByRole("button", { name: "Discard" }).click()
})

test("R12 an unknown slug says the routine no longer exists", async ({ page }) => {
  await page.goto("/routines?slug=no-such-routine-e2e")
  await expect(page.getByText("This routine doesn’t exist")).toBeVisible({ timeout: TIMEOUT })
  // The page's own way back; the panel has "Back to Routines" above it.
  await page.getByRole("button", { name: "Back to routines", exact: true }).click()
  await expect(page).not.toHaveURL(/slug=/)
})

/** Open the newest run of a routine that has one, from All runs through the routine's own list. */
async function openFirstRun(page: Page) {
  await openRunFrom(page, await openAllRuns(page))
  const slug = new URL(page.url()).searchParams.get("slug")!
  await page.goto(`/routines?slug=${encodeURIComponent(slug)}`)
  await openRunFrom(page, page.getByTestId("routine-runs"))
}

/** A run row opens its detail under it; Open run there opens the run page. */
async function openRunFrom(page: Page, list: import("@playwright/test").Locator) {
  await list.locator("[data-slot=quiet-row] > button").first().click({ timeout: TIMEOUT })
  await list.getByTestId("run-row-detail").getByRole("button", { name: "Open run" }).click()
  await expect(page).toHaveURL(/run=/, { timeout: TIMEOUT })
}

test("R13 a run opens the run page with Copy for AI and its previous runs", async ({ page }) => {
  await openFirstRun(page)
  await expect(page.getByRole("button", { name: "Copy for AI" })).toBeVisible({ timeout: TIMEOUT })
  await expect(page.getByTestId("run-kpis")).toContainText("Cost")
  // The version it ran.
  await expect(page.getByTestId("run-facts")).toContainText(/recipe v\d+/)
  // The routine's runs are the panel; the oldest one opens from there.
  const oldest = routinesPanel(page).getByRole("button", { name: /^Run / }).last()
  await oldest.click()
  await expect(oldest).toHaveAttribute("aria-current", "page")
  await expect(page.getByTestId("run-kpis")).toBeVisible({ timeout: TIMEOUT })
  await routinesPanel(page).getByRole("button", { name: /^Back to / }).click()
  await expect(page).not.toHaveURL(/run=/)
  await expect(page).toHaveURL(/slug=/)
})

test("R16 Import makes a draft in a chosen crew", async ({ page }) => {
  await page.goto("/routines")
  await page.getByRole("button", { name: "Import" }).click()
  const dialog = page.getByRole("dialog", { name: /Import a routine/ })
  await expect(dialog).toBeVisible({ timeout: TIMEOUT })
  await expect(dialog.getByRole("button", { name: "Import as draft" })).toBeDisabled()
  await dialog.getByLabel("Or paste it").fill('{"name":"e2e-import-probe","steps":[{"id":"a","type":"transform","transform":{"input":"1","expression":"."}}]}')
  await expect(dialog.getByTestId("import-checks")).toContainText("Valid routine")
  await dialog.getByRole("button", { name: "Cancel" }).click()
})

test.describe("R05 phone 390", () => {
  test.use({ viewport: { width: 390, height: 844 }, hasTouch: true, isMobile: true })
  test("header and tabs fit the width, with 44 px tab targets", async ({ page }) => {
    await page.goto("/routines")
    await page.getByRole("button", { name: "All routines" }).click()
    const sheet = page.getByRole("dialog", { name: "Routine list" })
    // A place in the sheet narrows the list; the routine opens from the list.
    await sheet.getByRole("group").first().getByRole("button").first().click()
    await expect(sheet).toHaveCount(0)
    await openFirstRow(page)
    const box = await page.getByRole("tab", { name: /^Overview/ }).boundingBox()
    expect(box!.height).toBeGreaterThanOrEqual(44)
    const scrollWidth = await page.evaluate(() => document.documentElement.scrollWidth)
    expect(scrollWidth).toBeLessThanOrEqual(390)
  })
})

// ---------------------------------------------------------------------------
// Stabilisation (#3492): RT-01 … RT-09.

test("RT-01 the routine facets open inside the panel (kit COM-01)", async ({ page }) => {
  await page.goto("/routines")
  await expect(routinesPanel(page)).toBeVisible({ timeout: TIMEOUT })
  await expectInlineFacets(page, "Filter routines")
})

test("RT-02 the Trigger facet and a place in the panel narrow the list to their count", async ({ page }) => {
  await page.goto("/routines")
  const panel = routinesPanel(page)
  await expect(panel).toBeVisible({ timeout: TIMEOUT })
  await expect(routineRows(page).first()).toBeVisible({ timeout: TIMEOUT })
  const all = await routineRows(page).count()
  await panel.getByRole("button", { name: /^Filter/ }).click()
  const block = panel.getByRole("group", { name: "Filter routines" })
  const triggers = block.getByRole("group", { name: "Trigger" }).getByRole("button")
  await expect(triggers).toHaveText([/^Schedule/, /^Webhook/, /^Issue start/, /^Chat command/])
  // Every trigger shows the routines it starts, as many as it says.
  for (let i = 0; i < 4; i++) {
    const count = Number((await triggers.nth(i).innerText()).match(/\d+$/)?.[0] ?? 0)
    if (count === 0) continue
    await triggers.nth(i).click()
    await expect(routineRows(page)).toHaveCount(count)
    await triggers.nth(i).click()
    await expect(routineRows(page)).toHaveCount(all)
  }
  await page.keyboard.press("Escape")
  const place = panel.getByRole("group", { name: /^(Folders|Crews)$/ }).getByRole("button").first()
  const inPlace = Number((await place.innerText()).match(/\d+$/)![0])
  await place.click()
  await expect(routineRows(page)).toHaveCount(inPlace)
})

test("RT-03 select several routines: a bulk bar with Turn off and Run now", async ({ page }) => {
  await page.goto("/routines")
  await expect(routineRows(page).first()).toBeVisible({ timeout: TIMEOUT })
  const bar = page.getByRole("toolbar", { name: "Selected routines" })
  // Nothing picked, nothing to act on.
  await expect(bar).toHaveCount(0)
  await routineRows(page).first().hover()
  await routineList(page).getByRole("checkbox").first().click()
  await expect(bar).toContainText("1 selected")
  await expect(bar.getByRole("button", { name: "Run now" })).toBeEnabled()
  // Turn off asks first; this only checks the question, it turns nothing off.
  await bar.getByRole("button", { name: "Turn off" }).click()
  await expect(page.getByRole("alertdialog")).toContainText("Turn off 1 routine?")
  await page.getByRole("button", { name: "Cancel" }).click()
  await bar.getByRole("button", { name: "Clear" }).click()
  await expect(bar).toHaveCount(0)
})

test("RT-04 the list opens with its summary, Needs you, Running now and the next 24 hours in Calendar", async ({ page }) => {
  await page.goto("/routines")
  const summary = page.getByTestId("routines-summary")
  await expect(summary).toContainText(/^\d+ routines?/, { timeout: TIMEOUT })
  // This account is an Admin, so the month's spend is there.
  await expect(summary).toContainText(/\$\d+\.\d{2}( of \$\d+)? (in [A-Z]|this month)/)
  await expect(summary.getByRole("link", { name: /^Next 24 hours in Calendar/ })).toHaveAttribute("href", "/calendar?view=agenda")
  for (const name of ["Needs you", "Running now"]) {
    await routinesPanel(page).getByRole("tab", { name: new RegExp(`^${name}`) }).click()
    await expect(page.getByRole("region", { name, exact: true }).first()).toBeVisible()
  }
})

test("RT-05 Run opens one dialog: Run now · Test run · Later, limits in the footer", async ({ page }) => {
  await openFirstRoutine(page)
  const run = page.getByRole("button", { name: /^Run$/ })
  await expect(run).toBeEnabled({ timeout: TIMEOUT })
  await run.click()
  const dialog = page.getByRole("dialog")
  const how = dialog.getByRole("radiogroup", { name: "How to run" })
  await expect(how).toBeVisible({ timeout: TIMEOUT })
  await how.getByRole("radio", { name: "Later" }).click()
  await expect(dialog.getByLabel("Start at")).toBeVisible()
  await expect(dialog.getByText("Creates a one-time run you can cancel in Triggers")).toBeVisible()
  await expect(dialog.locator('select:not([aria-hidden="true"])')).toHaveCount(0)
  await how.getByRole("radio", { name: "Test run" }).click()
  await expect(dialog.getByText("No side effects")).toBeVisible()
  await dialog.getByRole("button", { name: "Cancel" }).click()
  await expect(dialog).toHaveCount(0)
})

test("RT-06 the run page lists the steps with an inspector: Output · Input · Log · Details", async ({ page }) => {
  await openFirstRun(page)
  await runSteps(page)
  const inspector = page.getByRole("region", { name: "Step inspector" })
  await expect(inspector.getByRole("radiogroup", { name: "Inspect" }).getByRole("radio")).toHaveText(["Output", "Input", "Log", "Details"])
  await inspector.getByRole("radio", { name: "Log" }).click()
  await expect(inspector).not.toContainText("Loading the log…", { timeout: TIMEOUT })
  await inspector.getByRole("radio", { name: "Details" }).click()
  await expect(inspector).toContainText("Attempts")
  await expect(page.getByTestId("run-kpis")).toContainText("Produced")
})

test("RT-07 with a run open the panel lists its runs, and a row opens that run", async ({ page }) => {
  await openFirstRun(page)
  const panel = routinesPanel(page)
  await expect(panel.getByRole("group", { name: /^(Today|This week|Earlier)$/ }).first()).toBeVisible({ timeout: TIMEOUT })
  const row = panel.getByRole("button", { name: /^Run / }).first()
  await row.click()
  await expect(row).toHaveAttribute("aria-current", "page")
  await expect(page.getByTestId("run-kpis")).toBeVisible({ timeout: TIMEOUT })
  // Up one level to the routine, up another to the views.
  await panel.getByRole("button", { name: /^Back to / }).click()
  await expect(routineSections(page).first()).toBeVisible()
  await panel.getByRole("button", { name: "Back to Routines" }).click()
  await expect(panel.getByRole("tablist", { name: "Routines" })).toBeVisible()
})

test("RT-07 All runs: a row opens the run's facts under it, Open run the run page", async ({ page }) => {
  const list = await openAllRuns(page)
  await list.getByRole("button").first().click()
  await expect(list.getByTestId("run-row-detail")).toContainText("Result")
  await list.getByRole("button", { name: "Open run" }).click()
  await expect(page).toHaveURL(/run=/, { timeout: TIMEOUT })
})

test("RT-08 Triggers: nothing below the list repeats it", async ({ page }) => {
  await openFirstRoutine(page)
  await openSection(page, /^Triggers/)
  await expect(page.getByTestId("routine-trigger-list")).toBeVisible({ timeout: TIMEOUT })
  await expect(page.getByRole("region", { name: "Schedules" })).toHaveCount(0)
  await expect(page.getByRole("region", { name: "One-time starts" })).toHaveCount(0)
  await expect(page.getByTestId("routine-automations")).toHaveCount(0)
})

test("RT-09 How routines work opens the intro, without templates or figures", async ({ page }) => {
  await page.goto("/routines")
  await page.getByRole("button", { name: "How routines work" }).click()
  await expect(page).toHaveURL(/view=intro/)
  await expect(page.getByRole("heading", { name: "Work that repeats, done by your crew." })).toBeVisible({ timeout: TIMEOUT })
  await expect(page.getByRole("heading", { name: "From a sentence to a routine in three steps" })).toBeVisible()
  await expect(page.getByText(/template/i)).toHaveCount(0)
})

test.describe("RT-06 phone 390", () => {
  test.use({ viewport: { width: 390, height: 844 }, hasTouch: true, isMobile: true })
  test("a step opens the inspector as its own screen with Back", async ({ page }) => {
    await openFirstRun(page)
    const steps = await runSteps(page)
    await steps.getByRole("button").first().click()
    await expect(page.getByRole("region", { name: "Step inspector" })).toBeVisible()
    await expect(steps).toHaveCount(0)
    await page.getByRole("button", { name: "Back to steps" }).click()
    await expect(page.getByRole("list", { name: "Steps of this run" })).toBeVisible()
  })
})

// ---------------------------------------------------------------------------
// Finish pass (#3525): COM-12, COM-14, COM-15, RT-07, RT-10.

test("COM-12 the routine's actions sit in the top bar's own slot, with no hand-off node", async ({ page }) => {
  await openFirstRoutine(page)
  const slot = page.locator('[data-slot="sub-bar-actions"]').first()
  await expect(slot.getByRole("button").first()).toBeVisible({ timeout: TIMEOUT })
  await expect(page.locator('[data-slot="routine-page-actions"]')).toHaveCount(0)
})

test("COM-14 the save bar on a routine editor says what its Save does", async ({ page }) => {
  await openFirstRoutine(page)
  await openSection(page, /^Settings/)
  const name = page.locator("#routine-edit-name")
  await expect(name).toBeEnabled({ timeout: TIMEOUT })
  await name.fill(`${await name.inputValue()} (edited)`)
  const bar = page.getByRole("region", { name: "Unsaved changes" })
  // The name alone goes live at once; it is no draft.
  await expect(bar.getByRole("button", { name: "Save", exact: true })).toBeVisible()
  await bar.getByRole("button", { name: "Discard" }).click()
})

test("COM-15 the open view in the panel is marked current", async ({ page }) => {
  await page.goto("/routines?view=runs")
  const views = routinesPanel(page).getByRole("tablist", { name: "Routines" })
  // All runs is a record below the card: no view in the card is chosen.
  await expect(views.locator('[aria-selected="true"]')).toHaveCount(0, { timeout: TIMEOUT })
  await expect(routinesPanel(page).locator('[aria-current="page"]')).toHaveText(/^All runs/)
})

/** Open the newest routine run's row in Activity; its facts open under it. */
async function openRunInActivity(page: Page) {
  const runs = await openAllRuns(page)
  const routine = (await runs.locator("[data-slot=quiet-row] > button span.font-medium").first().innerText()).trim()
  await page.goto("/activity")
  await page.getByRole("group", { name: "Activity", exact: true }).getByRole("button", { name: routine }).first().click({ timeout: TIMEOUT })
  const facts = page.getByRole("region", { name: routine, exact: true })
  await expect(facts).toContainText("Status")
  return facts
}

test("RT-07 Activity: a routine run row opens its facts, and Open run its page with the cost", async ({ page }) => {
  const facts = await openRunInActivity(page)
  await facts.getByRole("button", { name: "Open run" }).click()
  await expect(page).toHaveURL(/walk=/, { timeout: TIMEOUT })
  const run = page.getByRole("main", { name: "Activity" })
  await expect(run.getByRole("link", { name: "Open routine" })).toBeVisible({ timeout: TIMEOUT })
  await expect(run.getByText("Cost", { exact: true })).toBeVisible()
})

test.describe("RT-07 / COM-12 tablet 1024", () => {
  test.use({ viewport: { width: 1024, height: 900 } })
  test("a run's facts in Activity fit the viewport", async ({ page }) => {
    const box = await (await openRunInActivity(page)).boundingBox()
    expect(box!.x + box!.width).toBeLessThanOrEqual(1024)
  })
})

test.describe("RT-07 phone 390", () => {
  test.use({ viewport: { width: 390, height: 844 }, hasTouch: true, isMobile: true })
  test("a run's facts in Activity stay within the width", async ({ page }) => {
    const box = await (await openRunInActivity(page)).boundingBox()
    expect(box!.x + box!.width).toBeLessThanOrEqual(390)
  })
})

test("PAR-046/047/048/051 no tab strip, sentence-case cards, sans numerals and a C chip", async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.goto("/routines")
  await expect(routineRows(page).first()).toBeVisible({ timeout: TIMEOUT })
  await expect(page.getByRole("navigation", { name: "Routines views" })).toHaveCount(0)
  // The numerals beside a group's name: sans, tabular.
  const value = routineList(page).getByRole("heading", { level: 2 }).first().locator("span")
  await expect(value).toHaveText(/^\d+$/)
  expect(await value.evaluate((el) => getComputedStyle(el).fontFamily)).not.toMatch(/mono/i)
  expect(await value.evaluate((el) => getComputedStyle(el).fontVariantNumeric)).toContain("tabular-nums")
  // New routine carries the C chip, still named "New routine".
  const create = page.getByRole("button", { name: "New routine", exact: true }).first()
  await expect(create.locator("kbd")).toHaveText("C")
  // The cards are on the routine's page: their titles are sentence case, not mono caps.
  await openFirstRow(page)
  const title = page.getByText("Checkup", { exact: true })
  expect(await title.evaluate((el) => getComputedStyle(el).textTransform)).toBe("none")
  expect(await title.evaluate((el) => getComputedStyle(el).fontFamily)).not.toMatch(/mono/i)
})

test("PAR-046 phone: the list still has no tab strip and no horizontal scroll", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 })
  await page.goto("/routines")
  await expect(routineRows(page).first()).toBeVisible({ timeout: TIMEOUT })
  await expect(page.getByRole("navigation", { name: "Routines views" })).toHaveCount(0)
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true)
})

// RT-06, RT-07, RT-24: how each routine's last runs went, in the list, and the
// Checkup on a routine page fit 390, 1024 and 1440 without sideways scroll.
for (const width of [390, 1024, 1440]) {
  test.describe(`RT-06/07 Health and Checkup at ${width}`, () => {
    test.use({ viewport: { width, height: 900 }, hasTouch: width < 768, isMobile: width < 768 })
    test("every routine says how its last runs went and nothing scrolls sideways", async ({ page }) => {
      await page.goto("/routines")
      await expect(routineRows(page).first()).toBeVisible({ timeout: TIMEOUT })
      // A phone has no room for the strip of runs; the row's detail counts them there.
      for (const row of await routineRows(page).all()) {
        const strip = row.getByTestId("routine-run-strip").or(row.getByText("No runs yet"))
        if (width < 768) await expect(strip).toBeAttached()
        else await expect(strip).toBeVisible()
      }
      const first = routineRows(page).first()
      const ran = (await first.getByTestId("routine-run-strip").count()) > 0
      await first.click()
      const detail = routineList(page).getByTestId("routine-row-detail")
      await expect(detail).toBeVisible()
      if (ran) await expect(detail).toContainText(/\d+ of the last \d+ runs/)
      // A routine that cost nothing stays quiet about money.
      await expect(detail).not.toContainText("$0.00")
      const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)
      expect(overflow).toBeLessThanOrEqual(0)
    })
    test("a routine page shows the Checkup with n/m", async ({ page }) => {
      await openFirstRoutine(page)
      // With a problem already named above, the card is one line until all checks are asked for.
      const card = page.getByTestId("checkup")
      const all = page.getByRole("button", { name: "Show all checks" })
      await expect(card.or(all)).toBeVisible({ timeout: TIMEOUT })
      if (await all.count()) await all.click()
      await expect(card).toBeVisible()
      await expect(page.getByTestId("checkup-circle")).toHaveText(/^\d+\/\d+$/)
      const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)
      expect(overflow).toBeLessThanOrEqual(0)
    })
  })
}
