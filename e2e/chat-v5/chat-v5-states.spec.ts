import { randomUUID } from "node:crypto"
import type { Page } from "@playwright/test"

import { test, expect } from "../fixtures/auth"
import { FakeChat, fixtureScope, type FixtureScope } from "./fake-chat"

// Chat v5 states and cards the live check cannot trigger on demand (PRD ch. 7,
// K3, P13, N4): a conversation that is not available, a lost connection, a
// model retry, a whole-run approval, a restricted chat and a private channel.
// Same footing as chat-v5.spec.ts: the fixture chat is answered in the
// browser (fake-chat.ts), nothing is written to the server.

const thread = (page: Page) => page.getByTestId("v5-thread")
const replies = (page: Page, text: string) => thread(page).locator('[data-role="assistant"]').filter({ hasText: text })
const questions = (page: Page, text: string) => thread(page).locator('[data-role="user"]').filter({ hasText: text })
const composerBox = (page: Page) => page.getByTestId("v5-composer").getByRole("textbox").first()

async function openChat(page: Page, chat: FakeChat): Promise<void> {
  await page.setViewportSize({ width: 1440, height: 900 })
  await chat.install(page)
  await page.goto(chat.url)
  await expect(page.getByTestId("chat-v5-layout")).toBeVisible({ timeout: 20_000 })
  await expect(thread(page)).toBeVisible({ timeout: 20_000 })
}

let scope: FixtureScope

