import type { Page } from "@playwright/test"

import { test, expect } from "../fixtures/auth"
import { FakeChat, fixtureScope, type FixtureScope } from "./fake-chat"

// Chat v5 browser contract (PRD crewship-chat-design-2026-12-02, kap. 12).
//
// The flag is turned on per browser with `?chat_v5=1`, so the ordinary PR
// build is enough. Each test talks to one fixture chat that FakeChat answers
// (REST through page.route, its frames on the real /ws socket through
// routeWebSocket); the session, the workspace and the agent come from the
// offline seed. No model runs and no credential is needed; nothing is written
// to the server.
//
// Editing (PRD V9): only the person's last message has the pencil; the edit
// goes through edit-last with expected_revision and an Idempotency-Key, and a
// 409 shows the server's reason and reads the chat again.

const thread = (page: Page) => page.getByTestId("v5-thread")
const replies = (page: Page, text: string) => thread(page).locator('[data-role="assistant"]').filter({ hasText: text })
const questions = (page: Page, text: string) => thread(page).locator('[data-role="user"]').filter({ hasText: text })
const stop = (page: Page) => page.getByRole("button", { name: "Stop", exact: true })
// The 409's reason as the product words it (lib/chat-v5-api REASON_TEXT), shown as an error toast.
const staleNotice = (page: Page) => page.locator("[data-sonner-toast]").filter({ hasText: "This conversation changed in the meantime. The latest version is shown." })
const working = (page: Page) => page.getByTestId("v5-working").or(page.getByTestId("v5-thread-header").getByText("Working", { exact: true })).first()

async function openChat(page: Page, chat: FakeChat): Promise<void> {
  await chat.install(page)
  await page.goto(chat.url)
  await expect(page.getByTestId("chat-v5-layout")).toBeVisible({ timeout: 20_000 })
  await expect(thread(page)).toBeVisible({ timeout: 20_000 })
}

/**
 * The page has read the history and its socket has resumed. The resume
 * answer carries the run state at the server's revision of that moment; a
 * change made before it arrives is one the page hears about (it reads the
 * chat again), so a stale-view test changes the chat only after it.
 */
async function settled(page: Page, chat: FakeChat): Promise<void> {
  await expect.poll(() => chat.resumes, { timeout: 20_000 }).toBeGreaterThan(0)
  // Let the run_state frame the resume answered with reach the page.
  await page.waitForTimeout(500)
}

async function send(page: Page, text: string): Promise<void> {
  const box = page.getByTestId("v5-composer").getByRole("textbox").first()
  await box.fill(text)
  await box.press("Enter")
}

let scope: FixtureScope

