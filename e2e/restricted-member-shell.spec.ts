import { test, expect, type Page } from "@playwright/test"
import { readFileSync } from "node:fs"
const fixture = JSON.parse(readFileSync(new URL("../internal/api/testdata/chat-entity-refs/page.json", import.meta.url), "utf8"))

// #2861 — a restricted account's shell must stay inside the restricted
// allowlist (internal/api/restricted_access.go): no /ws-token, so no reconnect
// loop and no "Reconnecting…" banner, and no shell call the server refuses.
//
// Every /api request is answered here, so the spec needs the frontend only.
// Anything not on the allowlist answers 404, as the server does for this
// account, and is recorded as a failure.

// Mirrors lib/restricted-endpoints.ts (kept literal so the spec has no build
// dependency on app code); lib/__tests__/restricted-endpoints.test.ts pins that
// list to the Go source.
const ALLOWED: RegExp[] = [
  /^GET \/api\/v1\/workspaces\/[^/]+\/restricted-projects\/[^/]+\/milestones(\/[^/]+)?$/,
  /^GET \/api\/v1\/workspaces\/[^/]+\/restricted-projects\/[^/]+$/,
  /^GET \/api\/v1\/workspaces\/[^/]+\/restricted-issue-projects$/,

  /^GET \/api\/v1\/workspaces\/[^/]+\/restricted-routine-library(\/[^/]+)?$/,
  /^GET \/api\/v1\/workspaces$/,
  /^GET \/api\/v1\/artifact-addresses\/[^/]+$/,
  /^GET \/api\/v1\/agents$/,
  /^GET \/api\/v1\/agents\/[^/]+$/,
  /^GET \/api\/v1\/workspaces\/[^/]+\/restricted-(pages|routines|routine-runs|issues)(\/[^/]+)?$/,
  /^GET \/api\/v1\/auth\/(sessions|cli-tokens)$/,
  /^GET \/api\/auth\/(session|csrf|providers)$/,
  /^POST \/api\/auth\/token\/refresh$/,
]

// As internal/api/restricted_directory.go answers a restricted account: every
// row carries the session's surfaces, derived from the allowlist. Without them
// the shell offers nothing (fail closed).
const SURFACES = ["chat", "routines", "pages", "account_security"]
const ROWS = [
  { id: "ws-a", name: "Alpha", slug: "alpha", currentUserRole: "MEMBER", currentUserAccessMode: "restricted", restricted_session: true, restricted_surfaces: SURFACES },
  { id: "ws-b", name: "Beta", slug: "beta", currentUserRole: "MEMBER", currentUserAccessMode: "trusted", restricted_session: true, restricted_surfaces: SURFACES },
]

// Browser interaction and exact HTTP intent only. Real grant/issuer authority
// and transactional publication remain native Router tests; no provider runs.
for (const width of [1280, 390]) {
  test(`Guest publishes the reviewed saved draft at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 900 })
    const unexpected: string[] = [], writes: string[] = []
    let draft = { draft_id: "browser-draft", revision: 3, base_revision: 2, name: "Shared candidate", description: "Reviewed description", definition: { name: "Candidate", steps: [] }, can_edit: true, can_publish: true }
    const item = { id: "shared", slug: "shared", name: "Shared candidate", status: "active", can_view: true, can_edit: true, can_results: false, can_run: false, runtime_ready: false }
    const base = "/api/v1/workspaces/ws-a/restricted-routine-library"
    await page.route("**/api/**", async route => {
      const req = route.request(), path = new URL(req.url()).pathname, key = `${req.method()} ${path}`
      let body: unknown = []
      if (key === `GET ${base}`) body = [item]
      else if (key === `GET ${base}/shared`) body = { ...item, definition: draft.definition, definition_hash: "browser-fixture", version: 1 }
      else if (key === `GET ${base}/shared/draft`) body = draft
      else if (key === `PUT ${base}/shared/draft`) {
        const value = req.postDataJSON(); writes.push("save")
        expect(value).toEqual({ draft_id: "browser-draft", revision: 3, base_revision: 2, name: "Reviewed browser draft", description: draft.description, definition: draft.definition })
        draft = { ...draft, ...value, revision: 4 }; body = draft
      } else if (key === `POST ${base}/shared/draft/validate` || key === `POST ${base}/shared/draft/publish`) {
        expect(req.postDataJSON()).toEqual({ draft_id: "browser-draft", revision: 4, base_revision: 2 })
        const publishing = path.endsWith("/publish"); writes.push(publishing ? "publish" : "validate")
        body = publishing ? { id: "shared", version: 2, publication_revision: 3 } : { valid: true, scope: "structure_only" }
      } else if (!ALLOWED.some(pattern => pattern.test(key))) {
        unexpected.push(key)
        return route.fulfill({ status: 404, contentType: "application/json", body: JSON.stringify({ error: "Resource not found" }) })
      } else if (path === "/api/auth/session") body = { user: { id: "u-r", name: "Rita", email: "rita@example.test" }, expires: "2099-01-01T00:00:00Z" }
      else if (path === "/api/v1/workspaces") body = ROWS
      else if (path === "/api/auth/csrf") body = { csrfToken: "t" }
      await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(body) })
    })
    await page.goto("/routines")
    await page.getByLabel("Routine definition", { exact: true }).selectOption("shared")
    await page.getByRole("button", { name: "Edit shared draft", exact: true }).click()
    await page.getByRole("textbox", { name: "Draft name", exact: true }).fill("Reviewed browser draft")
    await expect(page.getByRole("button", { name: "Publish reviewed draft" })).toBeDisabled()
    await page.getByRole("button", { name: "Save shared draft", exact: true }).click()
    await expect(page.getByText("Draft revision 4 · Based on publication 2")).toBeVisible()
    await page.getByRole("button", { name: "Check saved draft structure" }).click()
    await expect(page.getByText(/Structural check passed.*not a test run/)).toBeVisible()
    await page.getByRole("button", { name: "Publish reviewed draft" }).click()
    await expect(page.getByText(/Published version 2.*No run was started/)).toBeVisible()
    expect(writes).toEqual(["save", "validate", "publish"])
    expect(unexpected).toEqual([])
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth + 1)).toBe(true)
  })
}


// #3330: browser pairing is account security for a verified Guest session.
// These fixtures exercise visible menu/dialog behavior; real session/token
// authority remains covered by the Router and deployed acceptance separately.
for (const width of [1280, 390]) {
  test(`Guest CLI pairing from the account menu at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 900 })
    const forbidden: string[] = []
    let starts = 0
    let consumed = false
    await page.route("**/api/**", async route => {
      const request = route.request()
      const path = new URL(request.url()).pathname
      const key = `${request.method()} ${path}`
      let body: unknown = []
      if (key === "POST /api/v1/auth/pair/start") {
        starts++
        body = { code: "GUEST-PAIR", expires_at: new Date(Date.now() + 600_000).toISOString() }
      } else if (key === "GET /api/v1/auth/pair/poll") {
        expect(new URL(request.url()).searchParams.get("code")).toBe("GUEST-PAIR")
        body = { status: consumed ? "consumed" : "pending" }
      } else if (!ALLOWED.some(pattern => pattern.test(key))) {
        forbidden.push(key)
        return route.fulfill({ status: 404, contentType: "application/json", body: JSON.stringify({ error: "Resource not found" }) })
      } else if (path === "/api/auth/session") body = { user: { id: "u-r", name: "Rita", email: "rita@example.test" }, expires: "2099-01-01T00:00:00Z" }
      else if (path === "/api/auth/csrf") body = { csrfToken: "t" }
      else if (path === "/api/v1/workspaces") body = ROWS
      await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(body) })
    })
    await page.goto("/routines")
    await expect(page.getByRole("heading", { name: "Private routines" })).toBeVisible()
    if (width < 768) {
      // v67 phone header is one row (PAR-052): the user row lives in the
      // More sheet, as in chrome-roles.spec.ts.
      await page.getByRole("navigation", { name: "Primary" }).getByRole("button", { name: "More" }).click()
      await page.getByRole("dialog", { name: "Navigation" }).getByRole("button", { name: "User menu" }).click()
      // Harbor 2 G12: below 768 px the user menu is the kit MenuSheet, a
      // bottom-sheet dialog whose rows are buttons and links, not menuitems.
      const sheet = page.getByRole("dialog", { name: "User menu" })
      await expect(sheet).toBeVisible()
      await expect(page.getByRole("menu")).toHaveCount(0)
      await sheet.getByRole("button", { name: "Connect CLI…" }).click()
      await expect(sheet).toBeHidden()
    } else {
      await page.getByRole("button", { name: "User menu" }).click()
      await page.getByRole("menuitem", { name: "Connect CLI…" }).click()
    }
    const dialog = page.getByRole("dialog", { name: "Connect the CLI" })
    await expect(dialog).toBeVisible()
    const origin = new URL(page.url()).origin
    const isDefaultLocalServer = origin === "http://localhost:8080" || origin === "http://127.0.0.1:8080"
    await expect(dialog.getByTestId("pair-command")).toHaveText(`crewship login --pair --code=GUEST-PAIR${isDefaultLocalServer ? "" : ` --server=${origin}`}`)
    expect(starts).toBe(1)
    consumed = true
    await expect(dialog.getByRole("status")).toHaveText(/CLI connected/)
    expect(forbidden).toEqual([])
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth + 1)).toBe(true)
  })
}

