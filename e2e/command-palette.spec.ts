import { test, expect, type Page } from "@playwright/test"

// The ⌘K palette, driven the way a person drives it.
//
// This exists because of a class of bug no unit test can catch. The palette
// pointed at five routes that do not exist — /crews/agents,
// /crews/agents/<id>, /crews/new, /crews/agents/new and /crews/<crewId> — and
// every one of them still answered 200 and rendered the sidebar with an empty
// page under it. A jsdom test can assert what href a row carries; only a
// browser can tell you whether the thing on the other end exists.
//
// The rule each test encodes: a row does not merely navigate, it OPENS THE
// THING. Landing on the index of what you just searched for is the same
// failure as landing nowhere — you are made to search twice.
//
// Run against a fully seeded instance. Rows must exist: missing seed data
// is a failed prerequisite, never a silent skip. The project test owns and
// removes its own fixture so another spec cannot erase its prerequisites.

const TIMEOUT = 20_000

// An instance can hold several workspaces and a fresh browser profile lands
// on whichever the API lists first — which on a dev box is quite possibly the
// empty one. Pin the first workspace that actually has agents, or say plainly
// that there is nothing here to test rather than passing vacuously.
//
// Fixtures take the id from here, not from localStorage: the app moves this
// legacy key to one bound to the account and removes it, and a fixture that
// read it after that asked for workspace "null".
let workspaceId = ""
test.beforeEach(async ({ page }) => {
  await page.goto("/")
  const wsId = await page.evaluate(async () => {
    // eslint-disable-next-line no-restricted-syntax -- Browser-evaluated fixtures cannot capture the app apiFetch import.
    const list = await (await fetch("/api/v1/workspaces")).json()
    for (const w of Array.isArray(list) ? list : []) {
      // eslint-disable-next-line no-restricted-syntax -- Browser-evaluated fixtures cannot capture the app apiFetch import.
      const agents = await (await fetch(`/api/v1/agents?workspace_id=${w.id}`)).json()
      if (Array.isArray(agents) && agents.length > 0) return w.id as string
    }
    return null
  })
  expect(wsId, "no workspace on this instance has any agents — seed one first").not.toBeNull()
  workspaceId = wsId!
  await page.evaluate((id) => window.localStorage.setItem("crewship.workspaceId", id as string), wsId)
})

async function openPalette(page: Page) {
  await page.goto("/")
  // No networkidle: the dashboard polls crews-status every 6s and streams
  // realtime, so "the network went quiet" is a state this app may never
  // reach. The visible waits below are the readiness signal.
  //
  // ControlOrMeta, not Meta: on Linux and Windows runners Meta is the Super
  // key, so a hardcoded Meta+k opens nothing and every test here fails for a
  // reason that has nothing to do with the palette.
  const input = page.locator("[cmdk-input]")
  // The static export can paint the toolbar before React installs the global
  // shortcut listener. Open through the idempotent Search button first to
  // establish interactivity, then verify a single keyboard shortcut works.
  await expect(async () => {
    if (!await input.isVisible()) {
      await page.getByRole("button", { name: "Search", exact: true }).filter({ visible: true }).click()
    }
    await expect(input).toBeVisible({ timeout: 1_000 })
  }).toPass({ timeout: TIMEOUT })
  await page.keyboard.press("Escape")
  await expect(input).toBeHidden({ timeout: TIMEOUT })
  await page.keyboard.press("ControlOrMeta+k")
  await expect(input).toBeVisible({ timeout: TIMEOUT })
  // Rows arrive from several parallel fetches; wait for the first one rather
  // than racing them.
  await expect(page.locator("[cmdk-item]").first()).toBeVisible({ timeout: TIMEOUT })
  return input
}

/**
 * The palette's own first row of a given kind, and the text it shows.
 *
 * Reading the row out of the palette instead of typing a known name is what
 * keeps this file instance-agnostic — and it still proves the thing that
 * matters, because the destination comes from the product, not the test.
 */
