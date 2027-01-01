import { randomUUID } from "node:crypto"
import { test, expect, type Page } from "@playwright/test"

// Shell geometry — #2156.
//
// SidebarInset renders <main> as a flex item (`w-full flex-1`). Without
// `min-w-0` it keeps `min-width: auto`, so its min-content width is set by
// whatever the page renders inside it. A page with a wide descendant then
// pushes the inset past the 64px icon rail: the inset measures a full
// viewport wide while starting at x=64, and the last 64px of the page —
// the account menu included — is clipped.
//
// Nothing on the path scrolls horizontally, so document.scrollWidth stays at
// the viewport width and the clipped strip cannot be reached at all. That is
// what makes this worth a geometric test rather than a class assertion: the
// bug is invisible to jsdom (the markup is fine, the layout is not) and
// invisible to an overflow check on <html> (there is no overflow to find,
// only clipping).
//
// /activity?run=<id> is the page that first tripped it — the run steps rail
// renders long single-line step output — but the defect is in the shell, so
// the assertion is "no page's inset exceeds the viewport", not "this page".
//
// Uses the bare @playwright/test `page` rather than the auth fixture: the
// fixture lands every spec on "/" first, and this one measures a freshly
// navigated page. storageState from global-setup still authenticates it.

const VIEWPORT = { width: 1600, height: 950 }

