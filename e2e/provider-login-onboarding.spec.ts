import { test, expect, type Page } from "@playwright/test"

// The rail's mode menu: pin the panel open (the old cycling "Sidebar: hover"
// button landed on pinned from the default hover mode).
async function pinSidebar(page: Page) {
  await page.getByRole("button", { name: /^Sidebar: / }).click()
  await page.getByRole("menuitemradio", { name: /^Expanded/ }).click()
}

/** Opens a section of the open secret: a row of the panel, or a tab on a phone. */
async function openSection(page: Page, width: number, name: "Access" | "Settings") {
  if (width > 640) await page.getByTestId(`vault-level-${name.toLowerCase()}`).click()
  else await page.getByRole("tab", { name, exact: true }).click()
}

// GET /api/v1/credentials/{id}/access/me as the OWNER role sees it — the
// same states and reasons internal/api/access_me.go answers for an owner on
// a workspace-scoped row. The detail sheet gates every action on this
// response (#2669), so fixture tests must serve it or the actions render
// as if the server had failed.
function ownerAccess(credentialId: string) {
  const d = (state: "allowed" | "conditional" | "denied", reason: string) => ({ state, reason })
  return {
    credential_id: credentialId,
    actions: {
      read: d("allowed", "visible_metadata"),
      edit: d("allowed", "role"),
      manage_bindings: d("allowed", "role"),
      rotate: d("conditional", "runtime_preflight_required"),
      reveal: d("denied", "missing_capability"),
      delete: d("conditional", "runtime_preflight_required"),
      lower_sensitivity: d("allowed", "role"),
    },
  }
}

for (const role of ["MANAGER", "MEMBER", "VIEWER"]) {
  test(`${role} cannot open provider administration`, async ({ page }) => {
    let providerReads = 0
    await page.route("**/api/**", async (route) => {
      const url = new URL(route.request().url())
      let body: unknown = []
      if (url.pathname === "/api/auth/session") body = { user: { id: "ui-test", email: "ui@example.test" }, expires: "2099-01-01T00:00:00Z" }
      else if (url.pathname === "/api/v1/workspaces") body = [{ id: "ui-workspace", name: "Browser fixture", slug: "browser-fixture", currentUserRole: role }]
      else if (url.pathname.includes("/settings") || url.pathname.includes("/config") || url.pathname.includes("/health")) body = {}
      if (url.searchParams.get("kind") === "provider_login") providerReads++
      await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(body) })
    })
    await page.goto("/credentials?tab=providers")
    // Harbor 2 (vault Q01/Q02): the empty vault is "The vault is empty", and a
    // deep link to the providers space lands on Secrets with a note instead of
    // the provider administration.
    await expect(page.getByRole("heading", { name: "The vault is empty", exact: true })).toBeVisible()
    await expect(page.getByRole("note").filter({ hasText: "AI provider accounts are managed by owners and admins." })).toBeVisible()
    await expect(page.getByRole("button", { name: /^Add (AI )?provider$/ })).toHaveCount(0)
    await expect(page.getByRole("tab", { name: /Providers/ })).toHaveCount(0)
    await expect(page.getByRole("tab", { name: /^AI providers/ })).toHaveCount(0)
    expect(providerReads).toBe(0)
    if (role === "MANAGER") await expect(page.getByRole("button", { name: "Add secret", exact: true }).first()).toBeVisible()
  })
}