async function firstRow(page: Page, hrefPattern: RegExp) {
  // The palette fans out over nine lists in parallel, so the group you want
  // may simply not have arrived yet. Scanning once made "no crews in this
  // workspace" and "the crews fetch was 200ms behind" indistinguishable, and
  // the run skipped a test that should have run. Poll until it appears, and
  // only then conclude there is nothing of that kind.
  const deadline = Date.now() + TIMEOUT
  do {
    for (const row of await page.locator("[cmdk-item][data-href]").all()) {
      const href = await row.getAttribute("data-href")
      if (href && hrefPattern.test(href)) {
        // The row's own name (the `type-row` label), without the crew,
        // role or provider the row carries on its right.
        const name = (await row.locator(".type-row").first().innerText()).trim()
        return { row, href, text: (await row.innerText()).trim(), name }
      }
    }
    await page.waitForTimeout(250)
  } while (Date.now() < deadline)
  return null
}

test.describe("⌘K — every row opens the thing it names", () => {
  test("an agent opens that agent on the canvas", async ({ page }) => {
    await openPalette(page)
    const hit = await firstRow(page, /\/crews\?agent=/)
    expect(hit, "seeded palette is missing agents").not.toBeNull()
    await hit!.row.click()

    const slug = decodeURIComponent(/agent=([^&]+)/.exec(hit!.href)![1])
    await expect(page).toHaveURL(/\/crews\?agent=/, { timeout: TIMEOUT })
    // The canvas, not an empty shell: /crews/agents/<id> answered 200 and
    // rendered only the sidebar, so "the URL changed" proves nothing. The
    // agent has to be ON it. The Harbor 2 agent header (crews K08) names the
    // agent and no longer prints the slug, so the slug is proven through the
    // header's own Chat action, which links to that agent's chat.
    const header = page.getByTestId("agent-header")
    await expect(header.getByRole("heading", { level: 1 })).toContainText(hit!.name, { timeout: TIMEOUT })
    await expect(page.getByRole("link", { name: `Chat with ${hit!.name}`, exact: true }))
      .toHaveAttribute("href", `/chat/${encodeURIComponent(slug)}`, { timeout: TIMEOUT })
    // v67 agent overview (crews, 111a036f2): Now / Holds / Talks with / Last
    // 30 days replace Current work and Recent outcomes.
    await expect(page.getByRole("heading", { level: 2, name: "Now", exact: true })).toBeVisible({ timeout: TIMEOUT })
    await expect(page.getByRole("heading", { level: 2, name: "Last 30 days", exact: true })).toBeVisible({ timeout: TIMEOUT })
  })

  test("a crew selects that crew, rather than a route that does not exist", async ({ page }) => {
    await openPalette(page)
    const hit = await firstRow(page, /\/crews\?crew=/)
    expect(hit, "seeded palette is missing crews").not.toBeNull()
    await hit!.row.click()

    const slug = decodeURIComponent(/crew=([^&]+)/.exec(hit!.href)![1])
    await expect(page).toHaveURL(new RegExp(`/crews\\?crew=${slug}(?:&|$)`), { timeout: TIMEOUT })
    // /crews/<id> answered 200 and rendered nothing but the sidebar. A crew
    // that is really selected names itself: in Harbor 2 that is the crew
    // page's own header (crews K03), not the old "Crews & Agents" sub-bar.
    await expect(page.getByTestId("crew-header").getByRole("heading", { level: 1 }))
      .toHaveText(hit!.name, { timeout: TIMEOUT })
  })

  test("a routine opens that routine", async ({ page }) => {
    await openPalette(page)
    const hit = await firstRow(page, /\/routines\?slug=/)
    expect(hit, "seeded palette is missing routines").not.toBeNull()
    const slug = decodeURIComponent(/slug=([^&]+)/.exec(hit!.href)![1])
    await hit!.row.click()

    await expect(page).toHaveURL(new RegExp(`/routines\\?slug=${slug}(?:&|$)`), { timeout: TIMEOUT })
    // The routine page, not an empty shell: the path in the top bar ends with
    // the routine the row named (Harbor 4). The slug is printed only in Full
    // detail, so it is proven there.
    const header = page.getByTestId("routine-page-header")
    await expect(header).toBeVisible({ timeout: TIMEOUT })
    await expect(page.locator("[data-slot=sub-bar-crumb]").last()).toHaveText(hit!.name, { timeout: TIMEOUT })
    await page.getByRole("radio", { name: "Full detail", exact: true }).click()
    await expect(header.getByTestId("routine-meta-line")).toContainText(slug, { timeout: TIMEOUT })
    // The depth is remembered per person; leave it as the other specs expect.
    await page.getByRole("radio", { name: "Simple", exact: true }).click()
  })

  test("a project filters the board to that project", async ({ page }) => {
    // Own this fixture: selecting a workspace with agents does not guarantee
    // that it has projects, and a missing row must not turn coverage into skip.
    const fixture = await page.evaluate(async (workspace) => {
      // eslint-disable-next-line no-restricted-syntax -- Browser-evaluated fixtures cannot capture the app apiFetch import.
      const response = await fetch(`/api/v1/projects?workspace_id=${workspace}`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ name: `Palette project ${crypto.randomUUID()}` }),
      })
      if (!response.ok) throw new Error(`project fixture failed: ${response.status}`)
      const project = await response.json() as { id: string; name: string }
      return { ...project, workspace }
    }, workspaceId)
    try {
      await openPalette(page)
      const row = page.locator(`[cmdk-item][data-href="/issues?project=${fixture.id}"]`)
      await expect(row).toBeVisible({ timeout: TIMEOUT })
      await row.click()
      await expect(page).toHaveURL(new RegExp(`/issues\\?project=${fixture.id}`), { timeout: TIMEOUT })
      await expect(page.locator("main")).toContainText(fixture.name, { timeout: TIMEOUT })
    } finally {
      const cleaned = await page.evaluate(async ({ id, workspace }) => {
        // eslint-disable-next-line no-restricted-syntax -- Browser-evaluated fixtures cannot capture the app apiFetch import.
        const response = await fetch(`/api/v1/projects/${id}?workspace_id=${workspace}`, { method: "DELETE" })
        return response.ok
      }, fixture)
      expect(cleaned, "delete the project created by this test").toBeTruthy()
    }
  })

  test("a page opens that page", async ({ page }) => {
    // Own this fixture, as the project test does: a workspace with agents
    // is not guaranteed a page, and a missing row must not become a skip.
    // The page is owned by the first crew so the row also carries a crew
    // name on the right; the producer is a script reference, which needs no
    // routine to exist.
    const fixture = await page.evaluate(async (workspace) => {
      // eslint-disable-next-line no-restricted-syntax -- Browser-evaluated fixtures cannot capture the app apiFetch import.
      const crews = await (await fetch(`/api/v1/crews?workspace_id=${workspace}`)).json() as Array<{ slug: string }>
      if (!Array.isArray(crews) || crews.length === 0) throw new Error("page fixture needs a crew to own it")
      const slug = `palette-page-${crypto.randomUUID().slice(0, 8)}`
      const name = `Palette page ${slug.slice(-8)}`
      // eslint-disable-next-line no-restricted-syntax -- Browser-evaluated fixtures cannot capture the app apiFetch import.
      const response = await fetch(`/api/v1/pages?workspace_id=${workspace}`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          slug,
          name,
          owner: `crew/${crews[0].slug}`,
          panels: [{
            id: "status",
            schema: "status.v1",
            title: "Status",
            owner: `crew/${crews[0].slug}`,
            producer: "script/palette-e2e.sh",
            sla_seconds: 3600,
            span: 12,
          }],
        }),
      })
      if (!response.ok) throw new Error(`page fixture failed: ${response.status} ${await response.text()}`)
      const created = await response.json() as { id?: string }
      if (!created.id) throw new Error("page fixture answered without an id")
      return { slug, name, workspace, id: created.id }
    }, workspaceId)
    // Saved work opens in Artifacts in every build; Pages is never a
    // destination (owner, 8 Nov 2026; #5132). The row links the slug, and the
    // library moves to the item's immutable ID address once it resolves.
    const rowHref = `/artifacts?${new URLSearchParams({ item: fixture.slug })}`
    try {
      const input = await openPalette(page)
      await input.fill(fixture.name)
      const row = page.locator(`[cmdk-item][data-href="${rowHref}"]`)
      await expect(row).toBeVisible({ timeout: TIMEOUT })
      // The page's own glyph, not a generic icon.
      await expect(row.locator('[data-slot="page-glyph"]')).toHaveCount(1)
      await row.click()
      await expect(page).toHaveURL((u) => u.pathname === `/artifacts/${encodeURIComponent(fixture.id)}`, { timeout: TIMEOUT })
      // THAT page, not the overview: its name is on the page.
      await expect(page.locator("main")).toContainText(fixture.name, { timeout: TIMEOUT })

      // Opened once, it is offered again under Recent for this user in this
      // workspace — and only for as long as the server still lists it.
      await page.keyboard.press("ControlOrMeta+k")
      await expect(page.locator("[cmdk-input]")).toBeVisible({ timeout: TIMEOUT })
      const recent = page.locator("[cmdk-group]", { hasText: /^Recent/ })
      await expect(recent.locator(`[cmdk-item][data-href="${rowHref}"]`)).toBeVisible({ timeout: TIMEOUT })
      await page.keyboard.press("Escape")
    } finally {
      const cleaned = await page.evaluate(async ({ slug, workspace }) => {
        // eslint-disable-next-line no-restricted-syntax -- Browser-evaluated fixtures cannot capture the app apiFetch import.
        const response = await fetch(`/api/v1/pages/${encodeURIComponent(slug)}?workspace_id=${workspace}`, { method: "DELETE" })
        return response.ok
      }, fixture)
      expect(cleaned, "delete the page created by this test").toBeTruthy()
    }

    // Deleted, the page is gone from the list — and so from Recent, even
    // though this browser still holds the row: Recent is checked against
    // the authorised list on every open, never trusted on its own.
    const again = await openPalette(page)
    await again.fill(fixture.name)
    // Nothing else carries that name: not the Artifacts group, not Recent.
    await expect(page.getByText("No results found.")).toBeVisible({ timeout: TIMEOUT })
    await expect(page.locator(`[cmdk-item][data-href="${rowHref}"]`)).toHaveCount(0)
  })

  test("a person opens that person's panel on the Members page", async ({ page }) => {
    await openPalette(page)
    const hit = await firstRow(page, /\/settings\/members\?member=/)
    expect(hit, "seeded palette is missing members").not.toBeNull()
    await hit!.row.click()

    // Two bugs in one step, historically: the settings deep link worked on a
    // full page load but not on a click (the layout read window.location
    // during a client-side transition), and the roster then gave no sign of
    // which person had been picked. Members is its own page now; the link
    // must still land on it with that person open.
    //
    // The page reads ?member= once and drops it (settings T12, kept since
    // #3056): the Peek keeps its own history entry, and leaving the param in
    // the URL made Back reopen the person. So the URL proves the page, and
    // the open Peek proves the person — the one the row named.
    await expect(page).toHaveURL(/\/settings\/members(?:\?|$)/, { timeout: TIMEOUT })
    await expect(page.getByRole("region", { name: `Member details: ${hit!.name}`, exact: true }))
      .toBeVisible({ timeout: TIMEOUT })
  })

  test("a credential opens that credential, not the vault", async ({ page }) => {
    await openPalette(page)
    const hit = await firstRow(page, /\/credentials\?id=/)
    expect(hit, "seeded palette is missing credentials").not.toBeNull()
    await hit!.row.click()

    await expect(page).toHaveURL(/\/credentials\?id=/, { timeout: TIMEOUT })
    // The secret's own page (vault Q03), not the list: its name is the page
    // heading, and the panel is its level with its sections (Harbor 4).
    await expect(page.getByRole("heading", { level: 1, name: hit!.name, exact: true })).toBeVisible({ timeout: TIMEOUT })
    const level = page.locator("[data-slot=vault-level]")
    await expect(level.getByRole("heading", { name: hit!.name, exact: true })).toBeVisible({ timeout: TIMEOUT })
    await expect(level.getByTestId("vault-level-overview")).toHaveAttribute("aria-current", "page")
  })
})

