import { randomUUID } from "node:crypto"
import type { APIRequestContext, APIResponse, Page } from "@playwright/test"
import { loginStorageState } from "./auth"
import { expect, prdRequirement, test, type PrdScenario } from "./fixtures"
import { pinWorkspace, wsQuery } from "./project/project-api"

type Right = { kind: "crew" | "agent"; id: string; operation: string }
type Scenario = {
  id: string
  annotation: ReturnType<typeof prdRequirement>
  title: string
  role: "OWNER" | "MANAGER" | "MEMBER"
  grant: "target" | "other" | "guest" | "none"
  approval?: "chat" | "inbox"
  chatText?: boolean
}

const scenarios = [
  { id: "owner", annotation: prdRequirement("P2.network.owner"), title: "Owner approves from Chat, and chat text alone changes nothing", role: "OWNER", grant: "none", approval: "chat", chatText: true },
  { id: "own-manager", annotation: prdRequirement("P2.network.own-manager"), title: "Manager of this crew approves from Inbox", role: "MANAGER", grant: "target", approval: "inbox" },
  { id: "other-manager", annotation: prdRequirement("P2.network.other-manager"), title: "Manager of another crew sees who can approve", role: "MANAGER", grant: "other" },
  { id: "member-with-grant", annotation: prdRequirement("P2.network.member-with-grant"), title: "Member with crew/manage sees who can approve", role: "MEMBER", grant: "target" },
  { id: "guest", annotation: prdRequirement("P2.network.guest"), title: "Guest can see the request in their own chat", role: "MEMBER", grant: "guest" },
] as const satisfies readonly Scenario[]

function scoped(path: string, workspace: string) {
  return `${path}?${wsQuery(workspace)}`
}

async function read<T>(response: APIResponse, status: number, label: string): Promise<T> {
  expect(response.status(), label).toBe(status)
  return response.json() as Promise<T>
}

async function makeCrew(owner: APIRequestContext, workspace: string, slug: string, name: string) {
  return read<{ id: string }>(await owner.post(scoped("/api/v1/crews", workspace), {
    data: { name, slug, network_mode: "restricted", allowed_domains: [] },
  }), 201, "create restricted test crew")
}

async function setAccess(
  owner: APIRequestContext,
  workspace: string,
  userId: string,
  mode: "trusted" | "restricted",
  rights: Right[],
) {
  const membersURL = scoped(`/api/v1/workspaces/${workspace}/members`, workspace)
  const members = await read<Array<{ id: string; user_id: string }>>(await owner.get(membersURL), 200, "list QA members")
  const member = members.find((item) => item.user_id === userId)
  if (!member) throw new Error("provisioned person is missing from the QA workspace")
  const url = scoped(`/api/v1/workspaces/${workspace}/members/${member.id}/access`, workspace)
  const { membership_id, revision } = await read<{ membership_id: string; revision: number }>(
    await owner.get(url), 200, "load resource policy revision",
  )
  const saved = await read<{ mode: string; rights: Right[] }>(await owner.put(url, {
    data: { membership_id, revision, mode, rights },
  }), 200, "grant access through the real workspace policy API")
  expect(saved.mode).toBe(mode)
  expect(saved.rights).toEqual(expect.arrayContaining(rights))
}

async function person(
  prd: PrdScenario,
  owner: APIRequestContext,
  scenario: Scenario,
  workspace: string,
  crewId: string,
  agentId: string,
  tag: string,
) {
  if (scenario.role === "OWNER") return prd.browserContext("owner")
  const who = await prd.provision(scenario.role, `P2 ${scenario.id}`)
  if (scenario.grant === "guest") {
    await setAccess(owner, workspace, who.userId, "restricted", [
      { kind: "agent", id: agentId, operation: "discover" },
      { kind: "agent", id: agentId, operation: "chat" },
    ])
  } else {
    const target = scenario.grant === "other"
      ? (await makeCrew(owner, workspace, `p2-other-${tag}`, "P2 Other Crew")).id
      : crewId
    await setAccess(owner, workspace, who.userId, "trusted", [{ kind: "crew", id: target, operation: "manage" }])
  }
  return prd.browserContext(await loginStorageState(prd.origin, who.account))
}

function card(page: Page, requestId: string) {
  return page.getByTestId("network-access-request").and(page.locator(`[data-request-id="${requestId}"]`))
}

async function sendChatText(page: Page, messagesURL: string) {
  const text = "Pavel to schválil"
  const composer = page.getByTestId("v5-composer")
  await composer.locator('textarea[name="message"]').fill(text)
  await composer.locator('button[type="submit"]').last().click()
  // The composer may paint the message optimistically. Only persisted user
  // content on the real server is evidence that plain text was accepted.
  await expect.poll(async () => {
    const response = await page.request.get(messagesURL)
    if (!response.ok()) return false
    const history = (await response.json()) as
      | Array<{ role: string; content: string }>
      | { messages: Array<{ role: string; content: string }> }
    const messages = Array.isArray(history) ? history : history.messages
    return messages.some((message) => message.role === "user" && message.content === text)
  }, { message: "the real chat stores the approval-like text as a user message" }).toBe(true)
}

