/**
 * Manual acceptance only. Set TEST_EXPECTED_ORIGIN, TEST_EXPECTED_WORKSPACE_SLUG
 * and TEST_LEDGER_DIR (private scratchpad outside Playwright's output tree).
 * A missing 201 receipt requires manual review, even when the slug matches.
 * Recovery after an interrupted run, using the same target and owner env:
 * node --experimental-strip-types e2e/fixtures/test-page-ledger.ts <record.json>
 */
import { request, type APIRequestContext } from "@playwright/test"
import { randomUUID } from "node:crypto"
import { mkdir, readFile, rename, stat, writeFile } from "node:fs/promises"
import { join, resolve } from "node:path"
import { pathToFileURL } from "node:url"

type Suite = "four" | "outage"
type Entry = { suite: Suite; origin: string; workspace: string; workspaceSlug: string; owner: string; run: string; slug: string; id?: string; cleaned?: boolean }

export function required(key: string) {
  const value = process.env[key]
  if (!value) throw new Error("Missing " + key)
  return value
}

export function target(suite: Suite) {
  const url = new URL(required("PLAYWRIGHT_BASE_URL"))
  if (url.username || url.password || url.search || url.hash || url.pathname !== "/" ||
      !(url.protocol === "https:" || (url.protocol === "http:" && ["localhost", "127.0.0.1"].includes(url.hostname))) ||
      url.origin !== required("TEST_EXPECTED_ORIGIN")) throw new Error("Unexpected test origin")
  return {
    suite, origin: url.origin, workspaceSlug: required("TEST_EXPECTED_WORKSPACE_SLUG"),
    workspace: required(suite === "four" ? "COLLAB_WORKSPACE_ID" : "OUTAGE_WORKSPACE_ID"),
  }
}

export async function verifyAccount(api: APIRequestContext, suite: Suite, role: "OWNER" | "MEMBER", email: string) {
  const { origin, workspace, workspaceSlug } = target(suite)
  const get = async (path: string) => {
    const res = await api.get(origin + path, { maxRedirects: 0 })
    if (res.status() !== 200 || res.url() !== origin + path) throw new Error("Test preflight failed")
    return res.json()
  }
  const { user } = await get("/api/auth/session")
  if (!user?.id || !user.name?.trim() || user.email?.toLowerCase() !== email.toLowerCase()) throw new Error("Unexpected test identity")
  const ws = await get("/api/v1/workspaces/" + encodeURIComponent(workspace) + "?" + new URLSearchParams({ workspace_id: workspace }))
  if (ws.id !== workspace || ws.slug !== workspaceSlug || ws.currentUserRole !== role) throw new Error("Unexpected test workspace or role")
  return { id: String(user.id), name: String(user.name).trim() }
}

const ownerKey = (suite: Suite) => suite === "four" ? "COLLAB_OWNER" : "OUTAGE"
const query = (entry: Entry) => "?" + new URLSearchParams({ workspace_id: entry.workspace })
const pages = (entry: Entry) => entry.origin + "/api/v1/pages"

async function persist(file: string, entry: Entry) {
  const tmp = file + "." + randomUUID()
  await writeFile(tmp, JSON.stringify(entry), { mode: 0o600, flag: "wx", flush: true })
  await rename(tmp, file)
}

function verifyPage(entry: Entry, page: Record<string, unknown>) {
  if (typeof page.id !== "string" || !/^[a-zA-Z0-9_-]+$/.test(page.id) || (entry.id && page.id !== entry.id) ||
      page.created_by_test !== true || page.slug !== entry.slug || page.name !== "TEST " + entry.slug ||
      page.owner !== "user/" + entry.owner) throw new Error("TEST page identity mismatch, refusing mutation")
  return page.id
}