test.describe("short chat viewport", () => {
  test.use({ hasTouch: true, isMobile: true })

  for (const viewport of [{ width: 667, height: 375 }, { width: 844, height: 390 }, { width: 915, height: 412 }, { width: 390, height: 844 }]) {
    for (const available of [true, false]) {
      test(`the chat composer fits at ${viewport.width}×${viewport.height} with Docker ${available ? "available" : "unavailable"}`, async ({ page }) => {
        await page.setViewportSize(viewport)
        await page.route("**/api/v1/system/runtime", (route) => route.fulfill({ json: { available } }))
        const runtime = page.waitForResponse("**/api/v1/system/runtime")
        await page.goto("/chat/jordan")
        await runtime
        await expect(page.getByRole("button", { name: "New chat" }).first()).toBeVisible()
        const banner = page.getByText("Docker is not running.", { exact: true })
        if (available) {
          await expect(banner).toBeHidden()
        } else {
          await expect(banner).toBeVisible()
        }

        const editor = page.locator("textarea[data-slot=input-group-control]")
        await expect(editor).toBeVisible()
        await expect.poll(() => editor.evaluate((element) =>
          element.closest("[data-slot=input-group]")!.getBoundingClientRect().bottom -
          element.closest(".surface-pane")!.getBoundingClientRect().bottom,
        )).toBeLessThanOrEqual(1)

        await editor.fill("@jord")
        const suggestion = page.getByRole("option", { name: /@jordan/ })
        await expect(suggestion).toBeVisible()
        await expect.poll(() => suggestion.evaluate((element) => {
          const rect = element.getBoundingClientRect()
          const hit = document.elementFromPoint(rect.x + rect.width / 2, rect.y + rect.height / 2)
          return !!hit && element.contains(hit)
        })).toBe(true)

        await suggestion.tap()
        await expect(editor).toHaveValue(/@jordan/i)
        await expect(editor).toBeFocused()

        await editor.fill(Array.from({ length: 12 }, (_, i) => `Draft line ${i + 1}`).join("\n"))
        const send = page.locator("form").filter({ has: editor }).locator('button[type="submit"]')
        await expect(send).toBeVisible()
        await expect.poll(() => send.evaluate((element) => {
          const rect = element.getBoundingClientRect()
          const hit = document.elementFromPoint(rect.x + rect.width / 2, rect.y + rect.height / 2)
          const paneBottom = element.closest(".surface-pane")!.getBoundingClientRect().bottom
          return rect.bottom <= Math.min(paneBottom, window.innerHeight) + 1 &&
            !!hit && element.contains(hit)
        })).toBe(true)
      })
    }
  }
  test("a short chat keeps failed upload actions and the latest reply reachable", async ({ page }) => {
    await page.setViewportSize({ width: 667, height: 375 })
    await page.route("**/api/v1/system/runtime", route => route.fulfill({ json: { available: false } }))
    await page.route("**/api/v1/agents/*/chats/*/attachments?workspace_id=*",
      route => route.fulfill({ status: 413, json: { error: "test upload rejected" } }))
    const roster = page.waitForResponse(response => {
      const url = new URL(response.url())
      return url.pathname === "/api/v1/agents" && url.searchParams.has("workspace_id") && response.ok()
    })
    await page.goto("/chat/jordan")
    const agents = await roster
    const workspace = new URL(agents.url()).searchParams.get("workspace_id")!
    const jordan = (await agents.json() as { id: string; slug: string }[]).find(agent => agent.slug === "jordan")
    expect(jordan).toBeDefined()
    const session = randomUUID()
    const created = await page.request.post(`/api/v1/agents/${jordan!.id}/chats?workspace_id=${workspace}`, {
      data: { session_id: session, origin: "UI" },
    })
    expect(created.ok()).toBe(true)
    await page.route("**/api/v1/chats/*/participants?workspace_id=*", route => route.fulfill({
      json: { participants: Array.from({ length: 5 }, (_, i) => ({ user_id: `test-mention-${i}`, full_name: `Teammate ${i}` })) },
    }))
    await page.route("**/api/v1/chats/*/messages?workspace_id=*", route => route.fulfill({
      json: {
        messages: Array.from({ length: 20 }, (_, i) => ({
          id: `short-chat-message-${i}`,
          role: i % 2 === 0 ? "user" : "assistant",
          content: i === 19 ? "Newest reply in the short chat" : `Earlier chat message ${i + 1}`,
          ts: new Date(Date.UTC(2026, 10, 24, 9, i)).toISOString(),
        })),
      },
    }))
    await page.goto(`/chat/jordan?session=${session}`)
    await expect(page.getByText("Docker is not running.", { exact: true })).toBeVisible()
    const editor = page.locator("textarea[data-slot=input-group-control]")
    await expect(editor).toBeVisible()
    await page.setViewportSize({ width: 667, height: 575 })
    await editor.fill("@")
    const matches = page.getByRole("listbox", { name: "Mention suggestions" })
    await expect(matches.getByRole("option")).toHaveCount(6)
    for (let i = 0; i < 5; i++) await editor.press("ArrowDown")
    await expect(matches.getByRole("option", { selected: true })).toBeInViewport({ ratio: 0.5 })
    await editor.press("Escape")
    await page.setViewportSize({ width: 667, height: 375 })
    await editor.fill(Array.from({ length: 12 }, (_, i) => `Draft line ${i + 1}`).join("\n"))
    const put = page.waitForRequest(request => request.method() === "POST" && request.url().includes("/attachments?"))
    const chooser = page.waitForEvent("filechooser")
    await page.getByRole("button", { name: "Add files and more", exact: true }).click()
    await page.getByRole("menuitem", { name: /^Add files or photos/ }).click()
    await (await chooser).setFiles({ name: "sample.txt", mimeType: "text/plain", buffer: Buffer.from("local test attachment") })
    await put
    const failed = page.locator('[data-status="error"]').filter({ hasText: "sample.txt" })
    await expect(failed).toContainText("Upload failed")
    const send = editor.locator("xpath=ancestor::form").locator('button[type="submit"]')
    await expect(send).toHaveAttribute("aria-disabled", "true")
    await expect.poll(() => send.evaluate(element => {
      const rect = element.getBoundingClientRect()
      return element.contains(document.elementFromPoint(rect.x + rect.width / 2, rect.y + rect.height / 2))
    })).toBe(true)
    await failed.getByRole("button", { name: "Retry sample.txt" }).click({ trial: true })
    await failed.getByRole("button", { name: "Remove sample.txt" }).click()
    await expect(failed).toHaveCount(0)
    await page.setViewportSize({ width: 667, height: 575 })
    await editor.fill("")
    const newest = page.getByText("Newest reply in the short chat", { exact: true })
    await expect(newest).toBeInViewport({ ratio: 0.5 })
    await expect(editor).toBeInViewport({ ratio: 0.5 })

    const transcript = page.locator('[data-slot="chat-transcript"]').getByRole("log")
    const history = transcript.getByTestId("virtuoso-scroller")
    await expect.poll(() => history.evaluate((element) => element.scrollHeight - element.clientHeight)).toBeGreaterThan(80)
    const pane = page.locator('[data-slot="compact-chat-scroll"]')
    await expect.poll(() => pane.evaluate(element => element.scrollTop)).toBeCloseTo(0, 0)
    // A real wheel: the thread stops following its end when the reader scrolls up.
    // At the edge, because the jump button appears over the middle.
    await history.hover({ position: { x: 20, y: 20 } })
    await page.mouse.wheel(0, -10_000)
    await expect.poll(() => history.evaluate(element => element.scrollTop)).toBeCloseTo(0, 0)
    await page.mouse.wheel(0, 60)
    await expect.poll(() => history.evaluate(element => element.scrollTop)).toBeCloseTo(60, 0)
    const jumpToLatest = transcript.getByRole("button", { name: /^Jump to latest/ })
    await expect(jumpToLatest).toBeVisible()
    await expect(newest).not.toBeInViewport()

    // Model the last turn gaining another block while the user reads upthread.
    await history.evaluate(element => {
      const growth = document.createElement("p")
      growth.dataset.testStreamGrowth = ""
      growth.style.height = "48px"
      growth.textContent = "Another block of the latest answer"
      element.firstElementChild!.appendChild(growth)
    })
    await page.setViewportSize({ width: 667, height: 595 })
    await expect(jumpToLatest).toBeVisible()
    await expect.poll(() => history.evaluate(element => element.scrollTop)).toBeCloseTo(60, 0)
    await history.locator("[data-test-stream-growth]").evaluate(element => element.remove())
    await jumpToLatest.click()
    await expect(newest).toBeInViewport({ ratio: 0.5 })
    await expect(editor).toBeInViewport({ ratio: 0.5 })
  })
  // A chat that began empty keeps the plain thread, without the list above. A chat opened again has the list.
  // The tab bar goes at the tap and the keyboard comes a moment later (after), which is not the same as both at once.
  const phone = { viewport: { width: 390, height: 844 }, keyboard: 336 }
  for (const { where, thread, viewport, messages, keyboard, after } of [
    { where: "above a phone's keyboard", thread: "plain thread", ...phone, messages: 2, after: 0 },
    ...["plain thread", "list"].flatMap(thread => [0, 300].map(after => ({ where: `above a phone's keyboard, ${after} ms after the tap, in a long chat`, thread, ...phone, messages: 20, after }))),
  ]) test(`the ${thread} shows its newest reply whole while a message is written ${where}`, async ({ page }) => {
    await page.setViewportSize(viewport)
    // The keyboard covers the lower part of the visual viewport; the page keeps its own height.
    await page.addInitScript(() => {
      const own = Object.getOwnPropertyDescriptor(VisualViewport.prototype, "height")!.get!
      Object.defineProperty(window.visualViewport!, "height", { get() { return own.call(this) - Number(document.documentElement?.dataset.testKeyboard ?? 0) } })
    })
    await page.addInitScript(on => window.localStorage.setItem("crewship.virtualChat", on), thread === "list" ? "1" : "0")
    await page.route("**/api/v1/system/runtime", route => route.fulfill({ json: { available: true } }))
    // The seeded agent has no model account; without this answer no notice says so.
    await page.route("**/api/v1/chats/*/run-preflight?*", route => route.fulfill({ status: 404, json: { error: "test" } }))
    const roster = page.waitForResponse(response => {
      const url = new URL(response.url())
      return url.pathname === "/api/v1/agents" && url.searchParams.has("workspace_id") && response.ok()
    })
    await page.goto("/chat/jordan")
    const agents = await roster
    const workspace = new URL(agents.url()).searchParams.get("workspace_id")!
    const jordan = (await agents.json() as { id: string; slug: string }[]).find(agent => agent.slug === "jordan")
    expect(jordan).toBeDefined()
    const session = randomUUID()
    const created = await page.request.post(`/api/v1/agents/${jordan!.id}/chats?workspace_id=${workspace}`, {
      data: { session_id: session, origin: "UI" },
    })
    expect(created.ok()).toBe(true)
    await page.route("**/api/v1/chats/*/messages?workspace_id=*", route => route.fulfill({
      json: {
        messages: Array.from({ length: messages }, (_, i) => ({
          id: `plain-chat-message-${i}`,
          role: i % 2 === 0 ? "user" : "assistant",
          content: i === messages - 1 ? "Newest reply in the plain thread" : `Earlier chat message ${i + 1}`,
          ts: new Date(Date.UTC(2026, 10, 24, 9, i)).toISOString(),
        })),
      },
    }))
    await page.goto(`/chat/jordan?session=${session}`)
    await expect(page.getByText("Docker is not running.", { exact: true })).toHaveCount(0)
    await expect(page.getByText("Jordan can’t run yet", { exact: true })).toHaveCount(0)
    await expect(page.locator('[data-slot="chat-transcript"]').getByTestId("virtuoso-scroller")).toHaveCount(thread === "list" ? 1 : 0)
    // The chat opened at its end; what follows is about staying there.
    await expect(page.getByText("Newest reply in the plain thread", { exact: true })).toBeInViewport({ ratio: 0.95 })
    // With room, the person is told who can see the chat before writing anything.
    const note = page.getByTestId("private-chat-note")
    await expect(note).toBeVisible()
    // While somebody writes, the tab bar is gone and the thread has its smallest height.
    const editor = page.locator("textarea[data-slot=input-group-control]")
    await editor.focus()
    if (after) await page.waitForTimeout(after)
    await page.evaluate((height) => {
      document.documentElement.dataset.testKeyboard = String(height)
      window.visualViewport!.dispatchEvent(new Event("resize"))
    }, keyboard)
    await expect(page.locator('[data-slot="mobile-tab-bar"]')).toBeHidden()
    await expect(page.getByText("Newest reply in the plain thread", { exact: true })).toBeInViewport({ ratio: 0.95 })
    await expect(editor).toBeInViewport({ ratio: 0.5 })
    // The note steps aside only meanwhile; the header still says the chat is private. Not read yet, the note comes back.
    await expect(note).toBeHidden()
    await expect(page.getByTestId("v5-private-chip")).toBeInViewport({ ratio: 0.99 })
    await page.evaluate(() => {
      document.documentElement.dataset.testKeyboard = "0"
      window.visualViewport!.dispatchEvent(new Event("resize"))
    })
    await editor.blur()
    await expect(note).toBeVisible()
  })

  // With little room two notices share one line: a low window opens with it closed, a phone closes it once somebody writes.
  test("a phone held sideways leaves room for the newest reply", async ({ page }) => {
    await page.setViewportSize({ width: 844, height: 390 })
    await page.route("**/api/v1/system/runtime", route => route.fulfill({ json: { available: true } }))
    await page.route("**/api/v1/chats/*/run-preflight?*", route => route.fulfill({ status: 404, json: { error: "test" } }))
    const roster = page.waitForResponse(response => {
      const url = new URL(response.url())
      return url.pathname === "/api/v1/agents" && url.searchParams.has("workspace_id") && response.ok()
    })
    await page.goto("/chat/jordan")
    const agents = await roster
    const workspace = new URL(agents.url()).searchParams.get("workspace_id")!
    const jordan = (await agents.json() as { id: string; slug: string }[]).find(agent => agent.slug === "jordan")
    expect(jordan).toBeDefined()
    const session = randomUUID()
    const created = await page.request.post(`/api/v1/agents/${jordan!.id}/chats?workspace_id=${workspace}`, {
      data: { session_id: session, origin: "UI" },
    })
    expect(created.ok()).toBe(true)
    await page.route("**/api/v1/chats/*/messages?workspace_id=*", route => route.fulfill({
      json: {
        messages: Array.from({ length: 20 }, (_, i) => ({
          id: `sideways-message-${i}`,
          role: i % 2 === 0 ? "user" : "assistant",
          content: i === 19 ? "Newest reply on a phone held sideways" : `Earlier chat message ${i + 1}`,
          ts: new Date(Date.UTC(2026, 10, 24, 9, i)).toISOString(),
        })),
      },
    }))
    await page.goto(`/chat/jordan?session=${session}`)
    await expect(page.getByText("Newest reply on a phone held sideways", { exact: true })).toBeInViewport({ ratio: 0.95 })
    // The box with the messages is in view as a whole: 48 of its 82 px were, before the lines around it took less.
    await expect(page.locator('[data-slot="chat-transcript"]')).toBeInViewport({ ratio: 0.99 })
    // No room for the note here: the Private mark says all of it, to its last line.
    await expect(page.getByTestId("private-chat-note")).toBeHidden()
    await page.getByTestId("v5-private-chip").click()
    const explanation = page.getByRole("dialog", { name: "Who can see this chat" })
    await expect(explanation).toBeInViewport({ ratio: 0.99 })
    for (const text of [/^Other workspace members can’t open this private chat/, /Don’t share anything the crew must keep separate\.$/]) {
      const said = explanation.getByText(text)
      await said.scrollIntoViewIfNeeded()
      await expect(said).toBeInViewport({ ratio: 0.99 })
    }
  })
  test.describe("by touch", () => {
    test.use({ hasTouch: true, isMobile: true })
    for (const { where, viewport, typing } of [
      { where: "held sideways", viewport: { width: 844, height: 390 }, typing: false },
      { where: "narrow, while typing", viewport: { width: 360, height: 740 }, typing: true },
    ]) test(`a phone ${where} says in full who can open attached files`, async ({ page }) => {
      await page.setViewportSize(viewport)
      await page.route("**/api/v1/system/runtime", route => route.fulfill({ json: { available: true } }))
      const crew = "International Customer Operations and Finance Reporting"
      await page.route(url => url.pathname === "/api/v1/agents", async route => {
        const response = await route.fetch()
        const agents = await response.json() as { slug: string; crew?: { name: string } | null }[]
        await route.fulfill({ response, json: agents.map(agent => agent.slug === "jordan" && agent.crew ? { ...agent, crew: { ...agent.crew, name: crew } } : agent) })
      })
      await page.goto("/chat/jordan")
      const line = page.getByTestId("attachment-audience")
      await expect(line).toContainText(crew)
      if (typing) {
        await page.locator("textarea[data-slot=input-group-control]").focus()
        await expect(page.locator('[data-slot="mobile-tab-bar"]')).toBeHidden()
      }
      // In view as a whole, not cut by the line or left to screen readers only.
      const whole = async (text: string) => {
        const said = line.getByText(text, { exact: true })
        await expect(said).toBeInViewport({ ratio: 0.99 })
        const box = await said.evaluate(el => ({ width: el.getBoundingClientRect().width, cut: el.scrollWidth > el.clientWidth + 1 }))
        expect(box.width).toBeGreaterThan(60)
        expect(box.cut).toBe(false)
      }
      // A finger 21 px above or below the middle still hits the button.
      const reach = async (name: string) => {
        const button = line.getByRole("button", { name })
        await expect(button).toBeInViewport({ ratio: 0.99 })
        expect(await button.evaluate(el => {
          const { left, top, width, height } = el.getBoundingClientRect()
          return [-21, 0, 21].map(by => el.contains(document.elementFromPoint(left + width / 2, top + height / 2 + by)))
        })).toEqual([true, true, true])
        return button
      }
      await whole("Files shared with crew")
      await (await reach("Keep in this chat")).tap()
      await expect(line).toHaveAttribute("data-audience", "chat")
      await whole("Not shared, but crew agents can still open these files")
      await reach("Share with crew")
    })
  })
  for (const { where, viewport, messages, keyboard } of [
    { where: "in a short window", viewport: { width: 667, height: 575 }, messages: 20, keyboard: 0 },
    { where: "above a phone's keyboard", viewport: { width: 390, height: 844 }, messages: 2, keyboard: 336 },
  ]) test(`two notices share one line while a message is written ${where}`, async ({ page }) => {
    await page.setViewportSize(viewport)
    // The keyboard covers the lower part of the visual viewport; the page keeps its own height.
    await page.addInitScript(() => {
      const own = Object.getOwnPropertyDescriptor(VisualViewport.prototype, "height")!.get!
      Object.defineProperty(window.visualViewport!, "height", { get() { return own.call(this) - Number(document.documentElement?.dataset.testKeyboard ?? 0) } })
    })
    await page.addInitScript(() => window.localStorage.setItem("crewship.virtualChat", "0"))
    await page.route("**/api/v1/system/runtime", route => route.fulfill({ json: { available: false } }))
    const roster = page.waitForResponse(response => {
      const url = new URL(response.url())
      return url.pathname === "/api/v1/agents" && url.searchParams.has("workspace_id") && response.ok()
    })
    await page.goto("/chat/jordan")
    const agents = await roster
    const workspace = new URL(agents.url()).searchParams.get("workspace_id")!
    const jordan = (await agents.json() as { id: string; slug: string }[]).find(agent => agent.slug === "jordan")
    expect(jordan).toBeDefined()
    const session = randomUUID()
    const created = await page.request.post(`/api/v1/agents/${jordan!.id}/chats?workspace_id=${workspace}`, {
      data: { session_id: session, origin: "UI" },
    })
    expect(created.ok()).toBe(true)
    await page.route("**/api/v1/chats/*/messages?workspace_id=*", route => route.fulfill({
      json: {
        messages: Array.from({ length: messages }, (_, i) => ({
          id: `plain-chat-message-${i}`,
          role: i % 2 === 0 ? "user" : "assistant",
          content: i === messages - 1 ? "Newest reply" : `Earlier chat message ${i + 1}`,
          ts: new Date(Date.UTC(2026, 10, 24, 9, i)).toISOString(),
        })),
      },
    }))
    await page.goto(`/chat/jordan?session=${session}`)
    await expect(page.getByText("Docker is not running.", { exact: true })).toHaveCount(1)
    // With little room two notices share one line; its button names the one left out.
    const more = page.getByRole("button", { name: "2 notices: Jordan can’t run yet", exact: true })
    // A low window opens with the line closed; a phone has room for both until somebody writes.
    if (keyboard === 0) await expect(more).toHaveAttribute("aria-expanded", "false")
    else await expect(page.getByTestId("v5-missing-credential")).toHaveCount(1)
    // While somebody writes, the tab bar is gone and the thread has its smallest height.
    const editor = page.locator("textarea[data-slot=input-group-control]")
    await editor.focus()
    await page.evaluate((height) => {
      document.documentElement.dataset.testKeyboard = String(height)
      window.visualViewport!.dispatchEvent(new Event("resize"))
    }, keyboard)
    await expect(page.locator('[data-slot="mobile-tab-bar"]')).toBeHidden()
    await editor.fill("Hello")
    await expect(more).toHaveAttribute("aria-expanded", "false")
    await expect(editor).toBeInViewport({ ratio: 0.5 })
    // Nothing is lost: the button opens both notices in full, from the keyboard too.
    await more.focus()
    await page.keyboard.press("Enter")
    await expect(more).toHaveAttribute("aria-expanded", "true")
    await expect(more).toBeFocused()
    await expect(page.getByRole("link", { name: "How to fix", exact: true })).toBeVisible()
    await expect(page.getByTestId("v5-missing-credential")).toBeVisible()
  })

})

