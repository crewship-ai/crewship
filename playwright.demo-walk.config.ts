import { defineConfig } from "@playwright/test"

// Demo walk: opens every sample `crewship seed` creates, as its owner and as an
// ordinary member (e2e/demo-walk/README.md). scripts/ci/craft-package-gate.sh runs
// it with the real editors. Each worker signs in once and keeps its session.
export default defineConfig({
  testDir: "./e2e/demo-walk",
  fullyParallel: true,
  forbidOnly: !!process.env.CI,
  retries: 0,
  workers: Number(process.env.DEMO_WALK_WORKERS ?? 3),
  timeout: 3 * 60_000,
  outputDir: `${process.env.DEMO_WALK_OUTPUT ?? "test-results/demo-walk"}/playwright`,
  reporter: [["list"], ["json", { outputFile: `${process.env.DEMO_WALK_OUTPUT ?? "test-results/demo-walk"}/report.json` }]],
  use: {
    headless: false,
    // Only the isolated CI seed exports diagnostics. Raw trace archives stay on the runner.
    trace: process.env.DEMO_WALK_SHARD
      ? { mode: "retain-on-failure", snapshots: false, screenshots: false, sources: false, attachments: false }
      : "off",
    actionTimeout: 15_000,
    launchOptions: { args: process.platform === "darwin" && !process.env.CI ? [] : ["--use-angle=swiftshader", "--enable-unsafe-swiftshader", "--ignore-gpu-blocklist"] },
  },
  projects: [{ name: "chromium" }],
})
