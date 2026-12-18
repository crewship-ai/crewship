import assert from "node:assert/strict"
import { execFile } from "node:child_process"
import { mkdtempSync, readFileSync, readdirSync, rmSync, symlinkSync, writeFileSync } from "node:fs"
import { tmpdir } from "node:os"
import { join } from "node:path"
import { test } from "node:test"
import { promisify } from "node:util"
import { claimRunIdentity } from "./run-identity.mjs"

const inputs = { run: "one", commit: "123abcd89", cases: [{ prompt: "Chart" }] }
const identity = JSON.stringify(inputs)

function output(t) {
  const dir = mkdtempSync(join(tmpdir(), "craft-identity-"))
  t.after(() => rmSync(dir, { recursive: true, force: true }))
  return dir
}

test("worker restarts reuse only an identical run, including after results arrive", t => {
  const dir = output(t)
  claimRunIdentity(dir, identity)
  claimRunIdentity(dir, identity)
  writeFileSync(join(dir, "results.jsonl"), "{}\n")
  claimRunIdentity(dir, identity)
  for (const change of [{ run: "two" }, { commit: "456abcd89" }, { cases: [{ prompt: "Other" }] }]) {
    assert.throws(() => claimRunIdentity(dir, JSON.stringify({ ...inputs, ...change })), /fresh CRAFT_QA_OUT/)
  }
  assert.equal(readFileSync(join(dir, "run.json"), "utf8"), identity)
})

test("old results without a marker are never claimed", t => {
  const dir = output(t)
  writeFileSync(join(dir, "results.jsonl"), "{}\n")
  assert.throws(() => claimRunIdentity(dir, identity), /fresh CRAFT_QA_OUT/)
  assert.deepEqual(readdirSync(dir), ["results.jsonl"])
})

test("a marker cannot point at a different file", { skip: process.platform === "win32" }, t => {
  const dir = output(t)
  writeFileSync(join(dir, "other"), identity)
  symlinkSync("other", join(dir, "run.json"))
  assert.throws(() => claimRunIdentity(dir, identity), /fresh CRAFT_QA_OUT/)
  assert.equal(readFileSync(join(dir, "other"), "utf8"), identity)
})

test("concurrent workers share one complete marker and reject a different identity", async t => {
  const dir = output(t)
  const moduleURL = new URL("./run-identity.mjs", import.meta.url)
  const script = `import { claimRunIdentity } from "${moduleURL}"; claimRunIdentity(process.argv[1], process.argv[2])`
  const candidates = [identity, JSON.stringify({ ...inputs, run: "two" }), identity]
  const results = await Promise.allSettled(candidates.map(value =>
    promisify(execFile)(process.execPath, ["--input-type=module", "-e", script, dir, value], { env: {} })))
  const winner = readFileSync(join(dir, "run.json"), "utf8")
  assert.ok(candidates.includes(winner))
  for (const [i, result] of results.entries()) {
    assert.equal(result.status, candidates[i] === winner ? "fulfilled" : "rejected")
    if (result.status === "rejected") assert.match(result.reason.stderr, /fresh CRAFT_QA_OUT/)
  }
  assert.deepEqual(readdirSync(dir), ["run.json"])
})