/** Every route that renders inside the shell and is reachable on demo data. */
const PAGES = [
  { name: "Dashboard", path: "/" },
  { name: "Inbox", path: "/inbox" },
  { name: "Activity", path: "/activity" },
  { name: "Routines", path: "/routines" },
]

/**
 * The shell's geometry: where <main> starts, how wide it is, and how wide the
 * viewport is. Read from the live layout, which is the only place this bug
 * exists.
 *
 * Waits for the inset rather than reading whatever is mounted at networkidle:
 * the workspace-gated pages render a skeleton first and swap the shell in
 * afterwards, so an immediate read finds no <main> and fails for the wrong
 * reason.
 */
async function insetGeometry(page: Page) {
  const inset = page.locator("[data-slot=sidebar-inset]")
  await inset.waitFor({ state: "attached", timeout: 15_000 })
  return page.evaluate(() => {
    const main = document.querySelector<HTMLElement>("[data-slot=sidebar-inset]")!
    const r = main.getBoundingClientRect()
    return {
      left: Math.round(r.left),
      right: Math.round(r.right),
      width: Math.round(r.width),
      viewport: document.documentElement.clientWidth,
    }
  })
}

test.use({ viewport: VIEWPORT })

for (const { name, path } of PAGES) {
  test(`${name}: the shell inset stays inside the viewport`, async ({ page }) => {
    await page.goto(path)
    await page.waitForLoadState("networkidle")

    const geo = await insetGeometry(page)

    // The inset sits after the icon rail, so its width is the viewport
    // minus wherever it starts. Anything wider overhangs the right edge
    // into clipped space.
    expect(
      geo.right,
      `${name}: the shell inset's right edge is ${geo.right}px on a ${geo.viewport}px viewport ` +
        `(starts at x=${geo.left}, measures ${geo.width}px) — the overhang is clipped and unreachable`,
    ).toBeLessThanOrEqual(geo.viewport)
  })
}