test.describe("Chat v5 browser contract", () => {
  test.beforeEach(async ({ page }) => {
    scope ??= await fixtureScope(page)
  })

  test("send, leave during the run, come back: one saved reply", async ({ page }) => {
    const chat = new FakeChat(scope).exchange("Earlier question", "Earlier answer")
    await openChat(page, chat)
    await send(page, "Summarise the plan")
    await expect.poll(() => chat.running).toBe(true)
    await expect(stop(page)).toBeVisible()

    await page.goto("/")
    chat.finishRun("The plan has three steps.")
    await page.goto(chat.url)

    await expect(replies(page, "The plan has three steps.")).toHaveCount(1, { timeout: 20_000 })
    await expect(questions(page, "Summarise the plan")).toHaveCount(1)
    await expect(stop(page)).toHaveCount(0)
    expect(chat.sends).toHaveLength(1)
  })

  test("reload during the run: Stop and Working come back, then the reply", async ({ page }) => {
    const chat = new FakeChat(scope).exchange("Earlier question", "Earlier answer")
    await openChat(page, chat)
    await send(page, "Run the long task")
    await expect.poll(() => chat.running).toBe(true)

    await page.reload()
    await expect(thread(page)).toBeVisible({ timeout: 20_000 })
    await expect(stop(page)).toBeVisible({ timeout: 20_000 })
    await expect(working(page)).toBeVisible()

    chat.finishRun("The long task is done.")
    await expect(replies(page, "The long task is done.")).toHaveCount(1, { timeout: 20_000 })
    await expect(stop(page)).toHaveCount(0)
    expect(chat.sends).toHaveLength(1)
  })

  test("a run that ends between the history read and the socket shows its reply once", async ({ page }) => {
    const chat = new FakeChat(scope).exchange("Earlier question", "Earlier answer")
    chat.beginRun("Check the numbers")
    // History still says running; the resume answer says completed at a newer revision.
    chat.finishBeforeResume = "The numbers add up."
    await openChat(page, chat)

    await expect(replies(page, "The numbers add up.")).toHaveCount(1, { timeout: 20_000 })
    await expect(questions(page, "Check the numbers")).toHaveCount(1)
    await expect(stop(page)).toHaveCount(0)
  })

  test("Answer again: a double click starts one rerun, then ‹ 2 / 2 › switches versions", async ({ page }) => {
    const chat = new FakeChat(scope).exchange("What is two plus two?", "Two plus two is four.")
    await openChat(page, chat)
    await expect(replies(page, "Two plus two is four.")).toHaveCount(1, { timeout: 20_000 })

    await page.getByRole("button", { name: "Answer again", exact: true }).dblclick()
    await expect.poll(() => chat.running).toBe(true)
    // A second request would arrive within the same tick as the first.
    await page.waitForTimeout(750)
    expect(chat.answerAgainPosts).toHaveLength(1)

    chat.finishRun("Four, said another way.")
    await expect(replies(page, "Four, said another way.")).toHaveCount(1, { timeout: 20_000 })
    const versions = page.getByRole("group", { name: "Answer versions" })
    await expect(versions).toContainText("2 / 2", { timeout: 20_000 })

    await versions.getByRole("button", { name: "Previous version" }).click()
    await expect(versions).toContainText("1 / 2")
    await expect(thread(page).getByText("Two plus two is four.")).toBeVisible()
    await versions.getByRole("button", { name: "Next version" }).click()
    await expect(versions).toContainText("2 / 2")
    await expect(thread(page).getByText("Four, said another way.")).toBeVisible()
    expect(chat.answerAgainPosts).toHaveLength(1)
  })

  test("Answer again on a stale view: 409 conversation_changed, no run, the latest chat is read again", async ({ page }) => {
    const chat = new FakeChat(scope).exchange("What is two plus two?", "Two plus two is four.")
    await openChat(page, chat)
    await expect(replies(page, "Two plus two is four.")).toHaveCount(1, { timeout: 20_000 })

    await settled(page, chat)
    chat.changeElsewhere()
    const reread = page.waitForRequest(request => request.method() === "GET" && new URL(request.url()).pathname === `/api/v1/chats/${chat.chatId}/messages`)
    await page.getByRole("button", { name: "Answer again", exact: true }).click()

    await expect(staleNotice(page)).toBeVisible()
    await reread
    expect(chat.answerAgainPosts).toHaveLength(1)
    expect(chat.answerAgainPosts[0].expected_revision).toBe(chat.revisionNow - 1)
    expect(chat.running).toBe(false)
    await expect(replies(page, "Two plus two is four.")).toHaveCount(1)
  })

  test("Edit the last message: only the last one has the pencil, the edit replaces it and its answer", async ({ page }) => {
    const chat = new FakeChat(scope).exchange("What is two plus two?", "Two plus two is four.").exchange("And three plus three?", "Six.")
    await openChat(page, chat)
    await expect(replies(page, "Six.")).toHaveCount(1, { timeout: 20_000 })

    await expect(questions(page, "What is two plus two?").getByRole("button", { name: "Edit message" })).toHaveCount(0)
    const last = questions(page, "And three plus three?")
    await last.hover()
    const revision = chat.revisionNow
    const posted = page.waitForRequest(request => request.method() === "POST" && new URL(request.url()).pathname.endsWith(`/chats/${chat.chatId}/edit-last`))
    await last.getByRole("button", { name: "Edit message" }).click()
    const box = page.getByRole("textbox", { name: "Edited message" })
    await expect(box).toHaveValue("And three plus three?")
    await box.fill("And four plus four?")
    await page.getByRole("button", { name: "Save", exact: true }).click()

    const request = await posted
    expect(request.headers()["idempotency-key"]).toBeTruthy()
    expect(chat.editLastPosts).toHaveLength(1)
    expect(chat.editLastPosts[0]).toMatchObject({ content: "And four plus four?", expected_revision: revision })
    await expect.poll(() => chat.running).toBe(true)
    chat.finishRun("Eight.")
    await expect(replies(page, "Eight.")).toHaveCount(1, { timeout: 20_000 })
    await expect(questions(page, "And four plus four?")).toHaveCount(1)
    await expect(questions(page, "And three plus three?")).toHaveCount(0)
    await expect(replies(page, "Six.")).toHaveCount(0)
    await expect(replies(page, "Two plus two is four.")).toHaveCount(1)
  })

  test("Edit on a stale view: 409, the server's reason, the message stays and the chat is read again", async ({ page }) => {
    const chat = new FakeChat(scope).exchange("What is two plus two?", "Two plus two is four.")
    await openChat(page, chat)
    await expect(replies(page, "Two plus two is four.")).toHaveCount(1, { timeout: 20_000 })

    await settled(page, chat)
    chat.changeElsewhere()
    const reread = page.waitForRequest(request => request.method() === "GET" && new URL(request.url()).pathname === `/api/v1/chats/${chat.chatId}/messages`)
    const question = questions(page, "What is two plus two?")
    await question.hover()
    await question.getByRole("button", { name: "Edit message" }).click()
    await page.getByRole("textbox", { name: "Edited message" }).fill("What is three plus three?")
    await page.getByRole("button", { name: "Save", exact: true }).click()

    await expect(staleNotice(page)).toBeVisible()
    await reread
    expect(chat.editLastPosts).toHaveLength(1)
    expect(chat.running).toBe(false)
    await expect(questions(page, "What is two plus two?")).toHaveCount(1)
    await expect(replies(page, "Two plus two is four.")).toHaveCount(1)
  })

  test("V12: reading further up while a reply streams keeps the place; at the bottom it follows", async ({ page }) => {
    const chat = new FakeChat(scope)
    const long = Array.from({ length: 12 }, (_, i) => `Line ${i + 1} of a long answer.`).join("\n\n")
    for (let i = 0; i < 20; i++) chat.exchange(`Question ${i + 1}`, `Answer ${i + 1}.\n\n${long}`)
    await openChat(page, chat)
    await expect(replies(page, "Answer 20.")).toHaveCount(1, { timeout: 20_000 })
    await send(page, "Write a long summary")
    await expect.poll(() => chat.running).toBe(true)

    const scroller = thread(page).locator(":scope > div").first()
    const metrics = () => scroller.evaluate(el => ({ top: el.scrollTop, gap: el.scrollHeight - el.scrollTop - el.clientHeight }))
    // Scroll up with the wheel, the way a reader does, so the thread lets go of the bottom.
    await scroller.hover()
    await page.mouse.wheel(0, -1500)
    await expect.poll(async () => (await metrics()).gap).toBeGreaterThan(600)
    const held = (await metrics()).top
    for (let i = 0; i < 8; i++) {
      chat.streamText(`Summary paragraph ${i + 1}. ${long}\n\n`)
      await page.waitForTimeout(120)
    }
    await expect(thread(page).getByText("Summary paragraph 8.")).toBeAttached({ timeout: 20_000 })
    await page.waitForTimeout(300)
    expect(Math.abs((await metrics()).top - held)).toBeLessThanOrEqual(2)

    await page.getByTestId("v5-jump-to-latest").click()
    await expect.poll(async () => (await metrics()).gap, { timeout: 10_000 }).toBeLessThan(8)
    chat.streamText(`Closing paragraph. ${long}`)
    await expect(thread(page).getByText("Closing paragraph.")).toBeAttached({ timeout: 20_000 })
    await expect.poll(async () => (await metrics()).gap, { timeout: 10_000 }).toBeLessThan(8)
  })

  test("V15: a message's files come back after a reload with size, type and an authorised image preview", async ({ page }) => {
    const chat = new FakeChat(scope).exchangeWithFiles("Check these", [
      { name: "screen.png", type: "image/png", size: 1_234 },
      { name: "Loan book.pdf", type: "application/pdf", size: 2_400_000 },
    ], "Both received.")
    await openChat(page, chat)
    await expect(replies(page, "Both received.")).toHaveCount(1, { timeout: 20_000 })
    await page.reload()
    await expect(replies(page, "Both received.")).toHaveCount(1, { timeout: 20_000 })

    const files = questions(page, "Check these").getByRole("list", { name: "Attached files" })
    await expect(files.getByText("Loan book.pdf")).toBeVisible()
    await expect(files.getByText("PDF · 2.4 MB")).toBeVisible()
    const preview = files.getByTestId("v5-attachment-preview")
    await expect(preview).toBeVisible({ timeout: 20_000 })
    await expect(preview).toHaveAttribute("alt", "screen.png")
    // Read through the session-carrying fetch into an object URL, never the raw API path in <img>.
    expect(await preview.getAttribute("src")).toMatch(/^blob:/)
    await expect(thread(page).locator('img[src^="/api/"]')).toHaveCount(0)
    expect(chat.previewReads).toContain("att_1")
    expect(chat.previewReads).not.toContain("att_2")
  })

  test("queue: a send during a run waits, starts after the run, and Stop pauses the rest", async ({ page }) => {
    const chat = new FakeChat(scope).exchange("Earlier question", "Earlier answer")
    await openChat(page, chat)
    await send(page, "First task")
    await expect.poll(() => chat.running).toBe(true)

    await send(page, "Second task")
    const items = page.getByTestId("v5-queue-item")
    await expect(items).toHaveCount(1)
    await expect(items.first()).toHaveAttribute("data-state", "queued")
    await expect(items.first()).toContainText("Second task")
    expect(chat.sends.filter(s => s.queue_if_busy === true)).toHaveLength(1)

    // The run ends: the queued message starts by itself and leaves the queue.
    chat.finishRun("First task done.")
    await expect(items).toHaveCount(0)
    await expect.poll(() => chat.running).toBe(true)
    await expect(stop(page)).toBeVisible()

    await send(page, "Third task")
    await expect(items).toHaveCount(1)
    await stop(page).click()
    await expect.poll(() => chat.cancels.length).toBe(1)
    await expect(items.first()).toHaveAttribute("data-state", "paused")
    await expect(page.getByRole("button", { name: "Send now" })).toBeVisible()
    // Nothing starts after a Stop.
    await page.waitForTimeout(750)
    expect(chat.running).toBe(false)

    await page.getByRole("button", { name: "Send now" }).click()
    await expect.poll(() => chat.running).toBe(true)
    await expect(items).toHaveCount(0)
  })

  test("credential wait (B9): the kept message runs once after the credential is added", async ({ page }) => {
    const chat = new FakeChat(scope).exchange("Earlier question", "Earlier answer")
    chat.credentialMissing = true
    await openChat(page, chat)
    await send(page, "Prepare the weekly report")

    await expect(page.getByText("Your message is kept and will be answered after that.").first()).toBeVisible({ timeout: 20_000 })
    expect(chat.running).toBe(false)

    chat.credentialAdded()
    await expect.poll(() => chat.running).toBe(true)
    chat.finishRun("The weekly report is ready.")

    await expect(replies(page, "The weekly report is ready.")).toHaveCount(1, { timeout: 20_000 })
    await expect(questions(page, "Prepare the weekly report")).toHaveCount(1)
    expect(chat.sends).toHaveLength(1)
    expect(chat.sends[0].defer_on_missing_credential).toBe(true)
  })

  test("new chat from a URL preselects the agent and creates nothing before Send", async ({ page }) => {
    const chat = new FakeChat(scope)
    await chat.install(page)
    await page.goto(`/chat?new=1&agent=${encodeURIComponent(scope.agent.slug)}&chat_v5=1`)
    await expect(page.getByTestId("v5-new-chat")).toBeVisible({ timeout: 20_000 })
    await expect(page.getByTestId("agent-chip")).toHaveAttribute("aria-label", new RegExp(`^Agent: ${escape(scope.agent.name)}`))
    expect(chat.startPosts).toBe(0)
  })

  for (const [label, viewport, layout] of [["desktop 1440", { width: 1440, height: 900 }, "desktop"], ["phone 390", { width: 390, height: 844 }, "phone"]] as const) {
    test(`side panel opens and closes at ${label}`, async ({ page }) => {
      await page.setViewportSize(viewport)
      const chat = new FakeChat(scope).exchange("Earlier question", "Earlier answer")
      await openChat(page, chat)
      const panel = page.getByTestId("v5-right-panel")

      const show = page.getByRole("button", { name: "Show side panel" })
      if (await panel.isVisible()) await page.getByRole("button", { name: "Hide side panel" }).click()
      await expect(panel).toBeHidden()

      await show.click()
      await expect(panel).toBeVisible()
      await expect(panel).toHaveAttribute("data-layout", layout)
      await panel.getByRole("button", { name: "Close side panel" }).click()
      await expect(panel).toBeHidden()

      await show.click()
      await expect(panel).toBeVisible()
      // No horizontal page scroll at either width.
      const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)
      expect(overflow).toBeLessThanOrEqual(0)
    })
  }

  test("flag off: the classic chat renders", async ({ page }) => {
    const chat = new FakeChat(scope).exchange("Earlier question", "Earlier answer")
    await chat.install(page)
    await page.goto(chat.url.replace("chat_v5=1", "chat_v5=0"))
    await expect(page.getByText("Earlier answer")).toBeVisible({ timeout: 20_000 })
    await expect(page.getByTestId("chat-v5-layout")).toHaveCount(0)
    await expect(page.getByTestId("v5-composer")).toHaveCount(0)
  })
})

function escape(value: string): string {
  return value.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")
}