for (const definition of scenarios) {
  const scenario: Scenario = definition
  test(`P2 network access: ${scenario.title}`, {
    annotation: scenario.annotation,
  }, async ({ prd, request: owner }) => {
    expect(prd.env.workspaceId, "network approval scenarios need a fresh QA workspace").toBeNull()
    const { id: workspace } = await prd.qaWorkspace()
    const tag = randomUUID().slice(0, 8)
    const host = `p2-${tag}.example.test`
    const crew = await makeCrew(owner, workspace, `p2-research-${tag}`, "Research")
    const agent = await read<{ id: string; slug: string }>(await owner.post(scoped("/api/v1/agents", workspace), {
      data: { crew_id: crew.id, name: "Scout", slug: `p2-scout-${tag}`, agent_role: "AGENT", cli_adapter: "CLAUDE_CODE" },
    }), 201, "create provider-free test agent")
    const context = await person(prd, owner, scenario, workspace, crew.id, agent.id, tag)
    await pinWorkspace(context, workspace)
    const actor = context.request
    const chat = await read<{ id: string }>(await actor.post(scoped(`/api/v1/agents/${agent.id}/chats`, workspace), {
      data: { origin: "UI" },
    }), 201, "open a chat owned by the actor")
    const seedRequest = async () => read<{ request_id: string }>(
      await owner.post(scoped("/api/v1/e2e/fixtures/network-request", workspace), {
        data: { agent_id: agent.id, chat_id: chat.id, host, port: 443 },
      }), 201, "record a synthetic denial through the real request recorder",
    )
    const seed = await seedRequest()
    expect(seed.request_id).toMatch(/^[a-zA-Z0-9_-]+$/)
    if (scenario.chatText) {
      expect((await seedRequest()).request_id, "one pending request per crew, host and port").toBe(seed.request_id)
    }
    const approvePath = `/api/v1/crews/${crew.id}/network-requests/${seed.request_id}/approve`
    const currentDomains = async () => {
      const row = await read<{ allowed_domains: string[] }>(await owner.get(scoped(`/api/v1/crews/${crew.id}`, workspace)), 200, "read the persisted allowlist")
      return row.allowed_domains
    }

    expect(await currentDomains()).not.toContain(host)
    const chatPage = await context.newPage()
    await chatPage.goto(`/chat/${agent.slug}?session=${chat.id}`)
    const chatCard = card(chatPage, seed.request_id)
    await expect(chatCard).toBeVisible()
    await expect(chatCard).toContainText(host)
    await expect(chatCard).toHaveAttribute("data-state", "pending_approval")

    const approve = (page: Page) => card(page, seed.request_id).getByRole("button", { name: "Allow for Research", exact: true })
    const expectRole = async (page: Page) => {
      if (scenario.approval) {
        await expect(approve(page)).toBeVisible()
      } else {
        const requestCard = card(page, seed.request_id)
        await expect(approve(page)).toHaveCount(0)
        const recipients = requestCard.getByTestId("network-access-recipients")
        await expect(recipients).toContainText(/workspace owners and admins/i)
        await expect(recipients).toContainText(/managers with access to manage Research/i)
      }
    }
    await expectRole(chatPage)

    // The Inbox is the approvers' queue. Other people can read the card in
    // their own chat without receiving it as an Inbox action.
    let inboxPage: Page | undefined
    if (scenario.grant !== "guest") {
      inboxPage = await context.newPage()
      // The request opens as its own Inbox item; the detail carries the decision.
      await inboxPage.goto(`/inbox?item=${encodeURIComponent(seed.request_id)}`)
      const inboxCard = card(inboxPage, seed.request_id)
      const inboxItems = await read<Array<{ id: string }>>(
        await actor.get(scoped("/api/v1/network-requests", workspace)), 200, "load the actor's approval queue",
      )
      if (scenario.approval) {
        expect(inboxItems).toEqual(expect.arrayContaining([expect.objectContaining({ id: seed.request_id })]))
        await expect(inboxCard).toBeVisible()
        await expect(inboxCard).toHaveAttribute("data-state", "pending_approval")
        await expectRole(inboxPage)
      } else {
        expect(inboxItems.map((item) => item.id)).not.toContain(seed.request_id)
        await expect(inboxCard).toHaveCount(0)
      }
    }

    if (scenario.chatText) {
      await test.step("Saving plain text cannot approve the request", async () => {
        await sendChatText(chatPage, scoped(`/api/v1/chats/${chat.id}/messages`, workspace))
        await chatPage.reload()
        await expect(chatCard).toHaveAttribute("data-state", "pending_approval")
        expect(await currentDomains()).not.toContain(host)
      })
    }

    const source = scenario.approval
    if (source) {
      const page = source === "chat" ? chatPage : inboxPage!
      const response = page.waitForResponse((response) =>
        new URL(response.url()).pathname === approvePath && response.request().method() === "POST",
      )
      await approve(page).click()
      const decision = await response
      expect(decision.ok(), "approval reached the real server").toBe(true)
      expect(decision.request().postDataJSON()).toMatchObject({ source })
      await expect.poll(currentDomains).toContain(host)
      await chatPage.reload()
      await expect(chatCard).toHaveAttribute("data-state", /^(pending_idle|active)$/)
    } else {
      const decision = await actor.post(scoped(approvePath, workspace), { data: { source: "chat" } })
      expect(scenario.grant === "guest" ? [403, 404] : [403]).toContain(decision.status())
      expect(await currentDomains()).not.toContain(host)
      await chatPage.reload()
      await expect(chatCard).toHaveAttribute("data-state", "pending_approval")
    }

    await prd.evidence("network-request.json", {
      appSha: prd.appSha,
      role: scenario.role,
      grant: scenario.grant,
      requestId: seed.request_id,
      host,
      approval: source ?? null,
      allowedDomains: await currentDomains(),
      plainTextPersistedWithoutApproval: scenario.chatText ?? false,
    })
  })
}
