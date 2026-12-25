import { defineConfig } from "@playwright/test"
import { tmpdir } from "node:os"
import { join } from "node:path"
import { randomUUID } from "node:crypto"

// Playwright clears outputDir. Always allocate a new child, even for a supplied scratchpad.
const outputDir = join(process.env.COLLAB_SCRATCHPAD || tmpdir(), "four-people-" + randomUUID())
console.log("Four-person evidence", outputDir)
export default defineConfig({
  testDir: "./e2e",
  testMatch: "four-people.manual.ts",
  workers: 1,
  retries: 0,
  timeout: 300_000,
  expect: { timeout: 30_000 },
  outputDir,
  reporter: "list",
  use: { trace: "off", video: "off", actionTimeout: 30_000 },
})