// Isolated UI acceptance: no real token, account creation or provider traffic.
// The real page and wizard render against an empty workspace API fixture.
for (const viewport of [{ width: 1280, height: 900 }, { width: 390, height: 844 }]) {
  test(`provider detail and metadata-only editing at ${viewport.width}px`, async ({ page }) => {
    await page.setViewportSize(viewport)
    const credential = { id: "fixture-provider", name: "Example ChatGPT", description: "Test account — no live credentials", type: "AI_CLI_TOKEN", provider: "OPENAI", scope: "WORKSPACE", status: "ACTIVE", crew_id: null, crew_ids: [], tags: [], created_at: "2026-09-01T00:00:00Z", updated_at: "2026-09-01T00:00:00Z", last_used_ips: [], agent_names: [], _count_agent_credentials: 0, security_level: 1,
      login: { mode: "subscription", provider: "OPENAI", plan: "plus", plan_label: "ChatGPT Plus", owner_user_id: "ui-test", owner_email: "ui@example.test", expires_at: "2026-09-08T16:47:22Z", refresh: { supported: false, status: "none", last_at: null, next_at: null, error: null }, quota: null, delivery: { kind: "file", target: ".codex/auth.json" }, pays_for: { agents: 0, crews: 0 } } }
    let patch: Record<string, unknown> | undefined
    await page.route("**/api/**", async (route) => {
      const path = new URL(route.request().url()).pathname
      let body: unknown = []
      if (path === "/api/auth/session") body = { user: { id: "ui-test", email: "ui@example.test" }, expires: "2099-01-01T00:00:00Z" }
      else if (path === "/api/v1/workspaces") body = [{ id: "ui-workspace", name: "Browser fixture", slug: "browser-fixture", currentUserRole: "OWNER" }]
      else if (path === "/api/v1/credentials") body = [credential]
      else if (path === "/api/v1/credentials/fixture-provider/access/me") body = ownerAccess("fixture-provider")
      else if (path === "/api/v1/credentials/fixture-provider" && route.request().method() === "PATCH") { patch = route.request().postDataJSON(); Object.assign(credential, patch); body = credential }
      else if (path.includes("/settings") || path.includes("/config") || path.includes("/health")) body = {}
      await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(body) })
    })
    await page.goto("/credentials?tab=providers")
    if (viewport.width > 640) await pinSidebar(page)
    await page.getByText("Example ChatGPT", { exact: true }).first().click()
    await expect(page.getByText("Connection health", { exact: true })).toBeVisible()
    await expect(page.getByRole("button", { name: /Rotate/ })).toHaveCount(0)
    // Harbor 2 (vault Q03): Re-login is "Sign in again" on the account page.
    await expect(page.getByRole("button", { name: "Sign in again", exact: true }).first()).toBeVisible()
    await expect(page.getByText("Delivered to the agent as", { exact: true })).not.toBeVisible()
    await page.getByText("Connection details", { exact: true }).click()
    await expect(page.getByText("Delivered to the agent as", { exact: true })).toBeVisible()
    await page.getByText("Connection details", { exact: true }).click()
    await page.waitForTimeout(600)
    await page.screenshot({ path: `/tmp/provider-detail-${viewport.width}.png` })
    // Harbor 2 (vault Q04): the Edit dialog became the Settings section with the
    // page's save bar. It still edits metadata only — no way to send a token.
    await openSection(page, viewport.width, "Settings")
    await expect(page.getByRole("checkbox", { name: "Replace the stored secret" })).toHaveCount(0)
    await expect(page.getByLabel(/token|value|api key/i)).toHaveCount(0)
    await page.getByLabel("Name", { exact: true }).fill("Work ChatGPT")
    await page.getByRole("region", { name: "Unsaved changes" }).getByRole("button", { name: "Save", exact: true }).click()
    await expect.poll(() => patch?.name).toBe("Work ChatGPT")
    await expect(page.getByRole("heading", { name: "Work ChatGPT", exact: true, level: 1 })).toBeVisible()
    expect(patch).not.toHaveProperty("value")
    expect(patch).not.toHaveProperty("provider")
    expect(patch).not.toHaveProperty("security_level")
    expect(patch).not.toHaveProperty("token_expires_at")
  })
  test(`provider-first onboarding and zero-account filters at ${viewport.width}px`, async ({ page }) => {
    await page.setViewportSize(viewport)
    await page.route("**/api/**", async (route) => {
      const path = new URL(route.request().url()).pathname
      let body: unknown = []
      if (path === "/api/auth/session") body = { user: { id: "ui-test", email: "ui@example.test" }, expires: "2099-01-01T00:00:00Z" }
      else if (path === "/api/v1/workspaces") body = [{ id: "ui-workspace", name: "Browser fixture", slug: "browser-fixture", currentUserRole: "OWNER" }]
      else if (path === "/api/v1/provider-logins/device") body = { device_id: "fixture-device", user_code: "TEST-CODE", verification_url: "https://auth.openai.com/device", interval_s: 30, expires_at: new Date(Date.now() + 600_000).toISOString() }
      else if (path === "/api/v1/provider-logins/device/fixture-device") body = { status: "pending" }
      else if (path.includes("/settings") || path.includes("/config") || path.includes("/health")) body = {}
      await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(body) })
    })
    await page.goto(viewport.width > 640 ? "/credentials" : "/credentials?tab=providers")
    if (viewport.width > 640) await pinSidebar(page)
    await expect(page.getByRole("button", { name: "Connect via OAuth", exact: true })).toHaveCount(0)
    await page.getByRole("button", { name: "Add secret", exact: true }).first().click()
    await expect(page.getByTestId("shape-grid").getByRole("button")).toHaveCount(6)
    await expect(page.getByRole("group", { name: "Choose AI provider" })).toHaveCount(0)
    await page.getByRole("button", { name: "Cancel", exact: true }).click()
    if (viewport.width > 640) {
      // Pin global navigation so its hover overlay cannot cover the vault rail.
      // Harbor 2 (vault V-PANEL): the rail's providers entry is the AI
      // providers space, counting connected accounts only.
      await expect(page.getByRole("tablist", { name: "Vault spaces" }).getByRole("tab", { name: /^AI providers\s*0$/ })).toBeVisible()
      // Since #2622 the rail lists only CONNECTED providers — an empty
      // workspace shows none, and the full catalog lives in Add provider
      // (asserted below). Zero-account rows with "N connected accounts"
      // labels must not come back.
      await expect(page.getByLabel(/connected accounts/)).toHaveCount(0)
    }
    await page.getByRole("button", { name: "Add AI provider", exact: true }).first().click()
    for (const product of ["Go", "Zen"]) {
      await page.getByRole("button", { name: new RegExp(`^OpenCode ${product}`) }).click()
      await expect(page.getByLabel("API key", { exact: true })).toBeVisible()
      await expect(page.getByRole("link", { name: /Get API key/ })).toHaveAttribute("href", "https://opencode.ai/auth")
      if (product === "Go") await expect(page.getByText(/Go has subscription usage limits/)).toBeVisible()
      else await expect(page.getByText(/Zen charges by usage/)).toBeVisible()
      await page.screenshot({ path: `/tmp/opencode-${product.toLowerCase()}-${viewport.width}.png` })
      await page.getByRole("button", { name: "Back", exact: true }).click()
    }
    await page.getByRole("button", { name: /^Z\.AI Coding Plan/ }).click()
    await expect(page.getByLabel("API key", { exact: true })).toBeVisible()
    await expect(page.getByRole("link", { name: /Get API key/ })).toHaveAttribute("href", "https://z.ai/manage-apikey/apikey-list")
    await expect(page.getByText(/not metered Z\.AI API credit/)).toBeVisible()
    await page.screenshot({ path: `/tmp/zai-coding-plan-${viewport.width}.png` })
    await page.getByRole("button", { name: "Back", exact: true }).click()
    await page.getByRole("button", { name: /^ChatGPT \/ OpenAI/ }).click()
    await expect(page.getByLabel("Provider", { exact: true })).toHaveCount(0)
    await expect(page.getByTestId("device-user-code")).toHaveText("TEST-CODE")
    await page.screenshot({ path: `/tmp/provider-guided-chatgpt-${viewport.width}.png` })
    await page.getByRole("button", { name: /Import from Codex CLI/ }).click()
    await expect(page.getByLabel(/Codex login \(auth.json\)/)).toBeVisible()
    await page.getByRole("button", { name: "Back", exact: true }).click()
    await page.getByRole("button", { name: /^Gemini \/ Google/ }).click()
    await expect(page.getByRole("link", { name: "Get API key" })).toHaveAttribute("href", "https://aistudio.google.com/apikey")
    await page.getByRole("button", { name: /^Import Gemini login/ }).click()
    await expect(page.getByLabel(/Gemini login/)).toBeVisible()
    await page.getByLabel(/Gemini login/).fill("fixture-only-not-a-token")
    await page.getByRole("button", { name: "Back", exact: true }).click()
    await page.getByRole("button", { name: /^Grok \/ xAI/ }).click()
    await page.getByRole("button", {name: "Change and clear value", exact: true}).click()
    await expect(page.getByLabel("API key", { exact: true })).toHaveValue("")
    await expect(page.getByRole("button", { name: /^Subscription/ })).toHaveCount(0)
    await expect(page.getByRole("button", { name: /Sign in with a code/ })).toHaveCount(0)
    await expect(page.getByRole("button", { name: "Continue", exact: true })).toBeVisible()
    await page.getByLabel("API key", { exact: true }).fill("fixture-xai-key")
    await expect(page.getByText("Name and labels · Grok / xAI", { exact: true })).toBeVisible()
    await page.screenshot({ path: `/tmp/provider-guided-grok-${viewport.width}.png` })
    await page.getByRole("button", { name: "Continue", exact: true }).click()
    // Harbor 2 (vault Q05): the third step is "Pays for" (was "How will you use it?").
    await expect(page.getByRole("dialog").getByRole("heading", { name: "Pays for", exact: true })).toBeVisible()
    await expect(page.getByRole("group", { name: "How closely Keeper guards it" })).toHaveCount(0)
    await expect(async () => {
      const box = await page.getByRole("dialog").boundingBox()
      expect(box).not.toBeNull()
      expect(box!.x).toBeGreaterThanOrEqual(-1)
      expect(box!.x + box!.width).toBeLessThanOrEqual(viewport.width + 1)
    }).toPass()
  })

  test(`credential metadata editing at ${viewport.width}px`, async ({ page }) => {
    await page.setViewportSize(viewport)
    const credential = { id: "fixture-secret", name: "Example certificate", description: "Browser fixture — not a real secret", type: "CERT", provider: "NONE", scope: "WORKSPACE", status: "ACTIVE", crew_id: null, crew_ids: [], tags: [], created_at: "2026-09-01T00:00:00Z", updated_at: "2026-09-01T00:00:00Z", last_used_ips: [], agent_names: ["Alex", "Jamie"], agent_ids: ["agent-alex", "agent-jamie"], _count_agent_credentials: 2, security_level: 3 }
    const fields = [{ key: "ca_pem", value: "old-public-fixture", is_secret: false }, { key: "key_pem", value: null, is_secret: true }]
    let patch: Record<string, unknown> | undefined
    await page.route("**/api/**", async (route) => {
      const url = new URL(route.request().url())
      const path = url.pathname
      let body: unknown = []
      if (path === "/api/auth/session") body = { user: { id: "ui-test", email: "ui@example.test" }, expires: "2099-01-01T00:00:00Z" }
      else if (path === "/api/v1/workspaces") body = [{ id: "ui-workspace", name: "Browser fixture", slug: "browser-fixture", currentUserRole: "OWNER" }]
      else if (path === "/api/v1/credentials") body = url.searchParams.has("kind") ? [] : [credential]
      else if (path === "/api/v1/credentials/fixture-secret/access/me") body = ownerAccess("fixture-secret")
      else if (path === "/api/v1/credentials/fixture-secret/fields") body = fields
      else if (path === "/api/v1/credentials/fixture-secret/fields/ca_pem" && route.request().method() === "PUT") {
        fields[0].value = route.request().postDataJSON().value
        body = fields[0]
      }
      else if (path === "/api/v1/credentials/fixture-secret" && route.request().method() === "PATCH") {
        patch = route.request().postDataJSON()
        Object.assign(credential, patch)
        body = credential
      }
      else if (path.includes("/settings") || path.includes("/config") || path.includes("/health")) body = {}
      await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(body) })
    })
    await page.goto("/credentials")
    if (viewport.width > 640) await pinSidebar(page)
    // The list in the page is the canonical one at every width. A row opens its
    // detail under it, and Open there opens the secret's page (Harbor 4).
    await page.getByRole("list", { name: "Secrets" }).getByRole("button", { name: /Example certificate/ }).click()
    await page.getByRole("region", { name: "Example certificate" }).getByRole("button", { name: "Open", exact: true }).click()
    await expect(page.getByTestId("connection-verification")).toContainText("Connection not verified")
    await expect(page.locator('[aria-label="Assigned agents"]')).toContainText("Alex")
    await expect(page.locator('[aria-label="Assigned agents"]')).toContainText("Jamie")
    // #2669 replaced the one-line role summary with the server's per-action
    // answers. Assert both the section and a decision that can only come from
    // the /access/me fixture flowing through. Harbor 2 (vault Q03) moved them
    // to the Access tab, next to the Keeper tier (the old "Access & security").
    await openSection(page, viewport.width, "Access")
    await expect(page.getByTestId("your-access")).toContainText("Your access")
    await expect(page.getByTestId("your-access")).toContainText("Edit: Allowed — Allowed by your workspace role")
    await expect(page.getByRole("radiogroup", { name: "Keeper tier" }).getByRole("radio", { name: "L3" })).toHaveAttribute("aria-checked", "true")
    await page.waitForTimeout(600)
    await page.screenshot({ path: `/tmp/credential-detail-${viewport.width}.png` })
    // Harbor 2 (vault Q04): the Edit dialog became the Settings tab. The value
    // is not editable there at all — Replace value is the one way to change
    // it — so no secret can travel with a metadata save.
    await openSection(page, viewport.width, "Settings")
    await expect(page.getByLabel(/^Replace certificate/)).toHaveCount(0)
    await expect(page.getByRole("checkbox", { name: "Replace the stored secret" })).toHaveCount(0)
    await page.getByLabel("Name", { exact: true }).fill("Renamed certificate")
    await page.getByLabel("Description", { exact: true }).fill("Metadata only")
    await page.getByRole("button", { name: "Edit CA chain (PEM)", exact: true }).click()
    await page.getByLabel("CA chain (PEM)", { exact: true }).fill("new-public-fixture\nsecond-line")
    await page.getByRole("button", { name: "Save CA chain (PEM)", exact: true }).click()
    await expect.poll(() => fields[0].value).toBe("new-public-fixture\nsecond-line")
    await page.getByRole("button", { name: "Edit Private key (PEM)", exact: true }).click()
    await expect(page.getByLabel("Private key (PEM)", { exact: true })).toHaveValue("")
    await page.getByRole("button", { name: "Cancel Private key (PEM)", exact: true }).click()
    const tags = page.getByLabel(/^Tags/)
    await tags.fill("Demo")
    await tags.press("Enter")
    await tags.fill("demo")
    await tags.press(",")
    await expect(page.getByRole("button", { name: "Remove tag demo" })).toHaveCount(1)
    await page.getByRole("button", { name: "Remove tag demo" }).click()
    await tags.fill("production")
    const save = page.getByRole("region", { name: "Unsaved changes" }).getByRole("button", { name: "Save", exact: true })
    await expect(save).toBeInViewport()
    await page.screenshot({ path: `/tmp/credentials-edit-${viewport.width}.png` })
    await save.click()
    await expect.poll(() => patch?.name).toBe("Renamed certificate")
    await expect(page.getByRole("heading", { name: "Renamed certificate", exact: true, level: 1 })).toBeVisible()
    // The saved tag, in the secret's header — the Settings field shows the
    // draft too, so the header is what proves the save came back.
    const head = page.locator("header").filter({ has: page.getByRole("heading", { name: "Renamed certificate", exact: true }) })
    await expect(head.getByText("production", { exact: true })).toBeVisible()
    expect(patch).not.toHaveProperty("value")
    // The old dialog re-sent the tier (3) so a metadata save could not reset
    // it; the save bar sends only what changed, so the tier is never touched.
    expect(patch).not.toHaveProperty("security_level")
    expect(patch?.tags).toEqual(["production"])
  })
}

