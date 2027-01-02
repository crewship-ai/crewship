import { readFile } from "node:fs/promises"
import type { Page } from "@playwright/test"

import { test, expect } from "../fixtures/auth"
import { FakeChat, fixtureScope, type FixtureScope } from "./fake-chat"

// Chat v5 session header and list (PRD M1, M2, L5): Rename, Export as
// Markdown, Copy link, the focused agent's session search and Ctrl+Shift+F.
// Same footing as chat-v5.spec.ts: the fixture chats are answered in the
// browser (fake-chat.ts), nothing is written to the server.

const thread = (page: Page) => page.getByTestId("v5-thread")
const replies = (page: Page, text: string) => thread(page).locator('[data-role="assistant"]').filter({ hasText: text })
const header = (page: Page) => page.getByTestId("v5-thread-header")
// The list is the page's SecondaryPanel, an aside named Conversations (the thread header is outside it).
const list = (page: Page) => page.getByRole("complementary", { name: "Conversations" })

async function openChat(page: Page, chat: FakeChat, ...others: FakeChat[]): Promise<void> {
  await page.setViewportSize({ width: 1440, height: 900 })
  await chat.install(page, ...others)
  await page.goto(chat.url)
  await expect(page.getByTestId("chat-v5-layout")).toBeVisible({ timeout: 20_000 })
  await expect(thread(page)).toBeVisible({ timeout: 20_000 })
}

let scope: FixtureScope

