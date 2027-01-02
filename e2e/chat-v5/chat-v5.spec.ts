import AxeBuilder from "@axe-core/playwright"
import type { Locator, Page } from "@playwright/test"

import { test, expect } from "../fixtures/auth"
import { FakeChat, fixtureScope, type FixtureScope } from "./fake-chat"

// Chat v5 browser contract (PRD crewship-chat-design-2026-12-02, kap. 12).
//
// Chat v5 uses normal production routes, so the ordinary PR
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
// The new chat page is the <main> labelled by its greeting. (`v5-new-chat` is the New chat button of the layout.)
const NEW_CHAT_PAGE = "main[aria-labelledby=v5-new-chat-greeting]"
const newChatPage = (page: Page) => page.locator(NEW_CHAT_PAGE)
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

async function afterPaint(page: Page): Promise<void> {
  await page.evaluate(() => new Promise<void>(resolve => {
    requestAnimationFrame(() => requestAnimationFrame(() => resolve()))
  }))
}

/**
 * The page has read the history and its socket has resumed. The resume
 * answer carries the run state at the server's revision of that moment; a
 * change made before it arrives is one the page hears about (it reads the
 * chat again), so a stale-view test changes the chat only after it.
 */
async function settled(page: Page, chat: FakeChat): Promise<void> {
  await expect.poll(() => chat.resumes, { timeout: 20_000 }).toBeGreaterThan(0)
  // WebSocket delivery uses the real browser event loop. Let the page apply the frame.
  await afterPaint(page)
}

async function send(page: Page, text: string): Promise<void> {
  const box = page.getByTestId("v5-composer").getByRole("textbox").first()
  await box.fill(text)
  await box.press("Enter")
}

/** Drop a file the way a browser does: dragenter, dragover and drop with a DataTransfer carrying it. */
async function dropFile(page: Page, target: string, name: string, body: string): Promise<void> {
  await page.evaluate(({ target, name, body }) => {
    const data = new DataTransfer()
    data.items.add(new File([body], name, { type: "text/plain" }))
    const el = document.querySelector(target)
    if (!el) throw new Error(`no ${target}`)
    for (const type of ["dragenter", "dragover", "drop"]) el.dispatchEvent(new DragEvent(type, { dataTransfer: data, bubbles: true, cancelable: true }))
  }, { target, name, body })
}