for (const viewport of [{ width: 1280, height: 900 }, { width: 390, height: 844 }]) {
  test(`login secret uses shared design and keeps protection advanced at ${viewport.width}px`, async ({ page }) => {
    await page.setViewportSize(viewport)
    let saved: Record<string, unknown> | undefined
    await page.route("**/api/**", async (route) => {
      const path = new URL(route.request().url()).pathname
      let body: unknown = []
      if (path === "/api/auth/session") body = { user: { id: "ui-test", email: "ui@example.test" }, expires: "2099-01-01T00:00:00Z" }
      else if (path === "/api/v1/workspaces") body = [{ id: "ui-workspace", name: "Browser fixture", slug: "browser-fixture", currentUserRole: "OWNER" }]
      else if (path === "/api/v1/credentials" && route.request().method() === "POST") {
        saved = route.request().postDataJSON()
        body = { id: "new-fixture", ...saved }
      }
      else if (path.includes("/settings") || path.includes("/config") || path.includes("/health")) body = {}
      await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(body) })
    })
    await page.goto("/credentials")
    await page.getByRole("button", { name: "Add secret", exact: true }).first().click()
    // v67 Add secret step 1 (70e45768a): a card selects, Continue goes on.
    await page.getByRole("button", { name: /^Login/ }).click()
    await expect(page.getByRole("button", { name: /^Login/ })).toHaveAttribute("aria-pressed", "true")
    await page.getByRole("dialog").getByRole("button", { name: "Continue", exact: true }).click()
    await page.getByLabel("Name", { exact: true }).fill("support-login")
    await page.getByLabel("Username", { exact: true }).fill("support-bot")
    await page.getByLabel("Password", { exact: true }).fill("fixture-only-password")
    await expect(page.getByLabel("Account label", { exact: true })).not.toBeVisible()
    await page.screenshot({ path: `/tmp/credential-add-login-${viewport.width}.png` })
    await page.getByRole("button", { name: "Continue", exact: true }).click()
    await expect(page.getByRole("group", { name: "How closely Keeper guards it" })).not.toBeVisible()
    await page.locator("summary").filter({ hasText: /Access & security/ }).click()
    await expect(page.getByRole("group", { name: "How closely Keeper guards it" })).toBeVisible()
    const box = await page.getByRole("dialog").boundingBox()
    expect(box!.x).toBeGreaterThanOrEqual(-1)
    expect(box!.x + box!.width).toBeLessThanOrEqual(viewport.width + 1)
    await page.getByRole("button", { name: /^Save secret$/ }).click()
    await expect.poll(() => saved?.username).toBe("support-bot")
    expect(saved?.type).toBe("USERPASS")
    expect(saved?.provider).toBe("NONE")
    expect(saved?.value).toBe("fixture-only-password")
  })
}