// CHAT19 visible flow uses the existing isolated static UI fixture. Backend,
// source authority and prompt recall are covered by real Go/CLI tests.
for (const width of [1280, 390]) {
  test(`CHAT19 explicit preferences at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 900 })
    let feedback: { id: string; workspace_id: string; user_id: string; message_id: string; signal: string; reason?: string; revision: number; memory: { status: string; entry_id?: string } } | null = null
    let preferences: { id: string; revision: number; feedback_id: string; source_revision: number; chat_id: string; message_id: string; reason: string; value: string; status: string; source_type: string }[] = []
    let optedOut = false
    let processingReads = 0
    const posts: { reason?: string }[] = []
    const concise = "Next time, keep answers concise."
    const conclusion = "Next time, start with the conclusion."
    await page.addInitScript(() => localStorage.setItem("crewship.workspaceId:memory-user", "memory-ws"))
    await page.route("**/api/**", async route => {
      const req = route.request(), path = new URL(req.url()).pathname
      let body: unknown = []
      let status = 200
      if (path === "/api/auth/session") body = { user: { id: "memory-user", name: "Memory reader", email: "memory@example.test" }, expires: "2099-01-01T00:00:00Z" }
      else if (path === "/api/v1/workspaces") body = [{ id: "memory-ws", slug: "memory", name: "Memory workspace", currentUserRole: "OWNER", currentUserAccessMode: "trusted" }]
      else if (path === "/api/v1/agents" || path === "/api/v1/agents/memory-agent") { const agent = { id: "memory-agent", name: "Jamie", slug: "_", status: "IDLE", crew_id: "memory-crew", agent_role: "AGENT", current_user_can_chat: true }; body = path.endsWith("/agents") ? [agent] : agent }
      else if (path === "/api/v1/crews") body = [{ id: "memory-crew", slug: "memory-crew", name: "Memory crew" }]
      else if (path.endsWith("/chats")) body = [{ id: "memory-chat", title: "Feedback preferences", status: "IDLE", mode: "CHAT", origin: "UI", created_by: "memory-user", visibility: "private", message_count: 1, started_at: "2026-10-15T08:00:00Z" }]
      else if (path.endsWith("/execution-profile")) body = { mode: "trusted", audience: "private" }
      else if (path === "/api/v1/chats/memory-chat/participants") body = { participants: [{ user_id: "memory-user" }] }
      else if (path === "/api/v1/chats/memory-chat/messages") body = { messages: [{ id: "memory-message", role: "assistant", content: "Here is the completed summary.", ts: "2026-10-15T08:00:00Z" }] }
      else if (path === "/api/v1/feedback") {
        if (req.method() === "POST") {
          const data = req.postDataJSON(); posts.push(data)
          feedback = { id: "feedback-1", workspace_id: "memory-ws", user_id: "memory-user", message_id: "memory-message", signal: data.signal, reason: data.reason, revision: data.reason ? 2 : 1, memory: { status: data.reason ? "processing" : "feedback_only", entry_id: data.reason ? "preference-1" : undefined } }
          if (data.reason) preferences = [{ id: "preference-1", revision: 1, feedback_id: feedback.id, source_revision: 2, chat_id: "memory-chat", message_id: "memory-message", reason: data.reason, value: "", status: "processing", source_type: "feedback_reason" }]
          body = feedback; status = 201
        } else {
          if (feedback?.memory.status === "processing" && ++processingReads >= 3) { feedback.memory.status = "saved"; preferences = preferences.map(p => ({ ...p, status: "saved", value: p.reason === concise ? "prefers concise answers" : "prefers the conclusion first" })) }
          body = { feedback: feedback ? [feedback] : [] }
        }
      } else if (path.endsWith("/peers")) body = { peers: [], preferences }
      else if (path.endsWith("/peers/memory-user")) {
        const params = new URL(req.url()).searchParams
        if (req.method() === "PATCH") { const data = req.postDataJSON(); expect(data).toMatchObject({ entry_id: "preference-1", revision: 1 }); preferences = preferences.map(p => ({ ...p, reason: data.reason, revision: 2, status: "processing" })); feedback = { ...feedback!, reason: data.reason, memory: { status: "processing" } }; processingReads = 0 }
        else { expect(params.get("entry_id")).toBe("preference-1"); expect(params.get("revision")).toBe("2"); preferences = []; feedback = { ...feedback!, memory: { status: "withdrawn" } } }
        status = 204; body = null
      } else if (path.endsWith("/peer-consent")) { if (req.method() === "PUT") optedOut = req.postDataJSON().opted_out; body = { opted_out: optedOut } }
      else if (path.endsWith("/conversations")) body = { conversations: [], next_offset: null }
      else if (path === "/api/v1/me/preferences") body = {}
      else if (path === "/api/v1/ws-token") { status = 404; body = {} }
      await route.fulfill({ status, contentType: "application/json", body: status === 204 ? "" : JSON.stringify(body) })
    })
    await page.goto("/chat/_?session=memory-chat")
    await expect(page.getByText("Here is the completed summary.")).toBeVisible()
    await page.getByRole("button", { name: "Good response", exact: true }).click()
    await expect(page.getByRole("button", { name: /What should change next time/ })).toBeVisible()
    expect(posts[0].reason).toBeUndefined()
    await page.getByRole("button", { name: /What should change next time/ }).click()
    await page.getByRole("button", { name: concise, exact: true }).click()
    await expect(page.getByRole("status").filter({ hasText: "Processing" })).toBeVisible()
    await expect(page.getByText("Remembered for your next private chat with this agent.")).toBeVisible()
    await page.getByRole("button", { name: "Manage my preferences", exact: true }).click()
    const panel = page.getByRole("region", { name: "Your preferences for this agent" })
    await expect(panel.getByText(concise, { exact: true })).toBeVisible()
    await panel.getByText("Source", { exact: true }).click()
    await expect(panel.getByRole("link", { name: "Open source conversation" })).toBeVisible()
    await panel.getByRole("button", { name: "Change preference" }).click()
    await panel.getByRole("button", { name: conclusion, exact: true }).click()
    await expect(panel.getByRole("paragraph").filter({ hasText: conclusion })).toBeVisible()
    await panel.getByRole("button", { name: "Forget", exact: true }).click()
    // Widen the gap between the backdrop and content exit animations. Reopen
    // through the normal controls while the previous content could still be mounted.
    await page.addStyleTag({ content: '[data-slot="alert-dialog-content"][data-state="closed"] { animation-duration: 2s }' })
    await page.getByRole("alertdialog").getByRole("button", { name: "Forget preference", exact: true }).click()
    await expect(panel.getByText("No preferences saved for this agent yet.")).toBeVisible()
    await panel.getByRole("button", { name: "Turn off and forget", exact: true }).click()
    await page.getByRole("alertdialog").getByRole("button", { name: "Turn off and forget", exact: true }).click()
    await expect(panel.getByText("Personal memory off", { exact: true })).toBeVisible()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth + 1)).toBe(true)
  })
}

for (const width of [1280, 390]) {
  test(`restricted member shell at ${width}px: no reconnect banner, no forbidden request`, async ({ page }) => {
    await page.clock.install()
    // Observe from document creation, including a banner mounted and removed
    // in the same turn. Keep the observation across both navigations.
    await page.addInitScript(() => {
      if (window !== window.top) return
      const selector = '[data-testid="realtime-banner"]'
      const observer = new MutationObserver(records => {
        for (const record of records) {
          for (const node of [...record.addedNodes, ...record.removedNodes, record.target]) {
            if (record.oldValue === "realtime-banner" || (node instanceof Element && (node.matches(selector) || node.querySelector(selector)))) {
              sessionStorage.setItem("test-realtime-banner-seen", "true")
              observer.disconnect()
              return
            }
          }
        }
      })
      observer.observe(document, { childList: true, subtree: true, attributes: true, attributeOldValue: true, attributeFilter: ["data-testid"] })
    })
    const expectNoBanner = async () => {
      expect(await page.evaluate(() => sessionStorage.getItem("test-realtime-banner-seen"))).toBeNull()
      await expect(page.getByTestId("realtime-banner")).toHaveCount(0)
      await expect(page.getByText(/Reconnecting|Connection lost/)).toHaveCount(0)
    }
    await page.setViewportSize({ width, height: 900 })
    const forbidden: string[] = []
    const sockets: string[] = []
    // Next's dev-server HMR socket (/_next/…) exists only under `next dev`;
    // the assertion is about the application's realtime socket.
    page.on("websocket", (ws) => {
      if (!new URL(ws.url()).pathname.startsWith("/_next/")) sockets.push(ws.url())
    })

    await page.route("**/api/**", async (route) => {
      const request = route.request()
      const path = new URL(request.url()).pathname
      const key = `${request.method()} ${path}`
      if (!ALLOWED.some((re) => re.test(key))) {
        forbidden.push(key)
        return route.fulfill({ status: 404, contentType: "application/json", body: JSON.stringify({ error: "Resource not found" }) })
      }
      let body: unknown = []
      if (path === "/api/auth/session") body = { user: { id: "u-r", name: "Rita", email: "rita@example.test" }, expires: "2099-01-01T00:00:00Z" }
      else if (path === "/api/auth/csrf") body = { csrfToken: "t" }
      else if (path === "/api/v1/workspaces") body = ROWS
      await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(body) })
    })

    await page.goto("/routines")
    await expect(page.getByRole("heading", { name: "Private routines" })).toBeVisible()
    // Exercise the 4 s reconnect timer and all intervening callbacks.
    await page.clock.runFor(5_000)
    await expectNoBanner()
    expect(sockets).toEqual([])
    expect(forbidden).toEqual([])

    // A screen outside the surfaces is never mounted, so it sends nothing.
    await page.goto("/issues")
    // Harbor 2 G03: the No-access state names the screen and offers one way on.
    await expect(page.getByRole("heading", { name: "Issues isn’t part of your access" })).toBeVisible()
    await page.clock.runFor(1_000)
    await expectNoBanner()
    expect(sockets).toEqual([])
    expect(forbidden).toEqual([])
  })
}

// DSH-02 (#3505 → #3481, SHL-07): a restricted session has no Dashboard, so
// the phone Home tab leads to its own home (chat here) and Chat is not
// offered a second time.
test("phone Home tab leads to the restricted home and Chat is not offered twice", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 })
  await page.route("**/api/**", async (route) => {
    const path = new URL(route.request().url()).pathname
    let body: unknown = []
    if (path === "/api/auth/session") body = { user: { id: "u-r", name: "Rita", email: "rita@example.test" }, expires: "2099-01-01T00:00:00Z" }
    else if (path === "/api/auth/csrf") body = { csrfToken: "t" }
    else if (path === "/api/v1/workspaces") body = ROWS
    await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(body) })
  })
  await page.goto("/routines")
  const tabs = page.getByRole("navigation").filter({ has: page.getByRole("button", { name: /^more$/i }) })
  const home = tabs.getByRole("link", { name: "Home" })
  await expect(home).toHaveAttribute("href", "/chat")
  await expect(tabs.getByRole("link", { name: "Chat" })).toHaveCount(0)
})

// The production grid stays read only while mobile navigation returns the
// selected source context to an actionable composer, without sending it.
test.describe("mobile artifact selection", () => {
  test.use({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true })
  test("Closing the side panel and asking about a selection preserves the draft", async ({ page }) => {
    let sendAttempts = 0
    const agent = { id: "entity-agent", slug: "_", name: "Jamie", status: "IDLE", crew_id: "crew", crew_name: "Platform", role: "lead", current_user_can_chat: true }
    await page.route("**/api/**", async (route) => {
      const request = route.request(), path = new URL(request.url()).pathname
      let body: unknown = [], status = 200
      if (request.method() === "POST" && path.includes("/chats/")) sendAttempts++
      if (path === "/api/auth/session") body = { user: { id: "viewer", name: "Pavel", email: "pavel@example.test" }, expires: "2099-01-01T00:00:00Z" }
      else if (path === "/api/v1/workspaces") body = [{ id: "test-workspace-id", name: "Test", slug: "test", currentUserRole: "ADMIN" }]
      else if (path === "/api/v1/ws-token") { status = 404; body = {} }
      else if (path === "/api/v1/conversations") body = { conversations: [], next_offset: null }
      else if (path === "/api/v1/agents") body = [agent]
      else if (path === "/api/v1/crews") body = [{ id: "crew", name: "Platform", slug: "platform" }]
      else if (path === "/api/v1/agents/entity-agent") body = agent
      else if (path === "/api/v1/agents/entity-agent/chats") body = [{ id: "chat-1", title: "Table selection", mode: "private", kind: "direct", status: "active", message_count: 1, started_at: "2026-10-13T09:00:00Z", updated_at: "2026-10-13T09:00:00Z" }]
      else if (path.endsWith("/execution-profile")) body = { mode: "trusted" }
      else if (path.endsWith("/messages")) body = { messages: [{ id: "trigger-message", role: "user", content: "Read the output", ts: "2026-10-13T09:00:00Z" }] }
      else if (path.endsWith("/entity-refs")) body = { contract_version: 1, reset: true, snapshot_id: "empty", refs: [], has_more: false, snapshot_complete: true, next_cursor: "" }
      else if (path === "/api/v1/agents/entity-agent/files") body = [{ name: "selection.csv", path: "runs/msg_test/selection.csv", is_dir: false, size: 33 }]
      else if (path === "/api/v1/agents/entity-agent/files/download") return route.fulfill({ contentType: "application/octet-stream", body: "Region,Revenue\nNorth,10\nSouth,20\n" })
      await route.fulfill({ status, contentType: "application/json", body: JSON.stringify(body) })
    })
    await page.goto("/chat/_?session=chat-1")
    const composer = page.getByTestId("v5-composer").locator("textarea[name=message]")
    await expect(composer).toBeVisible({ timeout: 30_000 })
    await composer.fill("Keep this existing draft.")
    const panel = page.getByTestId("v5-right-panel")
    const openPanel = page.getByRole("button", { name: "Show side panel", exact: true })
    const artifacts = panel.getByRole("tab", { name: "Artifacts", exact: true })
    const file = panel.getByRole("button", { name: /^selection\.csv/ })
    const grid = panel.getByRole("region", { name: "Spreadsheet preview", exact: true })
    await openPanel.click()
    await artifacts.click()
    await file.click()
    await expect(grid).toBeVisible({ timeout: 30_000 })
    await panel.getByRole("button", { name: "Close side panel", exact: true }).click()
    await expect(panel).toBeHidden()
    await composer.click({ trial: true })
    await expect(composer).toHaveValue("Keep this existing draft.")
    await openPanel.click()
    await expect(grid).toBeVisible()
    await panel.getByRole("tab", { name: "Work", exact: true }).click()
    await expect(grid).toBeHidden()
    await artifacts.click()
    await expect(grid).toBeVisible()
    await grid.getByRole("checkbox", { name: "Select source row 2", exact: true }).check()
    await grid.getByRole("button", { name: "Ask about selection (1)", exact: true }).focus()
    await page.keyboard.press("Enter")
    await expect(panel).toBeHidden()
    await composer.click({ trial: true })
    await expect(composer).toHaveValue(/Keep this existing draft\.[\s\S]*A2:B2/)
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    const draft = await composer.inputValue()
    await page.reload()
    await expect(composer).toHaveValue(draft, { timeout: 30_000 })
    expect(sendAttempts).toBe(0)
  })
})

for (const width of [1280,390]) {
  test(`Guest project Issues at ${width}px show only the authorized projection`,async({page})=>{
    await page.setViewportSize({width,height:900})
    const forbidden:string[]=[]
    let revoked=false
    await page.route("**/api/**",async route=>{
      const request=route.request();const path=new URL(request.url()).pathname;const key=`${request.method()} ${path}`
      if(!ALLOWED.some(re=>re.test(key))){forbidden.push(key);return route.fulfill({status:404,contentType:"application/json",body:"{}"})}
      let body:unknown=[]
      if(path==="/api/auth/session")body={user:{id:"issue-guest",name:"Guest",email:"guest@example.test"},expires:"2099-01-01T00:00:00Z"}
      else if(path==="/api/v1/workspaces")body=[{...ROWS[0],restricted_surfaces:["issues","account_security"]}]
      else if(path.endsWith("/restricted-issues"))body=revoked?[]:[{id:"shared-issue",identifier:"SHARED-1",title:"Client project issue",status:"TODO",project_id:"project-1",project_name:"Client project",can_read:true}]
      await route.fulfill({status:200,contentType:"application/json",body:JSON.stringify(body)})
    })
    await page.goto("/issues")
    await expect(page.getByRole("heading",{name:"Issues shared with you"})).toBeVisible()
    await expect(page.getByRole("link",{name:"Client project issue"})).toBeVisible()
    expect(forbidden).toEqual([])
    revoked=true
    await page.getByRole("button",{name:"Refresh",exact:true}).click()
    await expect(page.getByRole("link",{name:"Client project issue"})).toHaveCount(0)
    await expect(page.getByRole("heading",{name:"No issues shared here"})).toBeVisible()
    expect(forbidden).toEqual([])
  })
}


// Production static export with real-handler projection fixtures. No provider,
// Docker runtime, persistent data or shared development instance is involved.
for (const width of [1280, 390]) {
  test(`durable issue card: edit, reload, keyboard detail and revocation at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 900 })
    let revoked = false, revision = 1, writes = 0
    let status = "PLANNING"
    let hasReply = false, loseCommentAck = false
    let refsFailure: "network" | "server" | null = null
    const commentKeys = new Set<string>()
    const agent = { id: "entity-agent", slug: "_", name: "Jamie", status: "IDLE", crew_id: "crew", crew_name: "Platform", role: "lead", current_user_can_chat: true }
    const issue = () => ({ id: "entity-1", identifier: "ENG-1", workspace_id: "test-workspace-id", crew_id: "crew", title: "Synthetic title", status, priority: "none", revision, aggregate_revision: revision, allowed_actions: ["view", "comment", "change_status"], labels: [], created_at: "2026-10-13T09:00:00Z", updated_at: "2026-10-13T09:00:00Z" })
    await page.route("**/api/**", async (route) => {
      const request = route.request(), path = new URL(request.url()).pathname
      let body: unknown = []
      let code = 200
      if (path === "/api/auth/session") body = { user: { id: "viewer", name: "Pavel", email: "pavel@example.test" }, expires: "2099-01-01T00:00:00Z" }
      else if (path === "/api/v1/workspaces") body = [{ id: "test-workspace-id", name: "Test", slug: "test", currentUserRole: "ADMIN" }]
      else if (path === "/api/v1/ws-token") { code = 404; body = {} }
      else if (path === "/api/v1/conversations") body = { conversations: [], next_offset: null }
      else if (path === "/api/v1/agents") body = [agent]
      else if (path === "/api/v1/crews") body = [{ id: "crew", name: "Platform", slug: "platform" }]
      else if (path === "/api/v1/agents/entity-agent") body = agent
      else if (path.endsWith("/peers")) body = { peers: [], preferences: [] }
      else if (path.endsWith("/peer-consent")) body = { opted_out: false }
      else if (path === "/api/v1/feedback") body = request.method() === "POST"
        ? { id: "detail-feedback", workspace_id: "test-workspace-id", user_id: "viewer", message_id: "reply", signal: "helpful", revision: 1, memory: { status: "feedback_only" } }
        : { feedback: [] }
      else if (path === "/api/v1/agents/entity-agent/chats") body = [{ id: "chat-1", title: "Issue cards", mode: "private", kind: "direct", status: "active", message_count: 2, started_at: "2026-10-13T09:00:00Z", updated_at: "2026-10-13T09:01:00Z" }]
      else if (path.endsWith("/execution-profile")) body = { mode: "trusted" }
      else if (path.endsWith("/participants")) body = { participants: [{ user_id: "viewer" }] }
      else if (path.endsWith("/messages")) body = { messages: [
        { id: "trigger-message", role: "user", content: "Show the issue", ts: "2026-10-13T09:00:00Z" },
        ...(hasReply ? [{ id: "reply", role: "assistant", content: "Here is the result.", run_id: "entity-run", ts: "2026-10-13T09:01:00Z" }] : []),
      ] }
      else if (path.endsWith("/entity-refs")) {
        if (refsFailure === "network") return route.abort("failed")
        if (refsFailure === "server") return route.fulfill({ status: 500, contentType: "application/json", body: "{}" })
        if (revoked) { code = 404; body = {} }
        else body = { ...fixture, contract_version: 1, has_more: false, snapshot_complete: true, refs: [{ ...fixture.refs[0], anchor: { ...fixture.refs[0].anchor, run_status: hasReply ? "completed" : "failed" }, current: { ...fixture.refs[0].current, status, revision, aggregate_revision: revision, allowed_actions: issue().allowed_actions } }] }
      }
      else if (path === "/api/v1/crews/crew/issues/ENG-1/comments" && request.method() === "POST") {
        commentKeys.add(request.headers()["idempotency-key"])
        if (loseCommentAck) { loseCommentAck = false; return route.abort("failed") }
        body = { id: "comment-1" }
      }
      else if (path === "/api/v1/issues/ENG-1") body = issue()
      else if (path === "/api/v1/crews/crew/issues/ENG-1" && request.method() === "PATCH") {
        const edit = request.postDataJSON()
        expect(edit.expected_revision).toBe(revision)
        expect(request.headers()["idempotency-key"]).toBeTruthy()
        writes++; revision++; status = edit.status; body = issue()
      }
      await route.fulfill({ status: code, contentType: "application/json", body: JSON.stringify(body) })
    })
    await page.goto("/chat/_?session=chat-1")
    const card = page.locator("section").filter({ has: page.getByRole("heading", { name: "Synthetic title", exact: true }) })
    // Cold static-export hydration includes profile, history and reference requests.
    // Keep this startup budget separate from the default bounded mutation/revocation checks.
    await expect(card).toBeVisible({ timeout: 30_000 })
    await expect(page.locator('[data-entity-card-anchor="trigger-message"]').getByText("ENG-1")).toBeVisible()
    await expect(page.getByText("Run ended without a reply · failed")).toBeVisible()
    // Permission controls come from the viewer projection, including in detail.
    await expect(card.getByRole("button", { name: "Edit", exact: true })).toBeVisible()
    await card.getByRole("button", { name: "Edit", exact: true }).focus()
    await page.keyboard.press("Enter")
    await expect(card.getByRole("combobox", { name: "Status" })).toBeVisible()
    await expect(card.getByRole("textbox", { name: "Title" })).toHaveCount(0)
    await card.getByRole("combobox", { name: "Status" }).selectOption("IN_PROGRESS")
    await card.getByRole("button", { name: "Save", exact: true }).click()
    await expect(card.getByText("In Progress", { exact: true })).toBeVisible()
    expect(writes).toBe(1)
    hasReply = true
    await page.reload()
    await expect(page.locator('[data-entity-card-anchor="reply"]').getByText("ENG-1")).toBeVisible()
    await expect(card.getByText("In Progress", { exact: true })).toBeVisible()
    await card.getByRole("button", { name: "Comment", exact: true }).click()
    const inlineComment = card.getByRole("textbox", { name: "Comment", exact: true })
    await inlineComment.fill("One durable comment")
    await inlineComment.focus()
    const refreshed = page.waitForResponse(response => response.url().includes("/entity-refs"))
    await page.evaluate(() => document.dispatchEvent(new Event("visibilitychange")))
    await refreshed
    await expect(inlineComment).toBeFocused()
    await expect(inlineComment).toHaveValue("One durable comment")
    loseCommentAck = true
    await card.getByRole("button", { name: "Save", exact: true }).click()
    await expect(card.getByText("The outcome is unknown. Your draft is kept.")).toBeVisible()
    await page.reload()
    await card.getByRole("button", { name: "Comment", exact: true }).click()
    await expect(card.getByText("The outcome is unknown. Your draft is kept.")).toBeVisible()
    const retry = card.getByRole("button", { name: "Check and retry the same operation" })
    // The pointer is left at the edge of this button by the previous click. A
    // hover lift would move the hit area from under it, so Playwright would
    // see two alternating positions and never find the element stable.
    await retry.hover()
    // A cancelled or replaced transition rejects `finished` with AbortError,
    // so settle every animation and look again until none is left.
    await retry.evaluate(async el => {
      for (let round = 0; round < 10; round++) {
        const animations = el.getAnimations()
        if (animations.length === 0) return
        await Promise.allSettled(animations.map(animation => animation.finished))
      }
    })
    expect(await retry.evaluate(el => getComputedStyle(el).translate)).toMatch(/^(none|0px)( 0px){0,2}$/)
    await retry.click()
    await expect(card.getByRole("textbox", { name: "Comment", exact: true })).toHaveCount(0)
    expect(commentKeys.size).toBe(1)
    const opener = card.getByRole("button", { name: "Open on right" })
    await opener.focus(); await page.keyboard.press("Enter")
    await expect(page.getByRole("button", { name: "Back to Work" })).toBeVisible()
    await expect(page.getByRole("button", { name: "Change status" })).toBeVisible()
    await expect(page.getByRole("button", { name: "Change priority" })).toHaveCount(0)
    const panelComment = page.getByPlaceholder("Write a comment.  @ to bring in an agent.")
    const issuePanel = page.getByRole("button", { name: "Back to Work" }).locator("xpath=../..")
    await panelComment.fill("Comment survives a field save")
    await page.getByRole("button", { name: "Change status", exact: true }).click()
    await page.getByRole("button", { name: "Done", exact: true }).click()
    await page.getByRole("button", { name: "Save changes", exact: true }).click()
    await expect(page.getByRole("button", { name: "Save changes", exact: true })).toHaveCount(0)
    await expect(panelComment).toHaveValue("Comment survives a field save")

    // Real production DOM must survive a completed failed check, not only an
    // in-flight fetch. Both kinds of outage used to unmount this editor.
    for (const failure of ["server", "network"] as const) {
      refsFailure = failure
      await panelComment.focus()
      await panelComment.evaluate((el: HTMLTextAreaElement) => el.setSelectionRange(3, 9))
      const editor = await panelComment.elementHandle()
      const completed = failure === "server"
        ? page.waitForResponse((r) => new URL(r.url()).pathname.endsWith("/entity-refs") && r.status() === 500).then((r) => r.finished())
        : page.waitForEvent("requestfailed", { predicate: (r) => new URL(r.url()).pathname.endsWith("/entity-refs") })
      await page.evaluate(() => document.dispatchEvent(new Event("visibilitychange")))
      await completed
      await page.evaluate(() => new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve()))))
      await expect(issuePanel.getByText("Checking current access…", { exact: true })).toBeVisible()
      expect(await editor!.evaluate((el: HTMLTextAreaElement) => ({ same: el.isConnected && document.activeElement === el, start: el.selectionStart, end: el.selectionEnd, value: el.value }))).toEqual({ same: true, start: 3, end: 9, value: "Comment survives a field save" })
      refsFailure = null
      const recovered = page.waitForResponse((r) => new URL(r.url()).pathname.endsWith("/entity-refs") && r.ok())
      await page.evaluate(() => document.dispatchEvent(new Event("visibilitychange")))
      await recovered
      await expect(issuePanel.getByText("Checking current access…", { exact: true })).toHaveCount(0)
      await expect(panelComment).toHaveValue("Comment survives a field save")
    }

    if (width === 1280) {
      // An open Issue belongs to Work and must not cover other side panels.
      await page.getByTestId("v5-rail-artifacts").click()
      await expect(page.getByTestId("v5-artifacts-empty-made")).toBeVisible()
      await expect(page.getByRole("button", { name: "Back to Work" })).toHaveCount(0)
      await page.getByTestId("v5-rail-work").click()
      await expect(page.getByRole("button", { name: "Back to Work" })).toBeVisible()
      await page.getByTestId("v5-rail-memory").click()
      await expect(page.getByRole("region", { name: "Your preferences for this agent" })).toBeVisible()
      await expect(page.getByRole("button", { name: "Back to Work" })).toHaveCount(0)
      await page.keyboard.press("Escape")
      await page.getByTestId("v5-rail-work").click()
      await expect(page.getByRole("button", { name: "Back to Work" })).toBeVisible()
      await page.getByRole("button", { name: "Good response", exact: true }).click()
      await page.getByRole("button", { name: /What should change next time/ }).click()
      await page.getByRole("button", { name: "Manage my preferences", exact: true }).click()
      await expect(page.getByRole("region", { name: "Your preferences for this agent" })).toBeVisible()
      await page.getByTestId("v5-rail-work").focus()
      await page.keyboard.press("Enter")
      await expect(page.getByRole("button", { name: "Back to Work" })).toBeVisible()
      await expect(page.getByRole("button", { name: "Change status" })).toBeVisible()
    }
    if (width === 390) {
      const issue = page.getByTestId("v5-right-panel")
      await expect(issue.getByRole("button", { name: "Back to Work" })).toBeVisible()
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
      await page.keyboard.press("Escape")
      await expect(issue).toBeHidden()
      await opener.click()
    }
    revoked = true
    await page.evaluate(() => document.dispatchEvent(new Event("visibilitychange")))
    await expect(page.getByRole("heading", { name: "Synthetic title", exact: true })).toHaveCount(0)
    await expect(page.getByText("ENG-1", { exact: true })).toHaveCount(0)
    await expect(page.getByRole("button", { name: "Back to Work" })).toHaveCount(0)
    await expect(page.getByText("Unavailable", { exact: true })).toBeVisible()
  })
}

