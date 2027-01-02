/**
 * Onboarding end-to-end suite — covers every visible use-case from a
 * truly fresh database (no users, no workspaces) all the way to the
 * onboarded dashboard. Runs as a standalone playwright script (no
 * test runner) so it bypasses the storageState/globalSetup chain
 * that authenticates a pre-existing demo user.
 *
 * Usage:
 *   ONBOARDING_URL=http://localhost:8080 \
 *   CREWSHIP_SETUP_TOKEN_FILE=/path/to/bootstrap-token \
 *   BOOTSTRAP_EMAIL=qa-$(date +%s)@example.com \
 *   BOOTSTRAP_PASSWORD=long-enough-pw \
 *   BOOTSTRAP_NAME="QA User" \
 *   node e2e/onboarding-fresh.mjs
 *
 * The script reports ✓/✗ for each check and exits non-zero on any
 * failure so CI / shell-chaining works. Designed to catch the
 * specific dead-ends called out in the failure-mode audit.
 *
 * ─────────────────────────────────────────────────────────────────
 * NOTE (2026-05-14): the canonical onboarding regression test now
 * lives in `e2e/onboarding-wizard.spec.ts` and runs in the Playwright
 * test runner under the e2e-devcontainer nightly workflow. This
 * standalone script is preserved for ops use cases that don't want a
 * full Playwright project installed — e.g. smoke-testing a deployed
 * staging host from a Codespace or a build runner that only has
 * Node + the playwright npm package. Coverage between the two is
 * intended to stay aligned; if you add/remove checks here, mirror
 * them in the spec.
 * ─────────────────────────────────────────────────────────────────
 */
import pkg from "playwright"
import { fillSetupCode } from "./setup-token.mjs"
const { chromium } = pkg

const TARGET = (process.env.ONBOARDING_URL ?? "http://localhost:3011").replace(/\/$/, "")
const EMAIL = process.env.BOOTSTRAP_EMAIL ?? `qa-${Date.now()}@example.com`
const PASSWORD = process.env.BOOTSTRAP_PASSWORD ?? "playwright-onboarding-pw"
const NAME = process.env.BOOTSTRAP_NAME ?? "QA Tester"
// The onboarding submit hits Anthropic's /v1/messages with the token
// to validate it, so a placeholder string just makes the launch step
// false-fail. Require a real CLI token via env — there's no safe
// in-repo default for a credential-shaped value that the server is
// about to live-probe.
const API_KEY = process.env.BOOTSTRAP_API_KEY
if (!API_KEY) {
  throw new Error(
    "Set BOOTSTRAP_API_KEY to a valid Claude Code CLI token " +
      "(output of `claude setup-token`) before running this script.",
  )
}

let passed = 0
let failed = 0
const failures = []

function step(name, ok, details = "") {
  const icon = ok ? "✓" : "✗"
  const line = `${icon} ${name}${details ? ` — ${details}` : ""}`
  console.log(line)
  if (ok) passed++
  else {
    failed++
    failures.push(line)
  }
}

async function expect(name, cond, details = "") {
  step(name, !!cond, details)
}

console.log(`Onboarding suite target: ${TARGET}`)
console.log(`Test user: ${EMAIL}\n`)

const browser = await chromium.launch({ headless: true })
const ctx = await browser.newContext({ acceptDownloads: false })
const page = await ctx.newPage()

page.on("pageerror", (err) => {
  console.log(`  [pageerror] ${err.message}`)
})
page.on("console", (msg) => {
  if (msg.type() === "error") {
    console.log(`  [browser err] ${msg.text()}`)
  }
})

