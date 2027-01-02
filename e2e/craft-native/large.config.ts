import { defineConfig } from "@playwright/test"

export default defineConfig({
  testMatch: "large.acceptance.ts",
  workers: 1,
  timeout: 15 * 60_000,
  expect: { timeout: 180_000 },
  reporter: "list",
  outputDir: "../../test-results/gridcraft-large",
  use: {
    channel: process.platform === "darwin" ? "chrome" : "chromium",
    headless: false,
    actionTimeout: 180_000,
    navigationTimeout: 180_000,
    trace: "off",
  },
})
