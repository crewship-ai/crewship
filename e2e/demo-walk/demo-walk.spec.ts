// Opens every sample the demo seed creates and fails when a person would see
// anything but its content: a refusal, a "not shared yet", an endless wait, a
// broken picture or an empty canvas. See README.md.
import { writeFile } from "node:fs/promises"
import { test as base, errors, expect, type APIRequestContext, type BrowserContext, type Locator, type Page } from "@playwright/test"
import { apiAs, loginStorageState, provisionMember } from "../acceptance/prd/auth"
import { samples, type Kind } from "./catalog"

const ORIGIN = process.env.DEMO_WALK_ORIGIN ?? ""
const WORKSPACE = process.env.DEMO_WALK_WORKSPACE ?? ""
const ACCOUNT = { email: process.env.DEMO_WALK_EMAIL ?? "", password: process.env.DEMO_WALK_PASSWORD ?? "" }
/** Kinds whose application this server must have: a sample missing because its application is missing is a failure. */
const KINDS = new Set((process.env.DEMO_WALK_KINDS ?? "word,sheet,cad,fig,app").split(",") as Kind[])
const OPEN_MS = 90_000
const VIEWPORT = { width: 1440, height: 1000 }

type Who = "owner" | "member"
interface Shared { api: APIRequestContext; people: Record<Who, () => Promise<BrowserContext>> }

const test = base.extend<object, { shared: Shared }>({
  // One sign-in per person and worker: a session that refreshed itself retires
  // the cookies any other context started from.
  shared: [async ({ browser }, use) => {
    expect(ORIGIN && WORKSPACE && ACCOUNT.email && ACCOUNT.password, "DEMO_WALK_ORIGIN, _WORKSPACE, _EMAIL and _PASSWORD are required").toBeTruthy()
    const api = await apiAs(ORIGIN, await loginStorageState(ORIGIN, ACCOUNT))
    const open: Partial<Record<Who, Promise<BrowserContext>>> = {}
    const enter = (who: Who, account: () => Promise<typeof ACCOUNT>) => () => open[who] ??= (async () =>
      browser.newContext({ baseURL: ORIGIN, viewport: VIEWPORT, storageState: await loginStorageState(ORIGIN, await account()) }))()
    await use({ api, people: {
      owner: enter("owner", async () => ACCOUNT),
      member: enter("member", async () => (await provisionMember(api, ORIGIN, { id: WORKSPACE, slug: "" }, "MEMBER", "Demo walk member")).account),
    } })
    for (const context of Object.values(open)) await (await context).close()
    await api.dispose()
  }, { scope: "worker", timeout: 60_000 }],
})

/** What a person must never meet in a sample. */
const REFUSED = /not shared|shared here yet|published yet|not available|isn.t available|cannot be opened|could not be (opened|loaded|read|shown)|did not connect|need Edit access|only available at|connection to the editor ended|Something went wrong|Waiting for (the )?(first|data|container)/i

/** Script errors and failed requests of a page; `refused` holds the 4xx answers, which a page may expect. */
function watch(page: Page) {
  const seen = { errors: [] as string[], refused: [] as string[] }
  page.on("pageerror", error => seen.errors.push(`script error: ${error.message.slice(0, 200)}`))
  page.on("response", response => {
    const url = new URL(response.url()), status = response.status()
    if (url.origin !== ORIGIN || !url.pathname.startsWith("/api/") || status < 400) return
    // 429: the walk itself was too fast for the server's limit, so its result says nothing.
    ;(status >= 500 || status === 429 ? seen.errors : seen.refused).push(`${status} ${url.pathname}`)
  })
  return seen
}

// A busy editor can miss the stable frames needed for a locator screenshot.
// Leave the next measurement to the existing opening deadline.
async function sampleArea(area: Locator) {
  try {
    return (await area.screenshot({ animations: "disabled" })).toString("base64")
  } catch (error) {
    if (error instanceof errors.TimeoutError) return undefined
    throw error
  }
}

/**
 * How much of the area stands out from its background, in percent. Read from a
 * real screenshot, so it also sees inside the editors' frames. Colours alone do
 * not tell: the grid of an empty drawing has nine of them.
 */