test.describe("Chat v5 browser contract · states and cards", () => {
  test.beforeEach(async ({ page }) => {
    scope ??= await fixtureScope(page)
  })

  test("a session that does not exist says it isn't available, names nobody, and Back to chats leaves it", async ({ page }) => {
    const missing = `e2e-missing-${randomUUID()}`
    const read = page.waitForResponse(response => new URL(response.url()).pathname === `/api/v1/chats/${missing}/messages`)
    await page.goto(`/chat/${encodeURIComponent(scope.agent.slug)}?session=${encodeURIComponent(missing)}&chat_v5=1`)
    expect((await read).status()).toBe(404)
    const notice = page.locator("[data-slot=conversation-unavailable]")
    await expect(notice).toBeVisible({ timeout: 20_000 })
    await expect(notice).toContainText("This conversation isn’t available.")
    await expect(notice).toContainText("It may have been deleted, or you don’t have access.")
    // Never an empty chat that looks new, and no composer to type into a chat that is not there.
    await expect(page.getByTestId("v5-composer")).toHaveCount(0)
    await expect(notice.getByRole("button", { name: "New chat" })).toBeVisible()
    await notice.getByRole("button", { name: "Back to chats" }).click()
    await expect(notice).toHaveCount(0)
    await expect.poll(() => new URL(page.url()).searchParams.get("session")).not.toBe(missing)
  })

  test("connection lost: one bar says it once with Retry now, and it goes away when the socket is back", async ({ page }) => {
    const chat = new FakeChat(scope).exchange("Earlier question", "Earlier answer")
    await openChat(page, chat)
    await expect(replies(page, "Earlier answer")).toHaveCount(1, { timeout: 20_000 })
    await expect.poll(() => chat.resumes, { timeout: 20_000 }).toBeGreaterThan(0)

    chat.dropConnection()
    // One cause, one manifestation: the thread's bar or the app's banner, never both, and no toast.
    const outage = page.getByRole("status").filter({ hasText: /Reconnecting/ })
    await expect(outage).toHaveCount(1, { timeout: 20_000 })
    await expect(page.locator("[data-sonner-toast]")).toHaveCount(0)
    // The thread stays as it was.
    await expect(replies(page, "Earlier answer")).toHaveCount(1)

    chat.reconnect()
    // The thread's bar offers Retry now (PRD ch. 7); without it the next attempt of the backoff reconnects.
    const retry = outage.getByRole("button", { name: "Retry now" })
    if (await retry.count()) await retry.click()
    await expect(outage).toHaveCount(0, { timeout: 45_000 })
  })

  test("model retry (B3): the runtime's retry is one line in the thread, and it goes when the reply comes", async ({ page }) => {
    const chat = new FakeChat(scope).exchange("Earlier question", "Earlier answer")
    await openChat(page, chat)
    await composerBox(page).fill("Check the certificates")
    await composerBox(page).press("Enter")
    await expect.poll(() => chat.running).toBe(true)

    chat.modelRetry({ runtime: "claude_code", attempt: 2, max_attempts: 5, reason: "overloaded", status: 503, delay_ms: 4000 })
    const line = page.getByText(/Claude Code can.t reach the model API \(503 · overloaded\)\. Retrying/)
    await expect(line).toHaveCount(1, { timeout: 20_000 })
    await expect(line).toContainText("attempt 2 of 5")
    await expect(page.locator("[data-sonner-toast]")).toHaveCount(0)

    chat.finishRun("All certificates are valid.")
    await expect(replies(page, "All certificates are valid.")).toHaveCount(1, { timeout: 20_000 })
    await expect(line).toHaveCount(0)
  })

  test("whole-run approval (K3): a readable card with audience and preview; Allow once answers it once and the run starts", async ({ page }) => {
    const chat = new FakeChat(scope).awaitApproval("Post the weekly summary to the lending channel.", {
      summary: "post to #lending", audience: "Workspace channel · 12 people", preview: "Weekly lending summary: 4 new loans, 1 late payment.",
    })
    await openChat(page, chat)
    await expect(questions(page, "Post the weekly summary")).toHaveCount(1, { timeout: 20_000 })

    const card = page.getByTestId("v5-approval-card")
    await expect(card).toHaveCount(1, { timeout: 20_000 })
    await expect(card).toContainText(`Allow ${scope.agent.name} to post to #lending?`)
    // Who it reaches and the rule as a person reads it, then the action's preview.
    await expect(card).toContainText("Workspace channel · 12 people · rule “Runs in this crew need approval”")
    await expect(card.getByLabel("What will run")).toHaveText("Weekly lending summary: 4 new loans, 1 late payment.")
    await expect(card.getByRole("button", { name: "Deny" })).toBeVisible()
    // No internal identifiers (ch. 7): the rule's technical title is never shown.
    await expect(thread(page)).not.toContainText("RequireWhen")
    await expect(thread(page)).not.toContainText("crew-whole-run-approval")

    await card.getByRole("button", { name: "Allow once" }).dblclick()
    await expect.poll(() => chat.approvalAnswers.length).toBe(1)
    expect(chat.approvalAnswers[0]).toMatchObject({ action: "approve", expected_version: "v1" })
    await expect.poll(() => chat.running).toBe(true)
    await expect(page.getByRole("button", { name: "Allow once" })).toHaveCount(0, { timeout: 20_000 })

    chat.finishRun("Posted the weekly summary.")
    await expect(replies(page, "Posted the weekly summary.")).toHaveCount(1, { timeout: 20_000 })
    expect(chat.approvalAnswers).toHaveLength(1)
  })

  test("restricted chat (P13, V9): no side panel or rail, no Edit, and a file says why it does not open here", async ({ page }) => {
    const chat = new FakeChat(scope)
      .exchangeWithFiles("Read this report", [{ name: "report.pdf", type: "application/pdf", size: 2048 }], "The report is short.")
      .exchange("And the summary?", "It is fine.")
    chat.executionProfile = "restricted"
    await openChat(page, chat)
    await expect(replies(page, "It is fine.")).toHaveCount(1, { timeout: 20_000 })

    await expect(page.getByTestId("v5-rail")).toHaveCount(0)
    await expect(page.getByTestId("v5-right-panel")).toHaveCount(0)
    await expect(page.getByRole("button", { name: /side panel/ })).toHaveCount(0)
    const last = questions(page, "And the summary?")
    await last.hover()
    await expect(last.getByRole("button", { name: "Edit message" })).toHaveCount(0)
    // The file is listed with a lock; pressing it says why it does not open here instead of doing nothing.
    const file = thread(page).getByRole("button", { name: /^report\.pdf · .* · can’t open here$/ })
    await expect(file).toBeVisible()
    await file.click()
    await expect(thread(page).getByRole("status").filter({ hasText: "Files don’t open in the side panel in this chat." })).toHaveCount(1)
  })

  test("private channel (N4): agents can't be added and the reason is next to the picker; a public channel takes agents", async ({ page }) => {
    await page.setViewportSize({ width: 1440, height: 900 })
    await page.goto("/chat?new=1&chat_v5=1")
    const form = page.locator("main[aria-labelledby=v5-new-chat-greeting]")
    await expect(form).toBeVisible({ timeout: 20_000 })
    await form.getByRole("radio", { name: "Channel" }).click()
    const channel = page.getByTestId("channel-form")
    await expect(channel.getByRole("textbox", { name: "Name" })).toBeVisible()
    await expect(channel.getByRole("combobox", { name: "Add an agent" })).toBeEnabled()

    await channel.getByRole("radio", { name: "Private" }).click()
    const agents = channel.getByRole("combobox", { name: "Add an agent" })
    await expect(agents).toBeDisabled()
    await expect(agents).toHaveAccessibleDescription("Agents can't join a private channel yet. Use a public channel to work with an agent.")
    await expect(channel.getByRole("combobox", { name: "Add a member" })).toBeEnabled()

    await channel.getByRole("radio", { name: "Public" }).click()
    await expect(channel.getByRole("combobox", { name: "Add an agent" })).toBeEnabled()
  })
})
