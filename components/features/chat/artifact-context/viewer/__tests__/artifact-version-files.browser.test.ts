// @vitest-environment node
import { execFile } from "node:child_process"
import { promisify } from "node:util"
import { expect, it } from "vitest"

it("shows a version's images and opens its files, in a real browser", async () => {
  const { stdout } = await promisify(execFile)(process.execPath, ["e2e/artifact-version-files.browser.mjs", "chromium"])
  expect(stdout).toContain("attached images and file links work")
}, 90_000)