async function ink(page: Page, area: Locator, crop: number[]): Promise<number> {
  const png = await sampleArea(area)
  if (!png) return 0
  return page.evaluate(async ([data, part]) => {
    const bytes = Uint8Array.from(atob(data), c => c.charCodeAt(0))
    const image = await createImageBitmap(new Blob([bytes], { type: "image/png" }))
    const canvas = new OffscreenCanvas(image.width, image.height), draw = canvas.getContext("2d")!
    draw.drawImage(image, 0, 0)
    const [x, y, w, h] = [image.width * part[0], image.height * part[1], image.width * part[2], image.height * part[3]].map(Math.round)
    const { data: px } = draw.getImageData(x, y, w, h), seen = new Map<number, number>()
    for (let i = 0; i < px.length; i += 4) { const c = px[i] >> 3 << 10 | px[i + 1] >> 3 << 5 | px[i + 2] >> 3; seen.set(c, (seen.get(c) ?? 0) + 1) }
    const back = [...seen].sort((a, b) => b[1] - a[1])[0][0], base = [back >> 10 << 3, (back >> 5 & 31) << 3, (back & 31) << 3]
    let strong = 0
    for (let i = 0; i < px.length; i += 4) if (base.some((value, channel) => Math.abs(px[i + channel] - value) > 70)) strong++
    return 100 * strong / (px.length / 4)
  }, [png, crop] as const)
}

const WHOLE = [0, 0, 1, 1]
/** The canvas alone: the editors' own bars and side panels are busy even over an empty drawing. */
const CANVAS = [.3, .33, .4, .38]

/** Measured: an empty drawing 0.14 and an empty design 0; the lightest sample document 1.6. */
async function drawn(page: Page, area: Locator, what: string, crop = WHOLE, least = 0.6) {
  await expect.poll(() => ink(page, area, crop), { message: `${what} is drawn, not blank`, timeout: OPEN_MS, intervals: [500, 1000, 2000] }).toBeGreaterThan(least)
}

/**
 * FigCraft starts on its own home screen, which is far from blank, and only then
 * shows the design. The design's tab, after the room for the house, is then lit against the bar.
 */
async function designOpen(page: Page, frame: Locator): Promise<boolean> {
  const png = await sampleArea(frame)
  if (!png) return false
  return page.evaluate(async data => {
    const image = await createImageBitmap(new Blob([Uint8Array.from(atob(data), c => c.charCodeAt(0))], { type: "image/png" }))
    const canvas = new OffscreenCanvas(image.width, image.height), draw = canvas.getContext("2d")!
    draw.drawImage(image, 0, 0)
    const [tab, bar] = [64, image.width >> 1].map(x => draw.getImageData(x, 8, 1, 1).data)
    return [0, 1, 2].some(channel => Math.abs(tab[channel] - bar[channel]) > 8)
  }, png)
}

base("drawing checks survive a missing frame and still reject a blank editor", async ({ page }) => {
  const frame = page.locator("iframe")
  page.setDefaultTimeout(100)
  expect(await ink(page, frame, CANVAS)).toBe(0)
  expect(await designOpen(page, frame)).toBe(false)

  page.setDefaultTimeout(15_000)
  await page.setContent('<iframe style="border:0;width:400px;height:300px"></iframe>')
  expect(await ink(page, frame, CANVAS)).toBe(0)
  expect(await designOpen(page, frame)).toBe(false)

  await page.frameLocator("iframe").locator("body").evaluate(body => {
    body.style.cssText = "margin:0;height:100vh;background:linear-gradient(to right,black 45%,white 45%)"
  })
  await drawn(page, frame, "the document", CANVAS)
  expect(await designOpen(page, frame)).toBe(true)
})

async function pictures(area: Locator, what: string) {
  await expect.poll(() => area.locator("img").evaluateAll(all => (all as HTMLImageElement[]).filter(img => img.loading !== "lazy" && !(img.complete && img.naturalWidth > 0)).length),
    { message: `${what}: every picture loads`, timeout: 30_000 }).toBe(0)
}

// IntersectionObserver can set aria-busy after the first commit. A model
// outside the App's scrollport loads lazily and may never draw.
function pendingModels(screen: Locator) {
  return screen.locator('.app-model:not([data-state="ready"])').evaluateAll(models => models
    .filter(model => {
      const view = model.closest(".app-kit-scroll")!.getBoundingClientRect()
      const box = model.getBoundingClientRect()
      return box.bottom > view.top && box.top < view.bottom && box.right > view.left && box.left < view.right
    }).map(model => model.getAttribute("data-state")))
}