/** Paste a file into the composer, as a screenshot or a file copied from a file manager does. */
async function pasteFile(box: Locator, name: string, body: string): Promise<void> {
  await box.evaluate((el, { name, body }) => {
    const data = new DataTransfer()
    data.items.add(new File([body], name, { type: "text/plain" }))
    el.dispatchEvent(new ClipboardEvent("paste", { clipboardData: data, bubbles: true, cancelable: true }))
  }, { name, body })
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
    await page.clock.install()
    const chat = new FakeChat(scope).exchange("What is two plus two?", "Two plus two is four.")
    await openChat(page, chat)
    await expect(replies(page, "Two plus two is four.")).toHaveCount(1, { timeout: 20_000 })

    await page.getByRole("button", { name: "Answer again", exact: true }).dblclick()
    await expect.poll(() => chat.running).toBe(true)
    await expect(stop(page)).toBeVisible()
    await page.clock.runFor(750)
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

  test("Answer again after a live error turn: the first click names the saved turn and runs", async ({ page }) => {
    const chat = new FakeChat(scope).exchange("Earlier question", "Earlier answer")
    await openChat(page, chat)
    await settled(page, chat)
    await send(page, "Summarise the plan")
    await expect.poll(() => chat.running).toBe(true)
    const saved = chat.failRun("The model is unavailable right now.")
    await expect(thread(page).getByText("The model is unavailable right now.")).toBeVisible({ timeout: 20_000 })

    await page.getByRole("button", { name: "Answer again", exact: true }).last().click()
    await expect.poll(() => chat.running).toBe(true)
    expect(chat.answerAgainPosts).toHaveLength(1)
    expect(chat.answerAgainPosts[0].turn_id).toBe(saved)
    await expect(page.locator("[data-sonner-toast]")).toHaveCount(0)

    chat.finishRun("The plan has three steps.")
    await expect(replies(page, "The plan has three steps.")).toHaveCount(1, { timeout: 20_000 })
    expect(chat.answerAgainPosts).toHaveLength(1)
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

    // The reply itself is virtualized while the reader is away. An ordered
    // non-text event flushes buffered text in useChat. Wait for its rendered
    // value outside the virtual list before measuring the reader's position.
    const waitForContext = async (tokens: number) => {
      chat.reportContext(tokens)
      await expect(page.getByTestId("v5-context-meter-label")).toHaveText(String(tokens))
      await afterPaint(page)
    }
    await waitForContext(100)
    const scroller = thread(page).locator(":scope > div").first()
    const metrics = () => scroller.evaluate(el => ({ top: el.scrollTop, gap: el.scrollHeight - el.scrollTop - el.clientHeight }))
    // Scroll up with the wheel, the way a reader does, so the thread lets go of the bottom.
    await scroller.hover()
    await page.mouse.wheel(0, -1500)
    await expect.poll(async () => (await metrics()).gap).toBeGreaterThan(600)
    const held = (await metrics()).top
    for (let i = 0; i < 8; i++) {
      chat.streamText(`Summary paragraph ${i + 1}. ${long}\n\n`)
      await waitForContext(101 + i)
      expect(Math.abs((await metrics()).top - held)).toBeLessThanOrEqual(2)
    }
    await page.getByTestId("v5-jump-to-latest").click()
    await expect.poll(async () => (await metrics()).gap, { timeout: 10_000 }).toBeLessThan(8)
    await expect(thread(page).getByText("Summary paragraph 8.")).toBeAttached({ timeout: 20_000 })
    chat.streamText(`Closing paragraph. ${long}`)
    await expect(thread(page).getByText("Closing paragraph.")).toBeAttached({ timeout: 20_000 })
    await expect.poll(async () => (await metrics()).gap, { timeout: 10_000 }).toBeLessThan(8)
  })

  test("a long chat opens at its newest reply, every time", async ({ page }) => {
    const chat = new FakeChat(scope)
    const long = Array.from({ length: 9 }, (_, i) => `Paragraph ${i + 1}: the numbers for this week were checked again and the table below was updated.`).join("\n\n")
    for (let i = 0; i < 14; i++) chat.exchange(`Question ${i + 1}`, `Answer ${i + 1}.\n\n${long}`)
    await openChat(page, chat)
    // While it opens, the list can be empty for a moment and the browser cuts the view back. That is a matter of
    // timing, about one opening in three, so one opening shows nothing.
    for (let i = 0; i < 8; i++) {
      if (i > 0) await page.reload()
      await expect(replies(page, "Answer 14.")).toHaveCount(1, { timeout: 20_000 })
      await page.waitForTimeout(600)
      const { full, height, top } = await thread(page).getByTestId("virtuoso-scroller").evaluate(el => ({ full: el.scrollHeight, height: el.clientHeight, top: el.scrollTop }))
      // Longer than its box, or the distance to the end below says nothing.
      expect(full).toBeGreaterThan(height)
      expect(full - top - height, `opening ${i + 1}`).toBeLessThan(8)
    }
  })

  test("opens a crew file from the keyboard through the authorized Files preview", async ({ page }) => {
    const chat = new FakeChat(scope).exchange("Check the crew files", "The notes are ready")
    const crewId = "fixture-v5-file-crew"
    const file = { path: `${crewId}/${scope.agent.slug}/notes.txt`, name: "notes.txt", size: 15, is_dir: false, mod_time: "", id: "f-notes", place: "agent_home", actions: ["read"] }
    const downloads: string[] = []
    await page.route("**/api/v1/**", async route => {
      const url = new URL(route.request().url())
      if (url.pathname === `/api/v1/agents/${scope.agent.id}`) {
        await route.fulfill({ json: { ...scope.agent, crew_id: crewId } })
      } else if (url.pathname === `/api/v1/crews/${crewId}/files`) {
        // The file sits in the agent's own folder; the other places are empty.
        await route.fulfill({ json: url.searchParams.get("subdir") === scope.agent.slug ? [file] : [] })
      } else if (url.pathname === `/api/v1/crews/${crewId}/files/download`) {
        expect(route.request().method()).toBe("GET")
        expect(url.searchParams.get("workspace_id")).toBe(scope.workspaceId)
        expect(url.searchParams.get("path")).toBe(file.path)
        downloads.push(url.pathname)
        await route.fulfill({ body: "First crew note", contentType: "text/plain" })
      } else {
        await route.fallback()
      }
    })
    await openChat(page, chat)
    const panel = page.getByTestId("v5-right-panel")
    const files = panel.getByTestId("v5-tab-files")
    if (!(await files.isVisible())) await page.getByTestId("v5-rail-files").click()
    const preview = files.getByRole("treeitem", { name: /notes\.txt/ })
    // The row's own actions show on hover or focus (always on touch).
    await preview.hover()
    await expect(files.getByRole("button", { name: "Add notes.txt to chat" })).toBeVisible()
    await preview.focus()
    await preview.press("Enter")
    const reader = panel.getByRole("region", { name: "File workspace notes.txt" })
    await expect(reader).toBeVisible()
    const contents = reader.locator(".cm-content")
    await expect(contents).toHaveText("First crew note")
    await expect(contents).toHaveAttribute("contenteditable", "false")
    await expect(reader.getByRole("button", { name: "Edit", exact: true })).toHaveCount(0)
    await expect(reader.getByRole("link", { name: "Download file" })).toBeVisible()
    await expect(reader.getByRole("button", { name: "Back to chat" })).toBeFocused()
    await contents.click()
    await page.keyboard.type("must not edit")
    await expect(contents).toHaveText("First crew note")
    await reader.getByRole("button", { name: "Back to chat" }).focus()
    await page.keyboard.press("Escape")
    await expect(reader).toHaveCount(0)
    await expect(preview).toBeFocused()
    expect(downloads).toHaveLength(1)
  })

  test("V15: a message's files come back after a reload with size, type, an authorised image preview and a PDF's first page", async ({ page }) => {
    const chat = new FakeChat(scope).exchangeWithFiles("Check these", [
      { name: "screen.png", type: "image/png", size: 1_234 },
      { name: "Loan book.pdf", type: "application/pdf", size: 2_400_000 },
    ], "Both received.")
    const [imageId, pdfId] = chat.attachmentIds
    await openChat(page, chat)
    await expect(replies(page, "Both received.")).toHaveCount(1, { timeout: 20_000 })
    chat.previewReads.length = 0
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
    expect(chat.previewReads).toContain(imageId)
    // Unlike the image, the PDF loads only when its tile intersects the
    // scrollable thread. The private chat notice can push it above the clip.
    const tile = files.getByRole("listitem", { name: /Loan book\.pdf/ })
    await tile.scrollIntoViewIfNeeded()
    await expect(tile).toBeInViewport()
    await expect.poll(() => chat.previewReads).toContain(pdfId)
    const pdf = files.getByTestId("v5-attachment-pdf-thumb")
    await expect(pdf).toBeVisible({ timeout: 20_000 })
    await expect(pdf).toHaveAttribute("alt", "First page of Loan book.pdf")
    expect(await pdf.getAttribute("src")).toMatch(/^blob:/)
  })

  test("queue: a send during a run waits, starts after the run, and Stop pauses the rest", async ({ page }) => {
    await page.clock.install()
    const chat = new FakeChat(scope).exchange("Earlier question", "Earlier answer")
    await openChat(page, chat)
    await send(page, "First task")
    await expect.poll(() => chat.running).toBe(true)

    await send(page, "Second task")
    const items = page.getByTestId("v5-queue-item")
    await expect(items).toHaveCount(1)
    await expect(items.first()).toHaveAttribute("data-state", "queued")
    await expect(items.first()).toContainText("Second task")
    // Every plain send asks for the queue (docs/guides/multi-user-chat.mdx); the
    // server queues only the one that met the running turn, the fake likewise.
    expect(chat.sends.map(s => [s.content, s.queue_if_busy])).toEqual([["First task", true], ["Second task", true]])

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
    await page.clock.runFor(750)
    expect(chat.running).toBe(false)

    await page.getByRole("button", { name: "Send now" }).click()
    await expect.poll(() => chat.running).toBe(true)
    await expect(items).toHaveCount(0)
  })

  test("editing a queued message appends it to the existing draft without sending", async ({ page }) => {
    const chat = new FakeChat(scope).exchange("Earlier question", "Earlier answer")
    await openChat(page, chat)
    await send(page, "First task")
    await expect.poll(() => chat.running).toBe(true)
    await send(page, "Queued task")
    const box = page.getByTestId("v5-composer").getByRole("textbox").first()
    await box.fill("Existing draft")
    await page.getByRole("button", { name: "Edit queued message: Queued task" }).click()
    await expect(box).toHaveValue("Existing draft\n\nQueued task")
    await expect(page.getByTestId("v5-queue-item")).toHaveCount(0)
    expect(chat.sends).toHaveLength(2)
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
    await page.goto(`/chat?new=1&agent=${encodeURIComponent(scope.agent.slug)}`)
    await expect(newChatPage(page)).toBeVisible({ timeout: 20_000 })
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
      const hide = page.getByRole("button", { name: "Hide side panel" })
      // The panel's open state can be restored from a saved preference after the
      // first paint, so a single visibility check can race it. Close until it stays closed.
      await expect(show.or(hide)).toBeVisible()
      await expect(async () => {
        if (await hide.isVisible()) await hide.click()
        await expect(panel).toBeHidden({ timeout: 1_000 })
        await expect(show).toBeVisible({ timeout: 1_000 })
      }).toPass({ timeout: 15_000 })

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

  test("new chat: Send creates the chat, the agent works, the reply shows once", async ({ page }) => {
    const chat = new FakeChat(scope)
    chat.acceptStart = true
    await chat.install(page)
    await page.goto(`/chat?new=1&agent=${encodeURIComponent(scope.agent.slug)}`)
    const form = newChatPage(page)
    await expect(form).toBeVisible({ timeout: 20_000 })
    expect(chat.startPosts).toBe(0)

    await form.getByRole("textbox").first().fill("Plan my week")
    await form.getByRole("button", { name: "Send", exact: true }).click()

    await expect.poll(() => chat.running, { timeout: 20_000 }).toBe(true)
    await expect(page).toHaveURL(new RegExp(`session=${chat.chatId}`))
    await expect(thread(page)).toBeVisible({ timeout: 20_000 })
    await expect(questions(page, "Plan my week")).toHaveCount(1, { timeout: 20_000 })
    chat.finishRun("Here is your week.")
    await expect(replies(page, "Here is your week.")).toHaveCount(1, { timeout: 20_000 })
    await expect(stop(page)).toHaveCount(0)
    expect(chat.startPosts).toBe(1)
    expect(chat.starts[0]).toMatchObject({ send: true, content: "Plan my week" })
  })

  test("new chat: a dropped file is stored first, then the message names it", async ({ page }) => {
    const chat = new FakeChat(scope)
    chat.acceptStart = true
    await chat.install(page)
    await page.goto(`/chat?new=1&agent=${encodeURIComponent(scope.agent.slug)}`)
    const form = newChatPage(page)
    await expect(form).toBeVisible({ timeout: 20_000 })

    await dropFile(page, NEW_CHAT_PAGE, "loans.csv", "id,amount\n1,10\n")
    await expect(form.getByText("loans.csv")).toBeVisible()
    expect(chat.startPosts).toBe(0)
    await form.getByRole("textbox").first().fill("Summarise this file")
    await form.getByRole("button", { name: "Send", exact: true }).click()

    await expect.poll(() => chat.running, { timeout: 20_000 }).toBe(true)
    expect(chat.starts.map(body => body.send)).toEqual([false, true])
    expect(chat.starts[0].filename).toBe("loans.csv")
    expect(String(chat.starts[1].content)).toContain("loans.csv")
  })

  test("attachments in a chat: a drop on the column and a paste in the composer each upload once and are named in the message", async ({ page }) => {
    const chat = new FakeChat(scope).exchange("Earlier question", "Earlier answer")
    await openChat(page, chat)

    // The thread can already be visible while write access is being checked.
    // The tools install the column drop listener after mounting in the footer.
    const composer = page.getByTestId("v5-composer")
    await expect(composer.getByTestId("v5-composer-tools")).toBeVisible()
    await afterPaint(page)
    await dropFile(page, "#chat-conversation-column", "dropped.txt", "from a drop\n")
    await expect.poll(() => chat.uploads).toEqual(["dropped.txt"])
    await pasteFile(composer.getByRole("textbox").first(), "pasted.txt", "from a paste\n")
    await expect.poll(() => chat.uploads).toEqual(["dropped.txt", "pasted.txt"])
    await expect(composer.getByText("dropped.txt")).toBeVisible()
    await expect(composer.getByText("pasted.txt")).toBeVisible()

    await send(page, "Read both files")
    await expect.poll(() => chat.sends.length).toBe(1)
    const content = String(chat.sends[0].content)
    expect(content).toContain("dropped.txt")
    expect(content).toContain("pasted.txt")
    expect(chat.uploads).toHaveLength(2)
  })

  test("Stop: the run ends once, the streamed part stays with a Stopped label, nothing restarts", async ({ page }) => {
    await page.clock.install()
    const chat = new FakeChat(scope).exchange("Earlier question", "Earlier answer")
    await openChat(page, chat)
    await send(page, "Write the long report")
    await expect.poll(() => chat.running).toBe(true)
    chat.streamText("The report begins with")
    await expect(thread(page).getByText("The report begins with")).toBeVisible({ timeout: 20_000 })

    await stop(page).click()
    await expect.poll(() => chat.cancels.length).toBe(1)
    await expect(stop(page)).toHaveCount(0, { timeout: 20_000 })
    await expect(page.getByTestId("v5-stopped")).toBeVisible({ timeout: 20_000 })
    await expect(thread(page).getByText("The report begins with")).toBeVisible()
    await page.clock.runFor(750)
    expect(chat.running).toBe(false)
    expect(chat.cancels).toHaveLength(1)
  })

  test("A, then B, then A during a run: A is the same thread with one copy of each message, also after a reload", async ({ page }) => {
    const a = new FakeChat(scope).exchange("Question in A", "Answer in A")
    const b = new FakeChat(scope).exchange("Question in B", "Answer in B")
    a.title = "Fixture chat A"
    b.title = "Fixture chat B"
    await a.install(page, b)
    await page.goto(a.url)
    await expect(thread(page)).toBeVisible({ timeout: 20_000 })
    await send(page, "Work in A")
    await expect.poll(() => a.running).toBe(true)

    await page.getByText("Fixture chat B", { exact: true }).first().click()
    await expect(questions(page, "Question in B")).toHaveCount(1, { timeout: 20_000 })
    await expect(questions(page, "Question in A")).toHaveCount(0)
    a.streamText("Partial from A. ")
    a.finishRun("A finished while B was open.")

    await page.getByText("Fixture chat A", { exact: true }).first().click()
    await expect(replies(page, "A finished while B was open.")).toHaveCount(1, { timeout: 20_000 })
    await expect(questions(page, "Work in A")).toHaveCount(1)
    await expect(questions(page, "Question in B")).toHaveCount(0)
    await expect(stop(page)).toHaveCount(0)

    await page.reload()
    await expect(replies(page, "A finished while B was open.")).toHaveCount(1, { timeout: 20_000 })
    await expect(questions(page, "Work in A")).toHaveCount(1)
    expect(a.sends).toHaveLength(1)
    expect(b.sends).toHaveLength(0)
  })

  test("side panel by keyboard: Alt+0 toggles, Alt+2 opens Work, the handle resizes with the arrows, Escape closes", async ({ page }) => {
    await page.setViewportSize({ width: 1440, height: 900 })
    const chat = new FakeChat(scope).exchange("Earlier question", "Earlier answer")
    await openChat(page, chat)
    const panel = page.getByTestId("v5-right-panel")
    await expect(replies(page, "Earlier answer")).toHaveCount(1, { timeout: 20_000 })
    await expect(panel).toHaveAttribute("data-layout", "desktop", { timeout: 20_000 })
    // Set up the closed Artifacts panel through its controls after the trusted chat mounts.
    const artifacts = page.getByTestId("v5-rail-artifacts")
    if (await artifacts.getAttribute("aria-current") !== "page") await artifacts.click()
    await panel.getByRole("button", { name: "Close side panel" }).click()
    await expect(panel).toBeHidden()

    await artifacts.press("Alt+0")
    await expect(panel).toBeVisible()
    await page.keyboard.press("Alt+0")
    await expect(panel).toBeHidden()
    await page.keyboard.press("Alt+0")
    await expect(panel).toBeVisible()
    await page.keyboard.press("Alt+2")
    // Desktop names the tabs in the rail; the header only says which one is open.
    await expect(page.getByTestId("v5-rail-work")).toHaveAttribute("aria-current", "page")

    const handle = page.getByRole("separator", { name: "Resize side panel" })
    const width = async () => Number(await handle.getAttribute("aria-valuenow"))
    // Start from the narrowest width (Home), whatever width this account has stored, so there is room to widen.
    await handle.focus()
    await page.keyboard.press("Home")
    await expect.poll(width).toBe(300)
    const before = await width()
    await page.keyboard.press("ArrowLeft")
    await expect.poll(width).toBeGreaterThan(before)
    await page.keyboard.press("ArrowRight")
    await expect.poll(width).toBe(before)

    await panel.getByRole("button", { name: "Close side panel" }).focus()
    await page.keyboard.press("Escape")
    await expect(panel).toBeHidden()
  })

  test("phone 390: the thread, the composer and the new chat page fit without horizontal scroll", async ({ page }) => {
    await page.setViewportSize({ width: 390, height: 844 })
    const chat = new FakeChat(scope).exchange("Earlier question", "Earlier answer")
    await openChat(page, chat)
    await expect(page.getByTestId("v5-composer").getByRole("textbox").first()).toBeVisible()
    const overflow = () => page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)
    expect(await overflow()).toBeLessThanOrEqual(0)

    await page.goto(`/chat?new=1&agent=${encodeURIComponent(scope.agent.slug)}`)
    await expect(newChatPage(page)).toBeVisible({ timeout: 20_000 })
    expect(await overflow()).toBeLessThanOrEqual(0)
    const box = await newChatPage(page).getByRole("button", { name: "Send", exact: true }).boundingBox()
    expect(box?.height ?? 0).toBeGreaterThanOrEqual(40)
  })

  for (const [label, open] of [["thread with the side panel", true], ["new chat page", false]] as const) {
    test(`accessibility (axe, WCAG 2 A and AA): ${label} has no serious or critical violation`, async ({ page }) => {
      await page.setViewportSize({ width: 1440, height: 900 })
      const chat = new FakeChat(scope).exchange("Earlier question", "Earlier answer")
      await chat.install(page)
      if (open) {
        await page.goto(chat.url)
        await expect(thread(page)).toBeVisible({ timeout: 20_000 })
        await expect(replies(page, "Earlier answer")).toHaveCount(1, { timeout: 20_000 })
        if (!(await page.getByTestId("v5-right-panel").isVisible())) await page.keyboard.press("Alt+0")
        await expect(page.getByTestId("v5-right-panel")).toBeVisible()
      } else {
        await page.goto(`/chat?new=1&agent=${encodeURIComponent(scope.agent.slug)}`)
        await expect(newChatPage(page)).toBeVisible({ timeout: 20_000 })
      }
      // Contrast is a property of the settled page: let finite animations end (looping pulses never do).
      await page.evaluate(() => Promise.all(document.getAnimations().filter(a => a.effect?.getComputedTiming().iterations !== Infinity).map(a => a.finished.catch(() => undefined))))
      const results = await new AxeBuilder({ page }).withTags(["wcag2a", "wcag2aa"]).analyze()
      const serious = results.violations.filter(v => v.impact === "critical" || v.impact === "serious")
      expect(serious.map(v => `${v.id}: ${v.nodes.map(n => `${n.target.join(" ")} <${n.html.slice(0, 120)}>`).join(" | ")}`)).toEqual([])
    })
  }

  test("focus is visible: the session search, the thread scroller and the panel handle draw a ring", async ({ page }) => {
    await page.setViewportSize({ width: 1440, height: 900 })
    const chat = new FakeChat(scope).exchange("Earlier question", "Earlier answer")
    await openChat(page, chat)
    // A ring is a box-shadow in --ring; none of the three has one at rest.
    const shadow = (el: Locator) => el.evaluate((node) => getComputedStyle(node).boxShadow)

    const search = page.getByRole("navigation", { name: "Conversations" }).getByRole("textbox").first()
    const field = search.locator("xpath=..")
    expect(await shadow(field)).toBe("none")
    await search.focus()
    await expect.poll(() => shadow(field)).not.toBe("none")

    const panel = page.getByTestId("v5-right-panel")
    if (!(await panel.isVisible())) await page.getByRole("button", { name: "Show side panel" }).click()
    const handle = page.getByRole("separator", { name: "Resize side panel" })
    // Keyboard modality first, so :focus-visible applies as it does for a Tab.
    await page.keyboard.press("Shift")
    await handle.focus()
    await expect.poll(() => shadow(handle)).not.toBe("none")

    const scroller = thread(page).locator("> div").first()
    await scroller.evaluate((node) => { (node as HTMLElement).tabIndex = 0 })
    await page.keyboard.press("Shift")
    await scroller.focus()
    await expect.poll(() => shadow(scroller)).not.toBe("none")
  })

  test("an open chat's top bar names its path (Agents › agent), not a count line", async ({ page }) => {
    await page.setViewportSize({ width: 1440, height: 900 })
    const chat = new FakeChat(scope).exchange("Earlier question", "Earlier answer")
    await openChat(page, chat)
    // Harbor 4: the sub-bar is drawn in the app's top bar, outside the chat
    // layout, as a path after the area; every crumb is a way back to its
    // panel level. The thread's own header names the session, so the path
    // stops at the agent, and the agents/sessions count line gives way to it.
    await expect(page.locator("[data-slot=sub-bar-crumb]")).toHaveText(["Agents", scope.agent.name], { timeout: 20_000 })
    await expect(page.getByText(/^\d+ agents? · \d+ sessions?$/)).toHaveCount(0)
    await expect(page.getByText(/\d+ conversations? ·/)).toHaveCount(0)
  })

  test("phone 390: /chat opens on the list, not on the last session", async ({ page }) => {
    await page.setViewportSize({ width: 390, height: 844 })
    const chat = new FakeChat(scope).exchange("Earlier question", "Earlier answer")
    await chat.install(page)
    const [sessions] = await Promise.all([
      page.waitForResponse(response =>
        response.request().method() === "GET" && new URL(response.url()).pathname === `/api/v1/agents/${scope.agent.id}/chats`,
      ),
      page.goto("/chat"),
    ])
    await expect(page.getByTestId("chat-v5-layout")).toHaveAttribute("data-step", "list", { timeout: 20_000 })
    await expect(page.getByTestId("v5-step-list")).toBeVisible()
    // The test chat must actually have arrived before checking for an unwanted redirect.
    expect(await sessions.json()).toContainEqual(expect.objectContaining({ id: chat.chatId }))
    await afterPaint(page)
    await expect(page.getByTestId("chat-v5-layout")).toHaveAttribute("data-step", "list")
    await expect(page).not.toHaveURL(/session=/)
  })

  test("old deep links and preview-off preferences still open Chat v5", async ({ page }) => {
    const chat = new FakeChat(scope).exchange("Earlier question", "Earlier answer")
    await chat.install(page)
    await page.addInitScript(() => localStorage.setItem("crewship.chatV5", "0"))
    await page.goto(`${chat.url}&chat_v5=0`)
    await expect(page.getByText("Earlier answer")).toBeVisible({ timeout: 20_000 })
    await expect(page.getByTestId("chat-v5-layout")).toBeVisible()
    await expect(page.getByTestId("v5-composer")).toBeVisible()
  })
})

function escape(value: string): string {
  return value.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")
}