test.describe("⌘K — the panel itself", () => {
  test("ranks a name match above a mention of it", async ({ page }) => {
    // "gmail" used to match "Rewrite the HarborliGht reADMe so a newcomer can
    // folLow it" through cmdk's subsequence matcher, and rank it FIRST.
    const input = await openPalette(page)
    await input.fill("gmail")
    // Assert on what cmdk MATCHED (data-value), not on the visible text: a
    // person legitimately matches through their email address while the row
    // shows only their name. What must never survive is a value that merely
    // contains the letters scattered through it.
    for (const row of await page.locator("[cmdk-item]").all()) {
      const value = (await row.getAttribute("data-value")) ?? ""
      expect(value.toLowerCase(), `row "${value}" matched "gmail" as a subsequence`).toContain("gmail")
    }
  })

  test("says which keys drive it", async ({ page }) => {
    await openPalette(page)
    // Scoped to the hint strip: "open" and "close" are ordinary words that
    // appear in result rows and all over the dashboard underneath.
    const hints = page.getByTestId("palette-hints")
    await expect(hints).toContainText("navigate")
    await expect(hints).toContainText("open")
    await expect(hints).toContainText("close")
    await expect(hints.getByText("esc")).toBeVisible()
  })

  test("closes on Escape", async ({ page }) => {
    const input = await openPalette(page)
    await expect(input).toBeVisible()
    await page.keyboard.press("Escape")
    await expect(input).toBeHidden({ timeout: TIMEOUT })
  })
})