async function opened(page: Page, kind: Kind) {
  const main = page.locator("main").last()
  const refused = main.getByText(REFUSED).filter({ visible: true }).first()
  const settle = async (ready: Locator) => {
    await expect(ready.or(refused).first()).toBeVisible({ timeout: OPEN_MS })
    if (await refused.isVisible()) throw new Error(`A person sees: ${(await refused.innerText()).slice(0, 200)}`)
  }
  if (kind === "app") {
    const app = page.locator(".app-kit")
    await settle(app)
    const tabs = app.locator(".app-nav button"), count = await tabs.count()
    for (let i = 0; i < Math.max(count, 1); i++) {
      const tab = count ? tabs.nth(i) : null
      // The first screen is usually open already. Clicking its current tab
      // waits for stable animation frames while software 3D is starting.
      if (tab && await tab.getAttribute("aria-current") !== "page") await tab.click()
      if (tab) await expect(tab).toHaveAttribute("aria-current", "page")
      const screen = app.locator(".app-kit-screen"), name = tab ? await tab.innerText() : "the screen"
      if (tab) await expect(app.locator(".app-kit-scroll")).toHaveAttribute("aria-label", name)
      await expect(screen, `${name} has content`).toHaveText(/\S[\s\S]{19,}\S/, { useInnerText: true, timeout: 30_000 })
      await expect(screen.locator('[aria-busy="true"], [data-slot="skeleton"]').filter({ visible: true }), `${name} finishes loading`).toHaveCount(0, { timeout: 30_000 })
      await expect.poll(() => pendingModels(screen), { message: `${name}: visible 3D models are drawn`, timeout: OPEN_MS }).toEqual([])
      await pictures(screen, name)
      if (await refused.isVisible()) throw new Error(`${name}: a person sees: ${(await refused.innerText()).slice(0, 200)}`)
      await drawn(page, screen, name, WHOLE, 0.1)
    }
    return
  }
  const file = kind !== "word" && kind !== "sheet"
  const host = page.getByTestId(file ? "file-craft-editor" : "native-editor")
  await settle(file ? host.getByRole("status").filter({ hasText: /View only|Editing/ }) : host.getByRole("status").filter({ hasText: /Read-only|Ready to edit|Saved/ }))
  const frame = host.locator("iframe").first()
  await expect(frame).toBeVisible({ timeout: OPEN_MS })
  if (kind === "fig") await expect.poll(() => designOpen(page, frame), { message: "the design is open, not FigCraft's home screen", timeout: OPEN_MS }).toBe(true)
  await drawn(page, frame, "the document", CANVAS)
  if (await refused.isVisible()) throw new Error(`A person sees: ${(await refused.innerText()).slice(0, 200)}`)
}

for (const sample of samples()) {
  if (!KINDS.has(sample.kind)) continue
  for (const who of ["owner", "member"] as const) {
    test(`${sample.kind} · ${sample.name} · ${who}`, async ({ shared }, info) => {
      const page = await (await shared.people[who]()).newPage(), broken = watch(page)
      const started = Date.now()
      try {
        await page.goto(`/artifacts/${sample.slug}?workspace_id=${encodeURIComponent(WORKSPACE)}`)
        await opened(page, sample.kind).catch(error => { throw new Error([String(error), ...broken.errors, ...broken.refused].join("\n")) })
        info.annotations.push({ type: "opened", description: `${Date.now() - started} ms` })
        expect(broken.errors, "no script error and no failed request").toEqual([])
      } finally {
        if (broken.refused.length) info.annotations.push({ type: "refused", description: broken.refused.join(", ") })
        await writeFile(info.outputPath("seen.png"), await page.screenshot().catch(() => Buffer.alloc(0)))
        await page.close()
      }
    })
  }
}