test("a wide descendant does not push the shell inset off-screen", async ({ page }) => {
  await page.goto("/activity")
  await page.waitForLoadState("networkidle")

  const before = await insetGeometry(page)
  expect(before.right).toBeLessThanOrEqual(before.viewport)

  // Put a known-wide element inside the inset and re-measure.
  //
  // This started out as "open a run and hope its steps are wide", which
  // CodeRabbit rightly flagged: a run that never reached a step renders a
  // short rail, and the assertion then passes against the broken shell too.
  // Chasing a guaranteed-wide run through the journal API only moves the
  // guess. The invariant under test is not "the Activity page is wide" — it
  // is "a wide descendant must not push the inset past the rail", which is
  // exactly what min-w-0 buys and what any page can trip. So state it
  // directly, with content this test owns.
  const injected = await page.evaluate((): boolean => {
    const inset = document.querySelector<HTMLElement>("[data-slot=sidebar-inset]")
    if (!inset) return false
    const probe = document.createElement("div")
    probe.id = "shell-overflow-probe"
    // A fixed width is a min-content floor for a block box, which is the
    // thing `min-width: auto` was refusing to shrink below.
    probe.style.width = "3000px"
    probe.style.height = "1px"
    inset.appendChild(probe)
    return true
  })
  expect(injected, "the shell inset is present to probe").toBe(true)

  const after = await insetGeometry(page)
  expect(
    after.right,
    `a 3000px descendant pushed the shell inset's right edge to ${after.right}px on a ` +
      `${after.viewport}px viewport (starts at x=${after.left}, measures ${after.width}px). ` +
      `The inset must shrink and let the descendant overflow inside it, not grow past the rail.`,
  ).toBeLessThanOrEqual(after.viewport)
})