for (const width of [1280, 390]) {
  test(`file upload and explicit agent assignment at ${width}px`, async ({ page }) => {
    await page.setViewportSize({width, height: 900})
    const writes: {path: string; body: Record<string, unknown>}[] = []
    await page.route("**/api/**", async (route) => {
      const request = route.request()
      const path = new URL(request.url()).pathname
      let body: unknown = []
      if (path === "/api/auth/session") body = {user:{id:"test-user",email:"ui@example.test"},expires:"2099-01-01T00:00:00Z"}
      else if (path === "/api/v1/workspaces") body = [{id:"test-workspace",name:"Fixture workspace",slug:"fixture",currentUserRole:"OWNER"}]
      else if (path === "/api/v1/agents") body = [{id:"agent-alex",name:"Alex"}]
      else if (path === "/api/v1/credentials/bindings") body = {bindings:[]}
      else if (path.includes("/settings") || path.includes("/config") || path.includes("/health")) body = {}
      if (request.method() === "POST" && path.startsWith("/api/v1/credentials")) {
        writes.push({path,body:request.postDataJSON()}); body = {id:"fixture-saved"}
      }
      await route.fulfill({status:200,contentType:"application/json",body:JSON.stringify(body)})
    })
    await page.goto("/credentials")
    await page.getByRole("button", {name:"Add secret",exact:true}).first().click()
    // v67 Add secret step 1 (70e45768a): the File card reads "File", and a
    // card selects; Continue goes on.
    await page.getByRole("button", {name:/^File A whole file/}).click()
    await expect(page.getByRole("button", {name:/^File A whole file/})).toHaveAttribute("aria-pressed", "true")
    await page.getByRole("dialog").getByRole("button", {name:"Continue",exact:true}).click()
    await page.getByLabel("Name",{exact:true}).fill("Deployment config")
    const contents = '{\r\n  "fixture": true\r\n}\r\n'
    await page.getByLabel("Choose credential file",{exact:true}).setInputFiles({name:"deployment.json",mimeType:"application/json",buffer:Buffer.from(contents)})
    await expect(page.getByText(/^deployment\.json/)).toBeVisible()
    await expect(page.getByRole("button",{name:"Replace file",exact:true})).toBeVisible()
    await page.getByRole("button",{name:"Continue",exact:true}).click()
    await page.getByRole("button",{name:"Assign now",exact:true}).click()
    await page.getByRole("checkbox",{name:"Alex",exact:true}).check()
    await page.getByLabel("Variable name",{exact:true}).fill("DEPLOYMENT_CONFIG")
    await page.screenshot({path:`/tmp/credential-entry-assignment-${width}.png`})
    await page.getByRole("button",{name:"Save & assign",exact:true}).click()
    await expect.poll(() => writes.length).toBe(3)
    expect(writes[0].body).toMatchObject({name:"Deployment config",value:contents,scope:"WORKSPACE",type:"GENERIC_SECRET"})
    expect(writes[0].body.crew_ids).toBeUndefined()
    expect(writes[1].body).toMatchObject({key:"filename",value:"deployment.json"})
    expect(writes[2].body).toMatchObject({scope:"AGENT",agent_id:"agent-alex",slot:"DEPLOYMENT_CONFIG"})
  })
}