test("every demo page shows its data", async ({ shared }, info) => {
  test.setTimeout(5 * 60_000)
  const known = new Set(samples().map(sample => sample.slug))
  const response = await shared.api.get(`/api/v1/pages?workspace_id=${encodeURIComponent(WORKSPACE)}&limit=200`)
  expect(response.status()).toBe(200)
  const body = await response.json() as { slug: string; name: string }[] | { pages: { slug: string; name: string }[] }
  const pages = (Array.isArray(body) ? body : body.pages).filter(item => !known.has(item.slug))
  expect(pages.length, "the seed creates pages with panels").toBeGreaterThan(0)
  const context = await shared.people.owner(), outsider = (await shared.people.member()).request
  for (const item of pages) await test.step(item.name, async () => {
    const priorErrors = info.errors.length
    // These pages belong to crews, and the member is in none of them.
    expect.soft((await outsider.get(`/api/v1/pages/${item.slug}?workspace_id=${encodeURIComponent(WORKSPACE)}`)).status(), `${item.name} stays inside its crew`).toBe(404)
    const page = await context.newPage(), broken = watch(page)
    try {
      await page.goto(`/pages/${item.slug}?workspace_id=${encodeURIComponent(WORKSPACE)}`)
      const main = page.locator("main").last()
      await expect.soft(main.getByText(item.name).filter({ visible: true }).first(), `${item.name} opens`).toBeVisible({ timeout: 20_000 })
      await expect.soft(main.locator('[aria-busy="true"], [data-slot="skeleton"]').filter({ visible: true }), `${item.name} finishes loading`).toHaveCount(0, { timeout: 20_000 })
      expect.soft(await main.getByText(REFUSED).filter({ visible: true }).allInnerTexts(), `${item.name}: nothing is refused or waiting`).toEqual([])
      expect.soft(await main.locator('[data-slot="status-item"] > span').evaluateAll(all => all.filter(el => el.scrollWidth > el.clientWidth + 1).map(el => el.textContent)), `${item.name}: no text runs over its neighbour`).toEqual([])
      expect.soft(broken.errors, `${item.name}: no script error and no failed request`).toEqual([])
      const image = await page.screenshot()
      await writeFile(info.outputPath(`${item.slug}.png`), image)
      if (info.errors.length > priorErrors) await writeFile(info.outputPath("seen.png"), image)
    } catch (error) {
      await page.screenshot({ path: info.outputPath("seen.png") }).catch(() => {})
      throw error
    } finally { await page.close() }
  })
})

// Not a sample, but the way to one: the switcher on a page whose address names a workspace.
test("switching the workspace on a linked page shows the other library", async ({ shared }) => {
  const created = await shared.api.post("/api/v1/workspaces", { data: { name: "Demo walk switch", slug: `demo-walk-${Date.now().toString(36)}` } })
  expect(created.status()).toBe(201)
  const other = (await created.json() as { id: string }).id
  const page = await (await shared.people.owner()).newPage()
  try {
    const first = samples().filter(sample => KINDS.has(sample.kind)).at(-1)!
    await page.goto(`/artifacts?workspace_id=${encodeURIComponent(WORKSPACE)}`)
    const card = page.locator("main").last().getByText(first.name, { exact: true }).filter({ visible: true }).first()
    await expect(card).toBeVisible({ timeout: 30_000 })
    const choose = async (from: RegExp, to: RegExp) => {
      await page.getByRole("button", { name: from }).first().click()
      await page.getByRole("menuitem", { name: to }).or(page.getByRole("menuitemradio", { name: to })).or(page.getByRole("option", { name: to })).first().click()
    }
    const home = (await (await shared.api.get("/api/v1/workspaces")).json() as { id: string; name: string }[]).find(item => item.id === WORKSPACE)!.name
    const named = (name: string) => new RegExp(name.replace(/[.*+?^${}()|[\]\\]/g, "\\$&"))
    await choose(named(home), /Demo walk switch/)
    await expect(page).toHaveURL(url => url.searchParams.get("workspace_id") === other)
    await expect(card).toHaveCount(0)
    await expect(page.getByRole("heading", { name: "No artifacts yet" }), "the other library is shown, not a loading page").toBeVisible({ timeout: 20_000 })
    await choose(/Demo walk switch/, named(home))
    await expect(card, "and back").toBeVisible({ timeout: 20_000 })
  } catch (error) {
    await page.screenshot({ path: test.info().outputPath("seen.png") }).catch(() => {})
    throw error
  } finally { await page.close() }
})

test("the card of a page with panels shows them", async ({ shared }, info) => {
  const page = await (await shared.people.owner()).newPage()
  try {
    await page.goto(`/artifacts?workspace_id=${encodeURIComponent(WORKSPACE)}`)
    for (const name of ["Crewship Lab", "Unpaid invoices", "Live container monitor", "Form delivery", "Missed inquiries", "Refund opportunities"]) {
      const card = page.getByRole("button", { name: `Open ${name}`, exact: true })
      await card.scrollIntoViewIfNeeded({ timeout: 30_000 })
      await expect(card.locator("[data-panels-preview]").or(card.locator("..").locator("[data-panels-preview]")).first(), `${name}: its card shows its panels`).toBeVisible({ timeout: 20_000 })
      await writeFile(info.outputPath("cards.png"), await page.screenshot())
    }
  } catch (error) {
    await page.screenshot({ path: test.info().outputPath("seen.png") }).catch(() => {})
    throw error
  } finally { await page.close() }
})
