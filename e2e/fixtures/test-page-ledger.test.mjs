// node --experimental-strip-types --test e2e/fixtures/test-page-ledger.test.mjs
import assert from "node:assert/strict"
import { mkdtemp, readdir, readFile, rm } from "node:fs/promises"
import { tmpdir } from "node:os"
import { join } from "node:path"
import { test } from "node:test"
import { cleanupTrackedPage, createTrackedPage } from "./test-page-ledger.ts"

for (const outcome of ["before send", "409", "missing", "null", "empty", "201"]) {
  test("ledger after " + outcome, async t => {
    const dir = await mkdtemp(join(tmpdir(), "ledger-test-"))
    t.after(() => rm(dir, { recursive: true }))
    const origin = "https://test.invalid"
    const email = "owner@test.invalid"
    Object.assign(process.env, {
      TEST_LEDGER_DIR: dir, PLAYWRIGHT_BASE_URL: origin, TEST_EXPECTED_ORIGIN: origin,
      TEST_EXPECTED_WORKSPACE_SLUG: "demo", COLLAB_WORKSPACE_ID: "ws", COLLAB_OWNER_EMAIL: email,
    })
    let candidate
    const deleted = []
    const api = {
      async get(url) {
        const body = url.endsWith("/session") ? { user: { id: "owner", name: "Test", email } }
          : url.includes("/workspaces/") ? { id: "ws", slug: "demo", currentUserRole: "OWNER" } : candidate
        return { url: () => url, status: () => 200, json: () => body }
      },
      async post(_, { data }) {
        // Even a pre-existing, apparently perfect match is not proof of creation.
        candidate = { ...data, id: "other", owner: "user/owner", created_at: "2026-01-01" }
        if (outcome === "before send") throw new Error("interrupted")
        const id = { null: null, empty: "", "201": "mine" }[outcome]
        if (id) candidate.id = id
        return { status: () => outcome === "409" ? 409 : 201, json: () => ({ ...candidate, id }) }
      },
      async delete(url) {
        deleted.push(url)
        return { ok: () => true }
      },
    }
    if (outcome === "201") await createTrackedPage(api, "four")
    else await assert.rejects(createTrackedPage(api, "four"))
    const file = join(dir, (await readdir(dir))[0])
    const original = await readFile(file, "utf8")
    if (outcome === "201") {
      await cleanupTrackedPage(api, file)
      await cleanupTrackedPage(api, file)
      assert.deepEqual(deleted, [origin + "/api/v1/pages/%40mine?workspace_id=ws"])
    } else {
      await assert.rejects(cleanupTrackedPage(api, file), /manual review/)
      assert.equal(await readFile(file, "utf8"), original)
      assert.deepEqual(deleted, [])
    }
  })
}