test("Guest card capability is generic and never fetches identity or object data", async ({ page }) => {
  const protectedRequests: string[] = []
  const agent = { id: "entity-agent", slug: "_", name: "Jamie", status: "IDLE", crew_id: "crew", current_user_can_chat: true }
  await page.route("**/api/**", async (route) => {
    const path = new URL(route.request().url()).pathname
    if (path.endsWith("/entity-refs") || path.includes("/issues/")) protectedRequests.push(path)
    let body: unknown = []
    if (path === "/api/auth/session") body = { user: { id: "guest", name: "Guest", email: "guest@example.test" }, expires: "2099-01-01T00:00:00Z" }
    else if (path === "/api/v1/workspaces") body = [{ id: "test-workspace-id", name: "Test", slug: "test", currentUserRole: "MEMBER", currentUserAccessMode: "restricted", restricted_session: true, restricted_surfaces: ["chat", "account_security"] }]
    else if (path === "/api/v1/conversations") body = { conversations: [], next_offset: null }
      else if (path === "/api/v1/agents") body = [agent]
    else if (path === "/api/v1/agents/entity-agent") body = agent
    else if (path === "/api/v1/agents/entity-agent/chats") body = [{ id: "chat-1", title: "Chat", kind: "direct", status: "active", message_count: 1, started_at: "2026-10-13T09:00:00Z" }]
    else if (path.endsWith("/restricted-files") || path.endsWith("/project-input-options")) body = { files: [], has_more: false }
    else if (path.endsWith("/restricted-context")) body = { entries: [] }
    else if (path.endsWith("/execution-profile")) body = { mode: "restricted" }
    else if (path.endsWith("/messages")) body = { messages: [{ id: "trigger-message", role: "user", content: "Show the issue", ts: "2026-10-13T09:00:00Z" }] }
    await route.fulfill({ contentType: "application/json", body: JSON.stringify(body) })
  })
  await page.goto("/chat/_?session=chat-1")
  await expect(page.getByText("Show the issue", { exact: true })).toBeVisible()
  await expect(page.getByText("Unavailable", { exact: true })).toBeVisible()
  await expect(page.getByRole("heading", { name: "Something went wrong", exact: true })).toHaveCount(0)
  expect(protectedRequests).toEqual([])
  await expect(page.getByText("ENG-1", { exact: true })).toHaveCount(0)
  await expect(page.getByText("Synthetic title", { exact: true })).toHaveCount(0)
})

