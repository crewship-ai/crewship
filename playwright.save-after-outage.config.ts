import { defineConfig } from "@playwright/test"
import { randomUUID } from "node:crypto"
import { tmpdir } from "node:os"
import { join } from "node:path"

// Never give Playwright an existing directory to clear.
const outputDir = join(process.env.OUTAGE_SCRATCHPAD || tmpdir(), "save-after-outage-" + randomUUID())
export default defineConfig({
  testDir: "./e2e",
  testMatch: "save-after-outage.manual.ts",
  outputDir,
  reporter: "list",
  workers: 1,
  retries: 0,
  globalTimeout: 900_000,
  timeout: 42_000,
  expect: { timeout: 8000 },
  use: { actionTimeout: 8000, trace: "off", video: "off", serviceWorkers: "block" },
})