for (const viewport of [VIEWPORT, { width: 390, height: 844 }]) {
  for (const available of [true, false]) {
    test(`Crews fits at ${viewport.width}px with Docker ${available ? "available" : "unavailable"}`, async ({ page }) => {
      await page.setViewportSize(viewport)
      await page.route("**/api/v1/system/runtime", (route) => route.fulfill({ json: { available } }))
      const runtime = page.waitForResponse("**/api/v1/system/runtime")
      await page.goto("/crews")
      await runtime
      await expect(page.getByTestId("crews-root-list")).toBeVisible()
      // The panel with the search is beside the list; a phone opens it as a sheet.
      if (viewport.width > 640) await expect(page.getByRole("textbox", { name: /Search crews and agents/ })).toBeVisible()
      const banner = page.getByText("Docker is not running.", { exact: true })
      if (available) {
        await expect(banner).toBeHidden()
      } else {
        await expect(banner).toBeVisible()
      }

      const scroller = page.locator("[data-slot=content-column] > .overflow-y-auto")
      await expect.poll(() => scroller.evaluate((element) => element.clientHeight)).toBeGreaterThan(viewport.height / 2)
      const routeShell = scroller.locator(".h-app-content")
      await expect(routeShell).toHaveCount(1)
      await expect.poll(() => routeShell.evaluate((element) => {
        const scroller = element.closest("[data-slot=app-content]")!
        return Math.abs(element.getBoundingClientRect().height - scroller.clientHeight)
      })).toBeLessThanOrEqual(1)
      await expect.poll(() => scroller.evaluate((element) =>
        element.scrollHeight - element.clientHeight,
      )).toBeLessThanOrEqual(1)

      const content = page.locator("[data-slot=app-content]")
      const fixedTop = await content.evaluate((element) => {
        const probe = document.createElement("div")
        probe.style.cssText = "position: fixed; top: 0; left: 0; width: 1px; height: 1px"
        element.appendChild(probe)
        try {
          return probe.getBoundingClientRect().top
        } finally {
          probe.remove()
        }
      })
      expect(fixedTop, "a fixed overlay must remain anchored to the viewport").toBe(0)
    })
  }
}
