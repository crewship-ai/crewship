// T-F01, serial agent mailbox (docs/prd/WEBHOOKS-AGENT-PARALLELISM-IMPLEMENTATION-1-0.md,
// study STUDY-AGENT-FORK-PARALLELISM §6.2 phase 1): two people write to the
// same agent. The owner's message keeps the agent busy; the second person's
// first message in a new Chat v5 chat is accepted into the queue (202 queued,
// the "Queued messages" strip), never refused as busy, and once the agent is
// free the reply arrives in the second person's chat only.
//
// Full mode and a seeded agent only (PRD_AGENT_SLUG, PRD_AGENT_WORKSPACE_ID),
// plus PRD_MEMBER_EMAIL/PRD_MEMBER_PASSWORD: an existing person who can chat
// with that agent and whose current workspace is PRD_AGENT_WORKSPACE_ID. The
// scenario never adds members to that shared workspace. The provider-free
// part of the same requirement (five chats, retry, restart, order) is proved
// by cmd/crewship/acceptance_chat_mailbox_serial_test.go.
//
// The ID names its PRD test (T-F01 of the study, T05 of the implementation
// contract), not PRD A+B: it is listed under `diagnostic` in
// required-ids.json, so it is reported but the Craft/Artifacts RC gate does
// not count it.
import { randomUUID } from "node:crypto"
import type { APIRequestContext, Page } from "@playwright/test"
import { findAgent, type SeededAgent } from "./craft-proposal/agent"
import { expect, prdRequirement, test } from "./fixtures"

const thread = (page: Page) => page.getByTestId("v5-thread")
const composerBox = (page: Page) => page.getByTestId("v5-composer").getByRole("textbox").first()
const queueStrip = (page: Page) => page.getByRole("region", { name: "Queued messages" })

/** Starts the owner's chat with a turn that keeps the agent busy for a while. */
async function startBusyTurn(api: APIRequestContext, agent: SeededAgent, marker: string): Promise<string> {
  const res = await api.post(`/api/v1/agents/${encodeURIComponent(agent.id)}/chats/start?workspace_id=${encodeURIComponent(agent.workspaceId)}`, {
    data: {
      client_request_id: `prd-mailbox-${randomUUID()}`,
      content: `Run the shell command \`sleep 90\` and wait for it to finish. Then reply with exactly ${marker} and nothing else.`,
      send: true,
    },
  })
  expect(res.status(), `the owner's turn starts (${await res.text().catch(() => "")})`).toBe(201)
  const body = (await res.json()) as { chat_id: string; state: string }
  expect(body.state, "the agent was free for the owner's turn").toBe("sent")
  return body.chat_id
}

async function transcript(api: APIRequestContext, chatId: string): Promise<Array<{ role: string; content: string }>> {
  const res = await api.get(`/api/v1/chats/${encodeURIComponent(chatId)}/messages?limit=200`)
  expect(res.status(), `read chat ${chatId}`).toBe(200)
  const body = (await res.json()) as unknown
  return (Array.isArray(body) ? body : ((body as { messages?: unknown[] }).messages ?? [])) as Array<{ role: string; content: string }>
}

const says = (messages: Array<{ role: string; content: string }>, role: string, marker: string) =>
  messages.some((m) => m.role === role && typeof m.content === "string" && m.content.includes(marker))

test.describe("agent-mailbox", () => {
  test(
    "a second person's first message to a busy agent is queued, shown as queued, and answered in their own chat",
    { annotation: prdRequirement("T-F01.agent.mailbox.serial-queued", "Agent busy with another person's chat: a new chat's message is accepted as queued (never agent_busy), shown as queued, and answered in that chat only once the agent is free") },
    async ({ prd, request }) => {
      const seeded = prd.requireAgent()
      prd.requireAccount("member")
      test.setTimeout(15 * 60_000)
      const agent = await findAgent(request, seeded.slug, seeded.workspaceId)
      const memberApi = await prd.api("member")
      await findAgent(memberApi, seeded.slug, seeded.workspaceId)

      const ownerMarker = `PRDOWNER_${randomUUID().slice(0, 8)}`
      const memberMarker = `PRDMEMBER_${randomUUID().slice(0, 8)}`

      // The owner keeps the agent busy.
      const ownerChat = await startBusyTurn(request, agent, ownerMarker)
      // Give the run time to start in the agent's environment.
      await new Promise((r) => setTimeout(r, 10_000))

      // The second person writes in a new chat of the same agent.
      const ctx = await prd.browserContext("member")
      const page = await ctx.newPage()
      page.setDefaultTimeout(60_000)
      await page.goto(`/chat/${encodeURIComponent(agent.slug)}`)
      await expect(page.getByTestId("v5-composer")).toBeVisible({ timeout: 60_000 })
      const started = page.waitForResponse((r) => r.request().method() === "POST" && new URL(r.url()).pathname.endsWith("/chats/start"), { timeout: 60_000 })
      await composerBox(page).fill(`Reply with exactly ${memberMarker} and nothing else.`)
      await composerBox(page).press("Enter")
      const start = await started
      const startBody = (await start.json()) as { chat_id?: string; state?: string; item_id?: string }
      await prd.evidence("member-start.json", { status: start.status(), body: startBody })
      expect(start.status(), "the busy agent's new chat accepts the message as queued, not refused").toBe(202)
      expect(startBody.state).toBe("queued")
      expect(startBody.item_id, "the queue item id").toBeTruthy()
      const memberChat = startBody.chat_id!

      // The page shows it as queued, and never as a busy refusal.
      await expect(queueStrip(page), "the queued message is shown above the composer").toBeVisible({ timeout: 30_000 })
      await expect(queueStrip(page)).toContainText(memberMarker)
      await expect(page.getByText(/The agent is busy with another run/)).toHaveCount(0)
      await prd.evidence("member-queued.png", await page.screenshot({ fullPage: true }))

      // Once the owner's turn ends, the queued message runs and the reply
      // lands in the second person's chat.
      const reply = thread(page).locator('[data-role="assistant"]').filter({ hasText: memberMarker })
      await expect(reply, "the agent answers the queued message in this chat").toHaveCount(1, { timeout: 10 * 60_000 })
      await expect(queueStrip(page), "the queue is empty once the message ran").toHaveCount(0, { timeout: 60_000 })
      await expect(thread(page).locator('[data-role="user"]').filter({ hasText: memberMarker })).toHaveCount(1)
      await prd.evidence("member-answered.png", await page.screenshot({ fullPage: true }))

      // Each reply stays in its own chat.
      await expect.poll(async () => says(await transcript(request, ownerChat), "assistant", ownerMarker), { timeout: 5 * 60_000, message: "the owner's turn finished" }).toBe(true)
      const owner = await transcript(request, ownerChat)
      const member = await transcript(memberApi, memberChat)
      await prd.evidence("transcripts.json", { owner, member })
      expect(says(owner, "assistant", memberMarker), "the member's reply is not in the owner's chat").toBe(false)
      expect(says(owner, "user", memberMarker), "the member's message is not in the owner's chat").toBe(false)
      expect(says(member, "assistant", ownerMarker), "the owner's reply is not in the member's chat").toBe(false)
      expect(member.filter((m) => m.role === "user" && m.content.includes(memberMarker)), "the queued message was saved once").toHaveLength(1)
    },
  )
})