export async function createTrackedPage(api: APIRequestContext, suite: Suite) {
  const owner = await verifyAccount(api, suite, "OWNER", required(ownerKey(suite) + "_EMAIL"))
  const run = randomUUID()
  const entry: Entry = { ...target(suite), run, owner: owner.id, slug: "test-" + suite + "-" + run }
  const dir = resolve(required("TEST_LEDGER_DIR"))
  await mkdir(dir, { recursive: true, mode: 0o700 })
  if ((await stat(dir)).mode & 0o077) throw new Error("Use a private TEST_LEDGER_DIR (0700)")
  const file = join(dir, run + ".json")
  await persist(file, entry)
  console.log("TEST recovery record", file)
  const created = await api.post(pages(entry) + query(entry), {
    data: { name: "TEST " + entry.slug, slug: entry.slug, panels: [], allow_empty: true, created_by_test: true },
    maxRedirects: 0, timeout: 10000,
  })
  if (created.status() !== 201) throw new Error("Create TEST page HTTP " + created.status())
  entry.id = verifyPage(entry, await created.json())
  await persist(file, entry)
  return { file, id: entry.id, slug: entry.slug }
}

async function load(file: string): Promise<Entry> {
  const entry: Entry = JSON.parse(await readFile(file, "utf8"))
  if (!["four", "outage"].includes(entry.suite) || !/^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$/.test(entry.run) ||
      entry.slug !== "test-" + entry.suite + "-" + entry.run ||
      resolve(file) !== resolve(required("TEST_LEDGER_DIR"), entry.run + ".json") ||
      (await stat(file)).mode & 0o077) throw new Error("Invalid TEST record")
  const expected = target(entry.suite)
  if (entry.origin !== expected.origin || entry.workspace !== expected.workspace || entry.workspaceSlug !== expected.workspaceSlug) {
    throw new Error("TEST record belongs to another target")
  }
  return entry
}

export async function cleanupTrackedPage(api: APIRequestContext, file: string) {
  const entry = await load(file)
  const owner = await verifyAccount(api, entry.suite, "OWNER", required(ownerKey(entry.suite) + "_EMAIL"))
  if (entry.owner !== owner.id) throw new Error("Wrong TEST owner")
  const url = (ref: string) => pages(entry) + "/" + encodeURIComponent(ref) + query(entry)
  if (typeof entry.id !== "string" || !/^[a-zA-Z0-9_-]+$/.test(entry.id)) {
    const lookup = await api.get(url(entry.slug), { maxRedirects: 0 })
    const candidate = lookup.status() === 200 ? await lookup.json() : {}
    console.error("Unverified TEST candidate", {
      slug: entry.slug, id: candidate.id, owner: candidate.owner, created_at: candidate.created_at,
      status: lookup.status(),
    })
    throw new Error("Missing creation receipt, manual review required")
  }
  if (entry.cleaned) return
  const lookup = await api.get(url("@" + entry.id), { maxRedirects: 0 })
  if (lookup.status() !== 200) throw new Error("Cannot verify TEST page")
  verifyPage(entry, await lookup.json())
  const id = entry.id
  const removed = await api.delete(url("@" + id), { maxRedirects: 0, timeout: 8000 })
  if (!removed.ok()) throw new Error("Cleanup HTTP " + removed.status())
  await persist(file, { ...entry, cleaned: true })
}

async function recover(file: string) {
  const entry = await load(file)
  const key = ownerKey(entry.suite)
  const api = await request.newContext({ baseURL: entry.origin, maxRedirects: 0 })
  try {
    const { csrfToken } = await (await api.get("/api/auth/csrf")).json()
    const res = await api.post("/api/auth/callback/credentials", {
      data: { email: required(key + "_EMAIL"), password: required(key + "_PASSWORD"), csrfToken, redirect: "false" },
    })
    if (!res.ok()) throw new Error("Owner login failed")
    await cleanupTrackedPage(api, file)
  } finally {
    await api.dispose()
  }
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  recover(process.argv[2]).catch(() => {
    console.error("TEST cleanup failed. Check the private record and target.")
    process.exitCode = 1
  })
}