test.describe("Chat v5 browser contract · session header and list", () => {
  test.beforeEach(async ({ page }) => {
    scope ??= await fixtureScope(page)
  })

  test("More → Rename: the server gets the new name, the header and the list show it", async ({ page }) => {
    const chat = new FakeChat(scope).exchange("What is two plus two?", "Two plus two is four.")
    chat.title = "Untitled numbers"
    await openChat(page, chat)
    await expect(replies(page, "Two plus two is four.")).toHaveCount(1, { timeout: 20_000 })
    await expect(header(page).getByTestId("v5-session-title")).toHaveText("Untitled numbers")

    await header(page).getByRole("button", { name: "More" }).click()
    await page.getByRole("menuitem", { name: "Rename" }).click()
    const dialog = page.getByRole("dialog")
    const name = dialog.getByRole("textbox", { name: "Session name" })
    await expect(name).toHaveValue("Untitled numbers")
    await name.fill("  Acceptance run  ")
    await dialog.getByRole("button", { name: "Rename", exact: true }).click()

    await expect(dialog).toBeHidden()
    expect(chat.renames).toEqual([{ title: "Acceptance run" }])
    await expect(header(page).getByTestId("v5-session-title")).toHaveText("Acceptance run")
    await expect(list(page).getByRole("button", { name: /^Acceptance run/ })).toBeVisible({ timeout: 20_000 })
    await expect(list(page).getByRole("button", { name: /^Untitled numbers/ })).toHaveCount(0)

    // The title itself is the other way in.
    await header(page).getByTestId("v5-session-title").click()
    await expect(page.getByRole("dialog").getByRole("textbox", { name: "Session name" })).toHaveValue("Acceptance run")
    await page.keyboard.press("Escape")
  })

  test("More → Export as Markdown downloads a .md with both sides of the conversation", async ({ page }) => {
    const chat = new FakeChat(scope).exchange("What is two plus two?", "Two plus two is four.").exchange("And three plus three?", "Six.")
    await openChat(page, chat)
    await expect(replies(page, "Six.")).toHaveCount(1, { timeout: 20_000 })

    await header(page).getByRole("button", { name: "More" }).click()
    await page.getByRole("menuitem", { name: "Export as Markdown" }).click()
    const downloading = page.waitForEvent("download")
    await page.getByRole("dialog").getByRole("button", { name: "Download as Markdown" }).click()
    const download = await downloading
    expect(download.suggestedFilename()).toMatch(/\.md$/)
    const markdown = await readFile(await download.path(), "utf8")
    // The export is headed by the session title; "Conversation with <agent>" is the fallback for an untitled chat.
    expect(markdown).toContain(`# ${chat.title}`)
    for (const text of ["What is two plus two?", "Two plus two is four.", "And three plus three?", "Six."]) expect(markdown).toContain(text)
  })

  test("Copy link puts the session's own address on the clipboard, without this tab's extra parameters", async ({ page, context }) => {
    await context.grantPermissions(["clipboard-read", "clipboard-write"])
    const chat = new FakeChat(scope).exchange("What is two plus two?", "Two plus two is four.")
    await chat.install(page)
    await page.setViewportSize({ width: 1440, height: 900 })
    await page.goto(`${chat.url}&utm_source=e2e`)
    await expect(replies(page, "Two plus two is four.")).toHaveCount(1, { timeout: 20_000 })

    await header(page).getByRole("button", { name: "Copy link" }).click()
    await expect(header(page).getByRole("status").filter({ hasText: "Link copied" })).toHaveCount(1)
    const copied = new URL(await page.evaluate(() => navigator.clipboard.readText()))
    expect(copied.origin).toBe(new URL(page.url()).origin)
    expect(copied.pathname).toBe(`/chat/${encodeURIComponent(scope.agent.slug)}`)
    expect(copied.searchParams.get("session")).toBe(chat.chatId)
    expect([...copied.searchParams.keys()].filter(key => !["session", "workspace_id", "chat_v5"].includes(key))).toEqual([])
  })

  test("search in the focused agent's sessions asks the server for titles, also when the words are part of the agent's name", async ({ page }) => {
    const quarterly = new FakeChat(scope).exchange("Numbers?", "Here are the numbers.")
    quarterly.title = "Quarterly numbers"
    const vendor = new FakeChat(scope).exchange("Contract?", "Here is the contract.")
    vendor.title = "Vendor contract"
    await openChat(page, quarterly, vendor)
    await expect(replies(page, "Here are the numbers.")).toHaveCount(1, { timeout: 20_000 })
    await expect(list(page).getByRole("button", { name: /^Vendor contract/ })).toBeVisible({ timeout: 20_000 })
    await expect(list(page).getByRole("button", { name: /^Quarterly numbers/ })).toBeVisible()

    const search = list(page).getByRole("textbox", { name: `Search ${scope.agent.name}’s sessions` })
    await search.fill("vendor")
    await expect.poll(() => quarterly.titleSearches).toContain("vendor")
    await expect(list(page).getByRole("button", { name: /^Vendor contract/ })).toBeVisible()
    await expect(list(page).getByRole("button", { name: /^Quarterly numbers/ })).toHaveCount(0)

    // The agent's own name is a title search here, not "every session of this agent".
    const name = scope.agent.name.toLowerCase()
    await search.fill(name)
    await expect.poll(() => quarterly.titleSearches).toContain(name)
    await expect(list(page).getByText("No matching sessions.")).toBeVisible()
    await expect(list(page).getByRole("button", { name: /^(Vendor contract|Quarterly numbers)/ })).toHaveCount(0)

    await search.fill("")
    await expect(list(page).getByRole("button", { name: /^Vendor contract/ })).toBeVisible()
    await expect(list(page).getByRole("button", { name: /^Quarterly numbers/ })).toBeVisible()
  })

  test("Ctrl+Shift+F opens the search across all chats; the list's search button does too", async ({ page }) => {
    const chat = new FakeChat(scope).exchange("What is two plus two?", "Two plus two is four.")
    await openChat(page, chat)
    await expect(replies(page, "Two plus two is four.")).toHaveCount(1, { timeout: 20_000 })

    // The shortcut is not taken inside a text field (the composer has the focus on arrival).
    await page.evaluate(() => (document.activeElement as HTMLElement | null)?.blur())
    await page.keyboard.press("Control+Shift+F")
    const query = page.getByRole("dialog").getByRole("combobox", { name: "Search query" })
    await expect(query).toBeVisible()
    await expect(query).toBeFocused()
    await page.keyboard.press("Escape")
    await expect(query).toBeHidden()

    await list(page).getByRole("button", { name: "Search all chats", exact: true }).click()
    await expect(page.getByRole("dialog").getByRole("combobox", { name: "Search query" })).toBeVisible()
  })
})
