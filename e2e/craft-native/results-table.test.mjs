import { test } from "node:test"
import assert from "node:assert/strict"
import { spawnSync } from "node:child_process"
import { fileURLToPath } from "node:url"
import { mkdtempSync, writeFileSync, rmSync } from "node:fs"
import { join } from "node:path"
import { tmpdir } from "node:os"

function render(...rows) {
  const dir = mkdtempSync(join(tmpdir(), "craft-report-"))
  try {
    const file = join(dir, "results.jsonl")
    const row = { base: "dev", commit: "123abcd89", run: "x", app: "gridcraft", file: "s.xlsx", prompt: "chart", check: "04a on", scenario: "04", status: "pass" }
    writeFileSync(file, rows.map(r => JSON.stringify({ ...row, ...r })).join("\n"))
    return spawnSync(process.execPath, [fileURLToPath(new URL("./results-table.mjs", import.meta.url)), file], { encoding: "utf8" })
  } finally { rmSync(dir, { recursive: true, force: true }) }
}

test("refuses reports assembled across runs or different prompts", () => {
  for (const change of [{ run: "y" }, { commit: "999999999" }, { base: "other" }, { prompt: "cell" }, { component: "new" }]) {
    const result = render({}, change)
    assert.notEqual(result.status, 0)
    assert.match(result.stderr, /Mixed QA/)
  }
})

test("consent needs both checks and a later pass cannot erase failure", () => {
  const off = { check: "08 off" }
  assert.match(render({}).stdout, /04 Allow.*BLOCKED/)
  assert.match(render({}, off).stdout, /04 Allow.*PASS/)
  assert.match(render({ status: "fail" }, {}, off).stdout, /04 Allow.*FAIL/)
  assert.match(render({ scenario: "15", check: "12b editor closed" }).stdout, /15 zavřený editor.*PASS/)
})

test("catalog and CLI checks cannot mark closed-editor or multiple-tab tests as passed", () => {
  const report = render({ scenario: "15", check: "15 catalog parity" }, { scenario: "16", check: "16 native CLI edit" }).stdout
  assert.match(report, /15 zavřený editor.*NOT RUN/)
  assert.match(report, /16 více záložek.*NOT RUN/)
  assert.match(report, /17 shoda.*PASS/)
  assert.match(report, /18 úprava.*PASS/)
})