test.describe("top bar — two bells; the status lives in the Activity panel", () => {
  // PAR-001 (v67): the bar ends with the two bells. The connection and fleet
  // pill moved into the Activity bell's panel as its "Now" summary line.
  test("states the connection, and the fleet only when it is live", async ({ page }) => {
    await page.goto("/")
    await expect(page.getByTestId("activity-trigger")).toBeVisible({ timeout: TIMEOUT })
    await expect(page.getByTestId("system-status-pill")).toHaveCount(0)
    await page.getByTestId("activity-trigger").click()
    const line = page.getByTestId("activity-status-summary")
    await expect(line).toBeVisible({ timeout: TIMEOUT })

    // NOT specifically "Online": that depends on the websocket connecting on
    // the runner. Assert the line states A known one.
    await expect(line).toContainText(/Online|Connecting|Reconnecting|Offline/)

    const text = (await line.innerText()).replace(/\s+/g, " ")
    if (!/Online/.test(text)) {
      // Not connected: the counts are last-known, so the line must not
      // recite them.
      expect(text).not.toMatch(/agents?|running|idle|errors?|queued/)
    } else {
      // Connected: v67's summary is the census, "N agents · N running · N idle".
      await expect(line).toHaveText(/^Online · \d+ agents · \d+ running · \d+ idle$/, { timeout: TIMEOUT })
    }
  })

  test("carries Activity and Inbox, and no third bell", async ({ page }) => {
    await page.goto("/")
    await expect(page.getByTestId("activity-trigger")).toBeVisible({ timeout: TIMEOUT })
    await expect(page.getByTestId("bell-trigger")).toBeVisible()
    // The notification bell rendered a table nothing in the product ever
    // wrote to, so it was permanently empty by construction.
    await expect(page.getByTestId("notifications-trigger")).toHaveCount(0)
  })

  test("Activity and Inbox draw the same panel chrome", async ({ page }) => {
    await page.goto("/")
    for (const testId of ["activity", "bell"]) {
      await page.getByTestId(`${testId}-trigger`).click()
      const panel = page.getByTestId(`${testId}-popover`)
      await expect(panel).toBeVisible({ timeout: TIMEOUT })
      await page.keyboard.press("Escape")
      await expect(panel).toBeHidden({ timeout: TIMEOUT })
    }
  })
})
