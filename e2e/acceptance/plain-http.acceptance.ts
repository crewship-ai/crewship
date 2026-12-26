import { expect, test, type Locator } from "@playwright/test"

// Chromium trusts localhost and loopback IPs even over HTTP. Resolve a reserved
// name inside this browser only, keeping the real server, cookies and login.
const host = "crewship.test"
test.use({
  launchOptions: { args: [`--host-resolver-rules=MAP ${host} 127.0.0.1`, `--proxy-bypass-list=${host}`] },
  storageState: { cookies: [], origins: [] },
})

test("plain HTTP browser contract", async ({ page, baseURL }) => {
  // Five page loads share this limit; a busy CI runner needs more than the default 30 seconds.
  test.setTimeout(90_000)
  const url = new URL(baseURL!)
  expect(url.protocol).toBe("http:")
  expect(["localhost", "127.0.0.1"]).toContain(url.hostname)
  url.hostname = host
  const { E2E_EMAIL, E2E_PASSWORD } = process.env
  if (!E2E_EMAIL || !E2E_PASSWORD) throw new Error("Missing browser fixture credentials")

  const errors: string[] = []
  page.on("pageerror", error => errors.push(error.message))
  const errorScreen = page.getByText(/hit an error|Crewship couldn’t start this page|Application error: a client-side exception/i)
  const checkPage = async (content: Locator) => {
    await expect(content.or(errorScreen).first()).toBeVisible({ timeout: 20_000 })
    expect(new URL(page.url()).origin).toBe(url.origin)
    expect(await page.evaluate(() => window.isSecureContext)).toBe(false)
    expect(errors).toEqual([])
    expect(await errorScreen.allTextContents()).toEqual([])
    await expect(content).toBeVisible()
  }

  await page.goto(url.origin + "/login?redirect=/crews")
  const email = page.getByLabel("Email", { exact: true })
  await checkPage(email)
  await email.fill(E2E_EMAIL)
  await page.getByLabel("Password", { exact: true }).fill(E2E_PASSWORD)
  await page.getByRole("button", { name: "Sign in", exact: true }).click()
  await checkPage(page.getByTestId("crews-root-list"))

  await page.goto(url.origin + "/")
  await checkPage(page.getByTestId("dashboard-kpis"))

  await page.goto(url.origin + "/issues")
  await checkPage(page.getByRole("button", { name: /new issue/i }).first())

  await page.goto(url.origin + "/chat")
  await checkPage(page.getByRole("navigation", { name: "Conversations" }))
})
