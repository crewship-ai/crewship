import { test, expect, type Page } from "@playwright/test"

// Harbor 4 acceptance for the Files explorer on a real server with real data
// (no fixtures, nothing created): a chat's Files panel shows This chat
// (Attachments, Runs in this chat), the agent's files by origin and Crew
// shared, each with who sees it; and Crews › agent › Files shows the same
// explorer as a section of the agent. It reads only, so it tolerates an
// environment with few files and leaves nothing behind.
// Run against a dev server:
//   PLAYWRIGHT_BASE_URL=https://crewship-devN.example E2E_EMAIL=… E2E_PASSWORD=… \
//     pnpm exec playwright test e2e/harbor4/files.spec.ts --project=chromium

const PINNED = { crewship_sidebar_mode: "pinned", "crewship-appearance-sync": "0" }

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

async function api<T = unknown>(page: Page, path: string): Promise<T> {
  return page.evaluate(async (path) => {
    // eslint-disable-next-line no-restricted-syntax -- Browser-evaluated fixtures cannot capture the app apiFetch import.
    const res = await fetch(path)
    return res.ok ? res.json() : null
  }, path) as Promise<T>
}

type Agent = { id: string; slug: string; name: string; crew_id?: string | null }
type Chat = { id: string; kind?: string }

/** An agent in a crew with a chat the signed-in person may open, or null. */
async function agentWithChat(page: Page): Promise<{ ws: string; agent: Agent; chat: Chat } | null> {
  const ws = (await api<{ id: string }[]>(page, "/api/v1/workspaces"))?.[0]?.id
  if (!ws) return null
  const agents = (await api<Agent[]>(page, `/api/v1/agents?workspace_id=${ws}`)) ?? []
  for (const agent of agents.filter((a) => a.crew_id).slice(0, 10)) {
    const chats = (await api<Chat[]>(page, `/api/v1/agents/${agent.id}/chats?workspace_id=${ws}&kind=direct&limit=1`)) ?? []
    if (chats[0]) return { ws, agent, chat: chats[0] }
  }
  return null
}

const tree = (page: Page) => page.getByTestId("crew-files-list").first()
const section = (page: Page, id: string) => page.locator(`[data-section=${id}]`).first()

