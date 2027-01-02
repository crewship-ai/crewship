// @vitest-environment node
import { execFile } from "node:child_process"
import { promisify } from "node:util"
import { expect, it } from "vitest"

it("never runs author code in the static App preview, in a real browser", async () => {
  const { stdout } = await promisify(execFile)(process.execPath, ["e2e/artifact-static-preview.browser.mjs", "chromium"])
  expect(stdout).toContain("static preview is inert")
}, 60_000)
