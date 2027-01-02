import { defineConfig } from "@playwright/test"

// Craft package gate: scripts/ci/craft-package-gate.sh starts the server and runs
// this config under xvfb. Full (headed) Chromium with WebGL, because the
// Word and Sheet editors draw on a canvas. CI uses SwiftShader. On a local Mac let
// Chromium use Metal, since forcing SwiftShader can stall the editor handshake.
const shard = process.env.CRAFT_PACKAGE_SHARD
if (shard && shard !== "editors" && shard !== "concurrency") {
  throw new Error("Unknown Craft package shard")
}
// Keep stateful files intact. Every new file goes to editors by default.
const concurrency = /[\\/]e2e[\\/]craft-packages[\\/]sheet-concurrency\.spec\.ts$/

const part = process.env.CRAFT_EDITOR_PART
if (part && (shard !== "editors" || !["main", "foreign"].includes(part))) {
  throw new Error("Unknown editor partition")
}
const foreign = /[\\/]e2e[\\/]craft-packages[\\/]foreign-file-[^/\\]+\.spec\.ts$/

export default defineConfig({
  ...(shard === "concurrency" ? { testMatch: concurrency } : shard === "editors" ? { testIgnore: concurrency } : {}),
  ...(part === "foreign" ? { testMatch: foreign } : part === "main" ? { testIgnore: [concurrency, foreign] } : {}),
  testDir: "./e2e/craft-packages",
  fullyParallel: false,
  forbidOnly: !!process.env.CI,
  retries: 0,
  workers: 1,
  timeout: 6 * 60_000,
  outputDir: process.env.CRAFT_GATE_OUTPUT ? `${process.env.CRAFT_GATE_OUTPUT}/playwright` : "test-results/craft-packages",
  reporter: [["list"], ["json", { outputFile: `${process.env.CRAFT_GATE_OUTPUT ?? "test-results/craft-packages"}/report.json` }]],
  use: {
    headless: false,
    screenshot: "only-on-failure",
    trace: process.env.CI
      ? { mode: "retain-on-failure", snapshots: false, screenshots: false, sources: false, attachments: false }
      : "retain-on-failure",
    launchOptions: { args: process.platform === "darwin" && !process.env.CI ? [] : ["--use-angle=swiftshader", "--enable-unsafe-swiftshader", "--ignore-gpu-blocklist"] },
  },
  projects: [{ name: "chromium" }],
})