// CHAT-H0: isolated static UI fixtures only. Real WS replay, backend authority,
// durable publication and provider execution are separate acceptance surfaces.
for (const width of [1280, 390]) {
  test(`CHAT-H0 safe persisted activity and reasoning at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 900 })
    await page.addInitScript(() => localStorage.setItem("crewship.workspaceId:chat-h0-user", "chat-h0-ws"))
    const checkpoint = { version: 1, run_id: "run-h0", turn_id: "turn-h0", through_seq: 6, turn_state: "failed" }
    const parts = [
      { id: "reason-h0", type: "thinking", content: "legacy private content must not render", thinking: { visibility: "summary", state: "completed", summary: "Checked the public sources", intervals: [{ started_at: "2026-10-18T08:00:00Z", ended_at: "2026-10-18T08:00:02Z" }] } },
      { id: "tool-h0-a", type: "activity", content: "Read", tool_call_id: "call-h0-a", activity: { kind: "read", name: "Read", state: "succeeded" } },
      { id: "tool-h0-b", type: "activity", content: "Search", tool_call_id: "call-h0-b", activity: { kind: "search", name: "Search", state: "failed" } },
      { id: "legacy-h0", type: "thinking", content: "legacy private content must not render" },
      { id: "text-h0", type: "text", content: "A partial answer with a failed search." },
      { id: "output-h0", type: "output", content: "", output: { state: "partial", label: "Output partial" } },
    ]
    await page.route("**/api/**", async route => {
      const path = new URL(route.request().url()).pathname
      let body: unknown = [], status = 200
      if (path === "/api/auth/session") body = { user: { id: "chat-h0-user", name: "Chat reader", email: "chat-h0@example.test" }, expires: "2099-01-01T00:00:00Z" }
      else if (path === "/api/v1/workspaces") body = [{ id: "chat-h0-ws", slug: "chat-h0", name: "Chat fixture", currentUserRole: "OWNER", currentUserAccessMode: "trusted" }]
      else if (path === "/api/v1/agents" || path === "/api/v1/agents/chat-h0-agent") {
        const agent = { id: "chat-h0-agent", name: "Jamie", slug: "_", status: "IDLE", crew_id: "chat-h0-crew", agent_role: "AGENT", current_user_can_chat: true }
        body = path.endsWith("/agents") ? [agent] : agent
      } else if (path === "/api/v1/crews") body = [{ id: "chat-h0-crew", name: "Chat fixture", slug: "chat-h0-crew" }]
      else if (path.endsWith("/chats")) body = [{ id: "chat-h0", title: "Activity fixture", status: "IDLE", mode: "CHAT", origin: "UI", created_by: "chat-h0-user", visibility: "private", message_count: 1, started_at: "2026-10-18T08:00:00Z" }]
      else if (path.endsWith("/execution-profile")) body = { mode: "trusted", audience: "private" }
      else if (path === "/api/v1/chats/chat-h0/messages") body = { messages: [{ id: "turn-h0", run_id: "run-h0", role: "assistant", content: "A partial answer with a failed search.", parts: parts.filter(part => part.id !== "legacy-h0").map((part, index) => ({ ...part, run_id: "run-h0", turn_id: "turn-h0", first_seq: index + 1, last_seq: index + 1 })), checkpoint, ts: "2026-10-18T08:00:00Z" }, { id: "legacy-message-h0", role: "assistant", content: "", parts: [{ type: "thinking", content: "legacy private content must not render" }], ts: "2026-10-18T08:00:01Z" }] }
      else if (path.endsWith("/conversations")) body = { conversations: [], next_offset: null }
      else if (path === "/api/v1/me/preferences") body = {}
      else if (path === "/api/v1/ws-token") { status = 404; body = {} }
      await route.fulfill({ status, contentType: "application/json", body: JSON.stringify(body) })
    })
    await page.goto("/chat/_?session=chat-h0")
    for (const reload of [false, true]) {
      if (reload) await page.reload()
      await expect(page.getByText("A partial answer with a failed search.", { exact: true })).toHaveCount(1)
      await expect(page.getByText("Output partial", { exact: true })).toBeVisible()
      await expect(page.getByText("legacy private content must not render")).toHaveCount(0)
      await expect(page.getByText("Thought for a few seconds")).toHaveCount(0)
      const activity = page.locator('[data-turn-id="turn-h0"]').getByTestId("v5-activity")
      await activity.getByRole("button", { name: /Used Search · 3 steps Show steps/ }).click()
      const steps = activity.getByRole("list", { name: "Steps" })
      await expect(steps.getByRole("listitem")).toHaveCount(3)
      await steps.getByRole("button", { name: /Thought for 2 seconds/ }).click()
      await expect(steps.getByText("Checked the public sources", { exact: true })).toBeVisible()
      await expect(steps.getByRole("button", { name: /Search.*failed/i })).toBeVisible()
      const legacy = page.locator('[data-turn-id="legacy-message-h0"]').getByTestId("v5-activity")
      await legacy.getByRole("button", { name: /Thought · 1 step Show steps/ }).click()
      await expect(legacy.getByRole("listitem")).toHaveCount(1)
      await expect(legacy.getByRole("button", { name: "Thought", exact: true })).toBeDisabled()
      await expect(page.getByText("legacy private content must not render")).toHaveCount(0)
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth + 1)).toBe(true)
    }
  })
}

// #5132: Artifacts and old Pages links use the same ID-free catalog request.
// Shared versions are opt-in. The original action grants stay unchanged.
const EXPECTED_CATALOG = {
  requests: ["GET /api/v1/workspaces/ws-a/restricted-pages?include_shared=true"],
  items: ["Brief — Archive", "Brief — Publish", "Launch plan — Notify"],
}
// Shaped like real IDs: such an address is never asked about as a short one.
const RESTRICTED_CATALOG = [
  { id: "cbrief00000000000000001", slug: "brief", name: "Brief", publication: 3, actions: [
    { intent_hash: "i1", panel_id: "p", id: "publish", label: "Publish", inputs: [] },
    { intent_hash: "i2", panel_id: "p", id: "archive", label: "Archive", inputs: [] },
  ] },
  { id: "claunch0000000000000002", slug: "launch", name: "Launch plan", actions: [{ intent_hash: "i3", panel_id: "q", id: "notify", label: "Notify", inputs: [] }] },
  { id: "csilent0000000000000003", slug: "silent", name: "Silent draft", actions: [] },
]
async function installRestrictedArtifactCatalog(page: Page, includePin = false) {
  const forbidden: string[] = []
  const seen = new Set<string>()
  await page.route("**/api/**", async (route) => {
    const request = route.request()
    const { pathname: path, search } = new URL(request.url())
    const key = `${request.method()} ${path}`
    if (!ALLOWED.some((re) => re.test(key))) {
      forbidden.push(key)
      return route.fulfill({ status: 404, contentType: "application/json", body: JSON.stringify({ error: "Resource not found" }) })
    }
    if (path.startsWith("/api/v1/workspaces/")) seen.add(key + search)
    let body: unknown = []
    if (path === "/api/auth/session") body = { user: { id: "u-r", name: "Rita", email: "rita@example.test" }, expires: "2099-01-01T00:00:00Z" }
    else if (path === "/api/auth/csrf") body = { csrfToken: "t" }
    else if (path === "/api/v1/workspaces") body = ROWS
    else if (path === "/api/v1/workspaces/ws-a/restricted-pages") {
      body = includePin && search === "?include_shared=true"
        ? [...RESTRICTED_CATALOG, { id: "cdesign0000000000000004", slug: "design", name: "Brand guide", shared_version: 2, actions: [] }]
        : RESTRICTED_CATALOG
    }
    // No short address opens anything for this member. The server says so in one way for every reason.
    else if (path.startsWith("/api/v1/artifact-addresses/")) return route.fulfill({ status: 404, contentType: "application/json", body: JSON.stringify({ error: "artifact not found" }) })
    await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(body) })
  })
  return { forbidden, seen, main: page.locator("main, [data-slot=content-column]").first() }
}

test("restricted member's Artifacts lists the shared version without fetching its content", async ({ page }) => {
  const { forbidden, seen } = await installRestrictedArtifactCatalog(page, true)
  await page.goto("/artifacts?workspace_id=ws-a")
  const home = page.getByRole("region", { name: "Shared with me" })
  await expect(home.getByRole("link", { name: /Brand guide.*Read only.*Version 2/ })).toHaveAttribute("href", "/artifacts/cdesign0000000000000004?workspace_id=ws-a")
  await expect(home.getByRole("link")).toHaveCount(1)
  await expect(page.getByRole("region", { name: /Available actions/ }).getByRole("link")).toHaveCount(2)
  await expect(page.getByText("Silent draft")).toHaveCount(0)
  expect([...seen]).toEqual(EXPECTED_CATALOG.requests)
  expect(forbidden).toEqual([])
})

test("restricted member's Artifacts shows exactly their old Pages catalog and authorized links", async ({ page }) => {
  await page.clock.install()
  const { forbidden, seen, main } = await installRestrictedArtifactCatalog(page)

  // The catalog home: the same artifacts, each opening the same actions.
  await page.goto("/artifacts?workspace_id=ws-a")
  const home = page.getByRole("region", { name: /Shared with you/ })
  await expect(home.getByRole("link")).toHaveCount(2)
  await expect(page.getByText("Silent draft")).toHaveCount(0)
  await expect(main).not.toContainText(/\bPages?\b/)
  const items: string[] = []
  for (const name of ["Brief", "Launch plan"]) {
    await page.goto("/artifacts?workspace_id=ws-a")
    await page.getByRole("region", { name: /Shared with you/ }).getByRole("link", { name: new RegExp(name) }).click()
    const select = page.getByRole("combobox", { name: "Action" })
    await expect(select).toBeVisible()
    for (const label of await select.locator("option:not([value=''])").allTextContents()) items.push(`${name} — ${label}`)
  }
  expect(items.sort()).toEqual(EXPECTED_CATALOG.items)

  // Old links move to the matching /artifacts address and show it.
  for (const [link, landing] of [
    ["/pages?workspace_id=ws-a", "/artifacts?workspace_id=ws-a"],
    ["/pages/brief?workspace_id=ws-a", "/artifacts?workspace_id=ws-a&item=brief"],
    ["/pages/brief?artifact=1&version=2&workspace_id=ws-a", "/artifacts?workspace_id=ws-a&item=brief"],
    ["/pages/%40cbrief00000000000000001?workspace_id=ws-a", "/artifacts/cbrief00000000000000001?workspace_id=ws-a"],
    ["/pages?ref=cbrief00000000000000001&workspace_id=ws-a", "/artifacts/cbrief00000000000000001?workspace_id=ws-a"],
    ["/pages/craft/editor?page_id=cbrief00000000000000001&workspace_id=ws-a", "/artifacts/cbrief00000000000000001?workspace_id=ws-a"],
  ]) {
    await page.goto(link)
    await expect.poll(() => { const url = new URL(page.url()); return url.pathname + url.search }, { message: link }).toBe(landing)
  }
  await page.goto("/pages/brief?workspace_id=ws-a")
  await expect(page.getByRole("heading", { name: "Brief" })).toBeVisible()
  await expect(page.getByRole("combobox", { name: "Action" }).locator("option:not([value=''])")).toHaveText(["Publish", "Archive"])
  await expect(page.getByText("Launch plan")).toHaveCount(0)

  // #5135: a granted artifact's own ID address opens the same actions as its slug link.
  for (const link of ["/artifacts/cbrief00000000000000001?workspace_id=ws-a", "/pages/%40cbrief00000000000000001?workspace_id=ws-a", "/pages/craft/editor?page_id=cbrief00000000000000001&workspace_id=ws-a"]) {
    await page.goto(link)
    await expect(page.getByRole("heading", { name: "Brief" }), link).toBeVisible()
    await expect(page.getByRole("combobox", { name: "Action" }).locator("option:not([value=''])")).toHaveText(["Publish", "Archive"])
    await expect(page.getByText("This artifact isn’t part of your access")).toHaveCount(0)
    await expect(page.getByText("Launch plan")).toHaveCount(0)
  }

  await page.clock.runFor(500)
  expect([...seen].sort()).toEqual(EXPECTED_CATALOG.requests)
  expect(forbidden).toEqual([])
})

test("restricted member's Artifacts hides ungranted items and preserves the sidebar link", async ({ page }) => {
  const { forbidden, seen, main } = await installRestrictedArtifactCatalog(page)

  const requests: string[] = []
  // Keep the listener for the entire test. A late request from an
  // earlier link must still fail the scenario after the next navigation.
  page.on("request", request => {
    const { pathname, search } = new URL(request.url())
    if (pathname.startsWith("/api/")) requests.push(`${request.method()} ${pathname}${search}`)
  })

  // Prime the same browser with granted titles before following denied links.
  await page.goto("/artifacts?workspace_id=ws-a")
  const shared = page.getByRole("region", { name: /Shared with you/ })
  await expect(shared.getByRole("link", { name: /Launch plan/ })).toBeVisible()
  await shared.getByRole("link", { name: /Brief/ }).click()
  await expect(page.getByRole("heading", { name: "Brief" })).toBeVisible()

  // Anything not granted: the gate, never the address's or another artifact's name.
  for (const link of ["/pages/secret-plan?workspace_id=ws-a", "/artifacts?item=secret-plan&workspace_id=ws-a", "/artifacts/csecret0000000000000005?workspace_id=ws-a", "/pages/%40csecret0000000000000005?workspace_id=ws-a", "/pages/craft/editor?page_id=csecret0000000000000005&workspace_id=ws-a"]) {
    await page.goto(link)
    await expect(page.getByRole("heading", { name: "This artifact isn’t part of your access" })).toBeVisible()
    await expect(page.getByRole("link", { name: "Go to Artifacts" })).toHaveAttribute("href", "/artifacts?workspace_id=ws-a")
    for (const secret of ["secret-plan", "csecret0000000000000005", "Brief", "Launch plan", "Silent draft"]) await expect(main, link).not.toContainText(secret)
  }

  // No existence oracle: a never-granted, a nonexistent, a deleted and an
  // action-less ID render the same gate after the same ID-free catalog read.
  const gates: string[] = []
  const ids = ["csecret0000000000000005", "cnever00000000000000006", "cdeleted000000000000007", "csilent0000000000000003"]
  const names = ["secret-plan", "never-existed"]
  const visitGate = async (address: string, expected: string, status: number) => {
    const [response] = await Promise.all([
      page.waitForResponse(r => {
        const { pathname, search } = new URL(r.url())
        return `${r.request().method()} ${pathname}${search}` === expected
      }),
      page.goto(`/artifacts/${address}?workspace_id=ws-a`),
    ])
    expect(response.status()).toBe(status)
    await response.json()
    await expect(page.getByRole("heading", { name: "This artifact isn’t part of your access" })).toBeVisible()
    // Observe real network activity after rendering, including follow-up
    // requests that advancing the browser timer cannot deliver.
    await page.waitForTimeout(300)
    gates.push(await main.innerHTML())
  }
  for (const id of ids) {
    const start = requests.length
    await visitGate(id, EXPECTED_CATALOG.requests[0], 200)
    const sent = requests.slice(start).filter(key => key.includes(" /api/v1/workspaces/"))
    expect([...new Set(sent)], id).toEqual(EXPECTED_CATALOG.requests)
  }
  // A name may be a short address. Only its resolution endpoint may receive it.
  for (const name of names) {
    await visitGate(name, `GET /api/v1/artifact-addresses/${name}`, 404)
  }
  for (const gate of gates) expect(gate).toBe(gates[0])

  expect([...seen].sort()).toEqual(EXPECTED_CATALOG.requests)

  // The sidebar's Artifacts row is /artifacts, never /pages.
  await page.goto("/routines")
  const rows = page.getByRole("link", { name: "Artifacts", exact: true })
  await expect(rows.first()).toBeVisible()
  for (const link of await rows.all()) await expect(link).toHaveAttribute("href", "/artifacts")
  for (const id of ids) expect(requests.filter(key => key.includes(id)), id).toEqual([])
  for (const name of names) {
    const asked = requests.filter(key => key.includes(name))
    expect([...new Set(asked)]).toEqual([`GET /api/v1/artifact-addresses/${name}`])
  }
  expect(forbidden).toEqual([])
})