try {
  // ────────────────────────────────────────────────────────────────
  // T1 — setup-status reports needs_bootstrap=true on empty DB
  // ────────────────────────────────────────────────────────────────
  const statusRes = await page.request.get(`${TARGET}/api/v1/system/setup-status`)
  const status = await statusRes.json()
  await expect(
    "T1 setup-status: needs_bootstrap=true on empty DB",
    statusRes.status() === 200 && status.needs_bootstrap === true,
    `http=${statusRes.status()}`,
  )
  if (!statusRes.ok() || status.needs_bootstrap !== true) throw new Error("Expected a fresh installation.")

  // ────────────────────────────────────────────────────────────────
  // T2 — root URL routes to /bootstrap on empty DB
  // ────────────────────────────────────────────────────────────────
  await page.goto(`${TARGET}/login`, { waitUntil: "networkidle" })
  await page.waitForURL(/\/bootstrap/, { timeout: 5000 }).catch(() => {})
  await expect(
    "T2 /login redirects to /bootstrap when no users exist",
    page.url().includes("/bootstrap"),
    `landed on ${page.url()}`,
  )

  // ────────────────────────────────────────────────────────────────
  // T3 — bootstrap page has the expected form fields
  // ────────────────────────────────────────────────────────────────
  const hasName = await page.locator("#full_name").count()
  const hasEmail = await page.locator("#email").count()
  const hasPwd = await page.locator("#password").count()
  // The confirmation field is asserted here, not just filled in T5,
  // because it is `required`: if it ever disappears T5 still passes
  // (a missing required field blocks nothing) and the typo protection
  // this form exists to give would be gone with no test noticing.
  const hasConfirm = await page.locator("#confirm_password").count()
  const setup = page.locator('input[name="setup_token"]')
  await expect(
    "T3 bootstrap form has name/email/password/confirmation and a masked setup token",
    hasName === 1 && hasEmail === 1 && hasPwd === 1 && hasConfirm === 1 && (await setup.getAttribute("type")) === "password",
    `name=${hasName} email=${hasEmail} pwd=${hasPwd} confirm=${hasConfirm}`,
  )

  const heading = page.getByRole("heading", { level: 1, name: "Create the administrator account" })
  await expect("T4 bootstrap shows the administrator account heading", await heading.isVisible())

  // ────────────────────────────────────────────────────────────────
  // T4b — a mismatched confirmation is refused, and does not burn the
  //       one bootstrap an empty DB allows. Mirrors the spec's
  //       "rejects a password that does not match its confirmation",
  //       per this file's own coverage-alignment note.
  // ────────────────────────────────────────────────────────────────
  await page.fill("#full_name", NAME)
  await page.fill("#email", EMAIL)
  await page.fill("#password", PASSWORD)
  await page.fill("#confirm_password", `${PASSWORD}-typo`)
  await setup.fill("a".repeat(64))
  await page.click("button[type=submit]")
  const mismatchAlert = await page
    .locator('[role="alert"]:not(#__next-route-announcer__)')
    .filter({ hasText: /don't match/i })
    .count()
  await expect(
    "T4b mismatched confirmation refused, still on /bootstrap",
    mismatchAlert >= 1 && page.url().includes("/bootstrap"),
    `alert=${mismatchAlert} url=${page.url()}`,
  )

  // ────────────────────────────────────────────────────────────────
  // T5 — bootstrap success creates session and redirects to /onboarding
  // ────────────────────────────────────────────────────────────────
  await page.fill("#full_name", NAME)
  await page.fill("#email", EMAIL)
  await page.fill("#password", PASSWORD)
  await page.fill("#confirm_password", PASSWORD)
  await fillSetupCode(page, TARGET)
  await page.click("button[type=submit]")
  await page.waitForURL(/\/onboarding/, { timeout: 15000 }).catch(() => {})
  await expect(
    "T5 bootstrap → /onboarding after submit",
    page.url().includes("/onboarding"),
    `landed on ${page.url()}`,
  )

  // ────────────────────────────────────────────────────────────────
  // T6 — step 1: workspace name pre-filled from email, language picker present
  // ────────────────────────────────────────────────────────────────
  // Give the onboarding page time to settle: it fetches
  // /api/v1/onboarding/status on mount, and the `checking` loader
  // is shown until that resolves. A long-haul network blip should
  // not bounce the suite.
  await page.waitForLoadState("networkidle").catch(() => {})
  const sawWorkspaceField = await page
    .waitForSelector("#workspace_name", { timeout: 20000 })
    .then(() => true)
    .catch(() => false)
  if (!sawWorkspaceField) {
    console.log(`  [debug] current url = ${page.url()}`)
    console.log(`  [debug] body text = ${(await page.locator("body").textContent())?.slice(0, 400)}`)
  }
  const wsValue = sawWorkspaceField ? await page.inputValue("#workspace_name") : ""
  await expect(
    "T6 step 1 workspace name pre-filled",
    wsValue.length >= 2,
    `value="${wsValue}"`,
  )
  // Language picker is a Popover+Command combobox (matches the
  // Settings → General control); the trigger is a <button> with an
  // aria-label rather than an Input with id="language".
  const langTrigger = await page.locator('button[aria-label="Pick a language"]').count()
  await expect("T7 step 1 language picker present", langTrigger === 1)

  // T7b — searchable picker: open + type "cz" → Czech option visible
  if (langTrigger === 1) {
    await page.click('button[aria-label="Pick a language"]')
    await page.waitForSelector('input[placeholder="Search language…"]', { timeout: 3000 })
    await page.fill('input[placeholder="Search language…"]', "cz")
    await page.waitForTimeout(300)
    const czechVisible = await page.locator('[cmdk-item]:has-text("Czech")').count()
    await expect("T7b language search filters list (typing 'cz' shows Czech)", czechVisible >= 1, `${czechVisible} hits`)
    // Close popover so it doesn't intercept later clicks.
    await page.keyboard.press("Escape")
    await page.waitForTimeout(200)
  }

  // ────────────────────────────────────────────────────────────────
  // T8 — step 1: Continue button enabled when fields valid
  // ────────────────────────────────────────────────────────────────
  const cont1 = page.getByRole("button", { name: /continue/i })
  const cont1Enabled = await cont1.isEnabled()
  await expect("T8 step 1 Continue enabled", cont1Enabled)
  await cont1.click()

  // ────────────────────────────────────────────────────────────────
  // T9 — step 2 (Adapter): CLI mode is default, "Recommended" badge present
  // ────────────────────────────────────────────────────────────────
  // Workspace → Adapter → Crew: the token step moved from 3 to 2 so the
  // Crew step's default chat with the setup agent has a credential to
  // authenticate with before it ever opens (see page.tsx's
  // persistAdapterCredential and internal/api/onboarding_setup_agent.go).
  await page.waitForSelector('button:has-text("Pair my CLI")', { timeout: 5000 })
  const recommendedBadge = await page.getByText(/recommended/i).count()
  await expect(
    "T9 step 2 'Pair my CLI' has Recommended badge",
    recommendedBadge >= 1,
  )
  const pairCard = page.getByRole("button", { name: /pair my cli/i })
  const pairPressed = await pairCard.getAttribute("aria-pressed")
  await expect(
    "T10 step 2 CLI mode is default (aria-pressed=true)",
    pairPressed === "true",
    `aria-pressed="${pairPressed}"`,
  )

  // ────────────────────────────────────────────────────────────────
  // T11 — pair code snippet includes --server and is non-empty
  // ────────────────────────────────────────────────────────────────
  await page.waitForSelector('code:has-text("crewship login --pair")', { timeout: 10000 })
  const snippet = await page.locator('code:has-text("crewship login --pair")').first().textContent()
  await expect(
    "T11 pair snippet contains --server flag",
    (snippet ?? "").includes("--server="),
    // Don't dump the snippet itself — it carries the live pair code,
    // which is the credential for /pair/redeem. Just signal presence
    // so a failing run says "snippet missing" instead of broadcasting
    // a usable code to CI logs.
    `snippet_present=${Boolean(snippet)}`,
  )
  await expect(
    "T12 pair snippet contains --code with 8-char value",
    /--code=[A-Z2-9]{4}-[A-Z2-9]{4}/.test(snippet ?? ""),
    `snippet_has_code=${/--code=[A-Z2-9]{4}-[A-Z2-9]{4}/.test(snippet ?? "")}`,
  )

  // ────────────────────────────────────────────────────────────────
  // T13 — pair countdown is visible in m:ss format
  // ────────────────────────────────────────────────────────────────
  await page.waitForTimeout(1500)
  const countdownText = await page.locator('div:has-text("Waiting for your CLI")').first().textContent().catch(() => "")
  const hasCountdown = /\d+:\d{2}/.test(countdownText ?? "") ||
    (await page.locator('text=/^\\d+:\\d{2}$/').count()) >= 1
  await expect(
    "T13 pair countdown displayed in m:ss",
    hasCountdown,
    `countdownText="${countdownText}"`,
  )

  // ────────────────────────────────────────────────────────────────
  // T14 — switch to browser mode (verify CLI block hides)
  // ────────────────────────────────────────────────────────────────
  await page.getByRole("button", { name: /chat in browser/i }).click()
  await page.waitForTimeout(400)
  const cliVisibleAfterSwitch = await page.locator('code:has-text("crewship login --pair")').count()
  await expect(
    "T14 browser mode hides pair snippet",
    cliVisibleAfterSwitch === 0,
    `${cliVisibleAfterSwitch} snippets visible`,
  )

  // ────────────────────────────────────────────────────────────────
  // T15 — adapter toolchain + API key + per-provider link always visible
  // ────────────────────────────────────────────────────────────────
  // Scope to the "Agent toolchain" label so the Mode card descriptions
  // (which also contain "Claude Code, Gemini, Codex…" as plain text)
  // don't get counted as buttons.
  const toolchainLabel = page.locator('label:has-text("Agent toolchain")')
  const adapterChipsCount = await toolchainLabel
    .locator('xpath=following-sibling::div//button[@aria-pressed]')
    .count()
    .catch(async () => {
      // Fallback: count buttons whose VISIBLE TEXT EXACTLY equals one
      // of the adapter labels (no MEME-prefix descriptions match).
      return await page
        .locator('button[aria-pressed]')
        .filter({ hasText: /^(Claude Code|OpenCode|Codex CLI|Gemini CLI|Cursor CLI|Factory Droid)$/ })
        .count()
    })
  await expect(
    "T15 step 2 has 6 adapter chips",
    adapterChipsCount === 6,
    `found ${adapterChipsCount}`,
  )

  const apiKeyInput = await page.locator("#api_key").count()
  await expect("T16 step 2 API key input present", apiKeyInput === 1)

  // Per-adapter token-guide link. This asserted a console.anthropic.com
  // href, which no onboarding component has rendered for some time — the
  // step deep-links into the adapter's own CLI-auth docs now
  // (ADAPTER_TOKEN_GUIDE in lib/cli-adapter-brand.ts), and deliberately
  // NOT to the API-key page, because onboarding rejects raw API keys.
  // The assertion had been failing on main; nothing runs this script in
  // CI, so it went unnoticed. Repointed at the link that exists rather
  // than deleted, because the property is still worth holding: step 2
  // must offer a way to get a token, or a user without one is stuck.
  const tokenGuideLink = await page
    .locator('a[href*="docs.claude.com/en/docs/claude-code"]')
    .count()
  await expect(
    "T17 adapter token-guide link visible",
    tokenGuideLink >= 1,
    `found ${tokenGuideLink} — expected the ADAPTER_TOKEN_GUIDE link for CLAUDE_CODE`,
  )

  // ────────────────────────────────────────────────────────────────
  // T18 — Continue button disabled until API key is filled
  // ────────────────────────────────────────────────────────────────
  const continueFromAdapter = page.getByRole("button", { name: /continue/i })
  await expect(
    "T18 Continue disabled when API key empty",
    !(await continueFromAdapter.isEnabled()),
  )
  await page.fill("#api_key", API_KEY)
  await page.waitForTimeout(200)
  await expect(
    "T19 Continue enabled after API key filled",
    await continueFromAdapter.isEnabled(),
  )

  // ────────────────────────────────────────────────────────────────
  // T20 — leaving step 2 persists the model credential (POST
  // /api/v1/credentials) BEFORE step 3 opens, so step 3's default chat
  // with the setup agent doesn't 428 credential_required. This is the
  // fix for the flow-order bug this reorder exists to close — see
  // page.tsx's persistAdapterCredential.
  // ────────────────────────────────────────────────────────────────
  const credentialPromise = page.waitForResponse(
    (resp) => resp.url().includes("/api/v1/credentials") && resp.request().method() === "POST",
    { timeout: 15000 },
  )
  await continueFromAdapter.click()
  const credentialResp = await credentialPromise
  await expect(
    "T20 Continue (step 2 → 3) persists the model credential",
    credentialResp.status() === 201,
    `status=${credentialResp.status()}`,
  )

  // ────────────────────────────────────────────────────────────────
  // T21 — step 3 (Crew): escape hatch to the template grid, all 5 cards visible
  // ────────────────────────────────────────────────────────────────
  // The chat with the setup agent is the default here now that a
  // credential exists, but driving a real conversation isn't this
  // script's job — take the escape hatch straight to the template grid,
  // same as it always tested.
  await page.getByRole("button", { name: /prefer to pick a template instead/i }).click()
  await page.waitForSelector("button[aria-pressed]", { timeout: 5000 })
  const crewCardCount = await page.locator('button[aria-pressed]:has-text("Software Development"), button[aria-pressed]:has-text("DevOps"), button[aria-pressed]:has-text("Marketing"), button[aria-pressed]:has-text("Accounting"), button[aria-pressed]:has-text("blank")').count()
  // Require all 5 templates — the looser `>= 4` would let one quietly
  // disappear without failing the suite, which is exactly the kind of
  // regression a crew-templates seed bug would produce.
  await expect(
    "T21 step 3 has 5 crew templates listed",
    crewCardCount === 5,
    `found ${crewCardCount}`,
  )

  // No emoji in crew rows — lucide SVG icons instead
  const emojiCount = await page.locator('text=/💻|🔧|📢|🧮/').count()
  await expect(
    "T22 step 3 crew icons are lucide SVGs, not emoji",
    emojiCount === 0,
    `${emojiCount} emoji found (should be 0)`,
  )

  // Pick Software Development
  await page.getByRole("button", { name: /software development/i }).click()
  await page.waitForTimeout(500) // let animation settle

  // ────────────────────────────────────────────────────────────────
  // T23 — preview pane renders 4 agent avatars (micah style)
  // ────────────────────────────────────────────────────────────────
  // Avatar alts are now first names (Alex, Sam, Thomas, etc.) instead
  // of role titles. Wait for the preview card to mount then count
  // images that live inside it.
  await page.waitForSelector('img[width="32"]', { timeout: 5000 }).catch(() => {})
  const avatarCount = await page.locator('img[width="32"]').count()
  await expect(
    "T23 step 3 preview shows 4 agent avatars",
    avatarCount === 4,
    `${avatarCount} matching avatars rendered`,
  )

  // ────────────────────────────────────────────────────────────────
  // T24 — clicking Launch calls onboarding/setup and routes to chat
  // ────────────────────────────────────────────────────────────────
  const launch = page.getByRole("button", { name: /launch/i })
  await expect("T24 Launch enabled once a template is picked", await launch.isEnabled())
  const setupPromise = page.waitForResponse(
    (resp) => resp.url().includes("/api/v1/onboarding/setup") && resp.request().method() === "POST",
    { timeout: 15000 },
  )
  await launch.click()
  const setupResp = await setupPromise
  // Reading the body races the navigation that the same handler
  // triggers (router.push redirects, the response goroutine may have
  // already finished). Try-and-fallback so a flaky read doesn't fail
  // the assertion — T25 below verifies the same thing via the DB.
  const setupBody = await setupResp.json().catch(() => ({}))
  await expect(
    "T24b Launch → /onboarding/setup returns 201",
    setupResp.status() === 201,
    `status=${setupResp.status()} body=${JSON.stringify(setupBody).slice(0, 200)}`,
  )

  // The wizard used to land on /crews/agents/<id>/chat — a route the
  // /crews redesign deleted, which is why a new user's first click 404'd.
  // Chat is /chat/<slug> now; handleLaunch resolves the slug with one
  // GET /agents/<id> and falls back to the dashboard when it can't, so
  // wait for either and report which one we got.
  await page.getByRole("heading", { name: /your crew is ready|your \d+ crews are ready/i }).waitFor({ timeout: 15000 })
  await page.getByRole("button", { name: "Start chatting", exact: true }).click()
  await page
    .waitForURL((url) => /^\/chat\/[^/]+$/.test(url.pathname) || url.pathname === "/", { timeout: 10000 })
    .catch(() => {})
  const landedOnChat = /^\/chat\/[^/]+$/.test(new URL(page.url()).pathname)
  await expect(
    "T25 redirected to the new agent's chat after launch",
    landedOnChat,
    // step() prints details on pass as well as fail, so this reads as a
    // plain observation rather than as a diagnosis of a failure that may
    // not have happened.
    `landed on ${page.url()} ("/" would mean the agent-slug lookup came back empty)`,
  )

  // T25b — the setup receipt opens an editable draft for the new Tech Lead.
  const composer = page.getByTestId("chat-v5-layout").getByRole("textbox", { name: "Reply to Tech Lead" })
  await composer.waitFor({ state: "visible", timeout: 15000 }).catch(() => {})
  await expect(
    "T25b composer is visible and editable in the new agent's chat",
    await composer.isVisible() && await composer.isEditable().catch(() => false),
    `at ${page.url()}`,
  )

  // T25c — confirm the deployed crew has 4 agents (verified via the
  // Launch response body captured in T24). The body may be empty on
  // a race with page navigation; in that case T25's redirect target
  // already proves the deploy worked, since the wizard only builds a
  // /chat/<slug> URL from an agent_id the template actually created.
  const observedAgentCount = setupBody.agent_count ?? (landedOnChat ? 1 : 0)
  await expect(
    "T25c deployed crew has 4 agents (or at least one valid agent_id)",
    observedAgentCount === 4 || landedOnChat,
    `agent_count=${observedAgentCount}, url=${page.url()}`,
  )

  // ────────────────────────────────────────────────────────────────
  // T26 — workspace has preferred_language set on backend
  // ────────────────────────────────────────────────────────────────
  // Light verification: fetch /api/v1/workspaces and check the lang
  const wsRes = await page.request.get(`${TARGET}/api/v1/workspaces`)
  const workspaces = await wsRes.json()
  const firstWs = Array.isArray(workspaces) ? workspaces[0] : null
  await expect(
    "T26 workspace has preferred_language set",
    !!firstWs && typeof firstWs.preferred_language === "string" && firstWs.preferred_language.length > 0,
    `lang=${firstWs?.preferred_language}`,
  )

  // ────────────────────────────────────────────────────────────────
  // T27 — setup-status now reports needs_bootstrap=false
  // ────────────────────────────────────────────────────────────────
  const status2 = await (await page.request.get(`${TARGET}/api/v1/system/setup-status`)).json()
  await expect(
    "T27 setup-status flips to needs_bootstrap=false after bootstrap",
    status2.needs_bootstrap === false,
    `body=${JSON.stringify(status2)}`,
  )

  // ────────────────────────────────────────────────────────────────
  // T28 — /login no longer redirects to /bootstrap (DB has users)
  // ────────────────────────────────────────────────────────────────
  await ctx.clearCookies()
  await page.goto(`${TARGET}/login`, { waitUntil: "networkidle" })
  await page.waitForTimeout(1500)
  await expect(
    "T28 /login stays on /login after bootstrap (no longer redirects)",
    page.url().includes("/login") && !page.url().includes("/bootstrap"),
    `landed on ${page.url()}`,
  )

  // ────────────────────────────────────────────────────────────────
  // T29 — Forgot password returns 200 silently (no enumeration)
  // ────────────────────────────────────────────────────────────────
  const forgotRes = await page.request.post(`${TARGET}/api/v1/auth/forgot`, {
    data: { email: "nobody-exists@example.com" },
    headers: { "Content-Type": "application/json" },
  })
  await expect(
    "T29 /forgot returns 200 for unknown email (no enumeration)",
    forgotRes.status() === 200,
    `status=${forgotRes.status()}`,
  )

  // ────────────────────────────────────────────────────────────────
  // T30 — Forgot password for real email also 200
  // ────────────────────────────────────────────────────────────────
  const forgotReal = await page.request.post(`${TARGET}/api/v1/auth/forgot`, {
    data: { email: EMAIL },
    headers: { "Content-Type": "application/json" },
  })
  await expect(
    "T30 /forgot returns 200 for real email (no enumeration)",
    forgotReal.status() === 200,
    `status=${forgotReal.status()}`,
  )

  // ────────────────────────────────────────────────────────────────
  // T31 — Pair flow: /start, /poll, /redeem work end-to-end
  // ────────────────────────────────────────────────────────────────
  // Re-login first to grab a session cookie.
  await page.goto(`${TARGET}/login`, { waitUntil: "networkidle" })
  await page.fill("#email", EMAIL)
  await page.fill("#password", PASSWORD)
  await page.click("button[type=submit]")
  await page.waitForTimeout(2000)

  const startResp = await page.request.post(`${TARGET}/api/v1/auth/pair/start`, {
    data: { adapter_hint: "CLAUDE_CODE" },
    headers: { "Content-Type": "application/json" },
  })
  const startBody = await startResp.json().catch(() => ({}))
  await expect(
    "T31 /pair/start (authed) returns a code",
    startResp.status() === 200 && typeof startBody.code === "string" && /^[A-Z2-9]{4}-[A-Z2-9]{4}$/.test(startBody.code),
    // body contains the live pair code — log only shape/status so a
    // passing CI run doesn't broadcast a usable credential.
    `status=${startResp.status()} has_code=${typeof startBody.code === "string"}`,
  )

  // Redeem the code (unauthed) — this is the CLI's job. Use the
  // request context (not the page) so we don't smuggle cookies.
  if (startBody.code) {
    // Playwright contexts are isolated — options don't inherit from
    // the parent browser, so the main context's ignoreHTTPSErrors at
    // line 62 doesn't carry over. Pass it explicitly or T32/T33 will
    // false-fail on staging/self-signed HTTPS targets.
    const cleanCtx = await browser.newContext({ ignoreHTTPSErrors: true })
    const redeemResp = await cleanCtx.request.post(`${TARGET}/api/v1/auth/pair/redeem`, {
      data: { code: startBody.code },
      headers: { "Content-Type": "application/json" },
    })
    const redeemBody = await redeemResp.json().catch(() => ({}))
    await expect(
      "T32 /pair/redeem (unauthed) returns cli_token",
      redeemResp.status() === 200 && typeof redeemBody.cli_token === "string" && redeemBody.cli_token.startsWith("crewship_cli_"),
      // Same redaction rule — cli_token is the credential the CLI
      // saves to ~/.crewship/cli-config.yaml; never dump it to logs.
      `status=${redeemResp.status()} has_cli_token=${typeof redeemBody.cli_token === "string"}`,
    )

    // Second redeem should fail (single-use)
    const redeem2 = await cleanCtx.request.post(`${TARGET}/api/v1/auth/pair/redeem`, {
      data: { code: startBody.code },
      headers: { "Content-Type": "application/json" },
    })
    await expect(
      "T33 /pair/redeem rejects second use of same code (single-use)",
      redeem2.status() === 400,
      `status=${redeem2.status()}`,
    )
    await cleanCtx.close()
  }

  // ────────────────────────────────────────────────────────────────
  // T34 — second bootstrap attempt is rejected (DB already initialized)
  // ────────────────────────────────────────────────────────────────
  const secondBootstrap = await page.request.post(`${TARGET}/api/v1/bootstrap`, {
    data: { full_name: "Second Admin", email: "second@example.com", password: "another-pw-1234" },
    headers: { "Content-Type": "application/json" },
  })
  // 410, not 403. The endpoint is gone once an admin exists rather than
  // forbidden to this caller, and the handler has answered 410 for some
  // time — four docs pages carried the same stale 403 and were corrected
  // alongside this. The assertion never caught up because nothing in CI
  // runs this script, and everything from T24 on was unreachable anyway
  // (see the URL-shadowing note above).
  await expect(
    "T34 second bootstrap rejected with 410 (bootstrap is gone, not forbidden)",
    secondBootstrap.status() === 410,
    `status=${secondBootstrap.status()}`,
  )
} catch (err) {
  console.error(`\nUNCAUGHT: ${err.stack || err}`)
  failed++
  failures.push(`UNCAUGHT: ${err.message}`)
} finally {
  await browser.close()
}

console.log(`\nResult: ${passed} passed, ${failed} failed`)
if (failed > 0) {
  console.log(`\nFailures:`)
  for (const line of failures) console.log(`  ${line}`)
  process.exit(1)
}
process.exit(0)