test.describe("Harbor 4 Files explorer", () => {
  test.use({ viewport: { width: 1440, height: 900 } })

  test("a chat's Files: This chat, the agent's files by origin, Crew shared", async ({ page }) => {
    const errors = watchErrors(page)
    await seed(page)
    await page.goto("/chat")
    const found = await agentWithChat(page)
    test.skip(!found, "environment prerequisite: an agent in a crew with a chat you can open")
    const { agent, chat } = found!

    await page.goto(`/chat/${encodeURIComponent(agent.slug)}?session=${encodeURIComponent(chat.id)}`)
    await expect(page.getByTestId("v5-rail")).toBeVisible({ timeout: 20_000 })
    await page.getByTestId("v5-rail-files").click()
    await expect(tree(page)).toBeVisible({ timeout: 20_000 })

    // Three sections in the design's order, each saying who sees it.
    await expect(section(page, "chat")).toBeVisible()
    const order = await page.locator("[data-section]").evaluateAll((els) => els.map((el) => el.getAttribute("data-section")))
    expect(order).toEqual(["chat", "home", "shared"])
    await expect(page.getByTestId("crew-files-audience-chat")).toHaveText(/^Visible to /)
    await expect(page.getByTestId("crew-files-audience-home")).toHaveText(/^Visible to /)
    await expect(page.getByTestId("crew-files-audience-shared")).toHaveText(/^Visible to /)

    // This chat: Attachments and Runs in this chat, open by default.
    await expect(tree(page).getByRole("treeitem", { name: /^Attachments/ }).first()).toHaveAttribute("aria-expanded", "true")
    const runs = tree(page).getByRole("treeitem", { name: /^Runs in this chat/ })
    await expect(runs).toHaveAttribute("aria-expanded", "true")
    // A run is named by when it ran, never by its id.
    await expect(tree(page).getByText(/^(msg|run|sched)_[a-z0-9]+/)).toHaveCount(0)

    // The agent's files: Loose files always, origin groups when there is something in them.
    await expect(tree(page).getByRole("treeitem", { name: /^Loose files/ })).toBeVisible({ timeout: 15_000 })
    for (const name of [/^Other chats/, /^Routines/, /^Issues/, /^Schedules & webhooks/]) {
      const group = tree(page).getByRole("treeitem", { name })
      if (await group.count()) {
        await group.click()
        await expect(group).toHaveAttribute("aria-expanded", "true")
      }
    }

    // Upload, More and the full explorer are on the bar; Run records and Trash one step away.
    await expect(page.getByRole("button", { name: "More file actions" })).toBeVisible()
    await page.getByRole("button", { name: "Trash" }).click()
    await expect(page.getByRole("heading", { name: "Trash" })).toBeVisible()
    await page.getByRole("button", { name: "Back to files" }).click()
    await expect(tree(page)).toBeVisible()

    // Search keeps the sections and says when nothing matches.
    await page.getByRole("searchbox", { name: "Search files" }).fill("zz-no-such-file-zz")
    await expect(page.getByText(/Nothing matches/)).toBeVisible({ timeout: 10_000 })

    expect(errors).toEqual([])
  })

  test("a chat attachment opens in its Craft application, in the chat", async ({ page }) => {
    const errors = watchErrors(page)
    await seed(page)
    await page.goto("/chat")
    const found = await agentWithChat(page)
    test.skip(!found, "environment prerequisite: an agent in a crew with a chat you can open")
    const { ws, agent, chat } = found!
    type Att = { id: string; filename: string }
    const atts = (await api<Att[]>(page, `/api/v1/agents/${agent.id}/chats/${chat.id}/attachments?workspace_id=${ws}`)) ?? []
    const workbook = atts.find((a) => /\.(xlsx|xlsm|dxf|figcraft)$/i.test(a.filename))
    test.skip(!workbook, "environment prerequisite: a workbook, drawing or design attached in that chat")

    await page.goto(`/chat/${encodeURIComponent(agent.slug)}?session=${encodeURIComponent(chat.id)}`)
    await expect(page.getByTestId("v5-rail")).toBeVisible({ timeout: 20_000 })
    await page.getByTestId("v5-rail-files").click()
    await expect(tree(page)).toBeVisible({ timeout: 20_000 })
    await tree(page).getByRole("treeitem", { name: new RegExp(workbook!.filename.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")) }).first().click()

    // Its application opens beside the chat, or the preview says in one line why it can't.
    const craft = page.getByTestId("chat-attachment-craft")
    const fallback = page.getByTestId("chat-attachment-fallback")
    await expect(craft.or(fallback)).toBeVisible({ timeout: 30_000 })
    if (await craft.isVisible()) {
      // A drawing or a design opens to read first; Edit opens its editor.
      const edit = craft.getByRole("button", { name: "Edit", exact: true })
      const editor = craft.locator("iframe, [data-testid=native-editor]").first()
      await expect(edit.or(editor).first()).toBeVisible({ timeout: 60_000 })
      if (await edit.isVisible()) await edit.click()
      await expect(craft.locator("iframe, [data-testid=native-editor]").first()).toBeVisible({ timeout: 60_000 })
      await expect(craft.getByRole("button", { name: /Share as artifact/ })).toBeVisible()
      // Read only: nothing is shared. Back to the files.
      await craft.getByRole("button", { name: "Back to files" }).click()
      await expect(tree(page)).toBeVisible()
    }
    expect(errors).toEqual([])
  })

  test("Crews › agent › Files is a section with the same explorer", async ({ page }) => {
    const errors = watchErrors(page)
    await seed(page)
    await page.goto("/crews")
    const found = await agentWithChat(page)
    test.skip(!found, "environment prerequisite: an agent in a crew")
    await page.goto(`/crews?agent=${encodeURIComponent(found!.agent.slug)}&tab=files`)
    const files = page.getByTestId("agent-files")
    await expect(files).toBeVisible({ timeout: 20_000 })
    await expect(files.getByTestId("crew-files")).toHaveAttribute("data-layout", "page")
    await expect(page).toHaveURL(/tab=files/)
    // The panel's Files row is the selected section, not a jump to the dock.
    await expect(page.getByTestId("crews-level-files")).toHaveAttribute("data-selected", "true")
    const order = await files.locator("[data-section]").evaluateAll((els) => els.map((el) => el.getAttribute("data-section")))
    expect(order).toEqual(["home", "shared"])
    await expect(files.getByRole("treeitem", { name: /^Loose files/ })).toBeVisible({ timeout: 15_000 })
    expect(errors).toEqual([])
  })
})
