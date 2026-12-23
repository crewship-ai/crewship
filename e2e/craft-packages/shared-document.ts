// What the shared-editing-*.spec.ts files have in common: a document in the person's
// space, its saved state, and the setup of a test. The scenario of each file, with real
// packages, the real editor in the browser and the agent's real tools (agent-run.ts):
//
//   1 the agent changes a document the person has open; the person sees it and
//     loses nothing
//   2 the person saves; the agent reads the new value and builds on it
//   3 both change the same place; the person's saved work stays and the agent is
//     told why it was refused
//   4 without the person's permission the agent cannot write, and another agent of
//     the same person neither finds, reads nor changes the document
//   5 reopened, the document holds both; an older version can be restored. For CAD, FigCraft
//     and PDF from the History panel, and the document opens and saves again after it
//
// Files run in name order, so these run after craft-package-gate.spec.ts, which installs
// the new Word package when the gate starts with the retained one.
import { randomUUID } from "node:crypto"
import { readFileSync } from "node:fs"
import { expect, test, type APIRequestContext, type Browser, type Page } from "@playwright/test"
import { emptyGridCraftWorkbook } from "../../lib/mooring/gridcraft-empty-workbook"
import { workbookHeaders, WORKBOOK_MEDIA } from "../../lib/mooring/workbook-wire"
import { apiAs, loginStorageState } from "../acceptance/prd/auth"
import * as N from "../acceptance/prd/outage-lostack/native"
import { expectRefused, gateAgent, openChat, read, Sidecar, write, type GateAgent } from "./agent-run"

const ORIGIN = process.env.CRAFT_GATE_ORIGIN ?? ""
const WORKSPACE = process.env.CRAFT_GATE_WORKSPACE ?? ""
const ACCOUNT = { email: process.env.CRAFT_GATE_EMAIL ?? "", password: process.env.CRAFT_GATE_PASSWORD ?? "" }
export const SAVE_MS = 45_000
export const query = `workspace_id=${encodeURIComponent(WORKSPACE)}`
const craft = (pageId: string, path: string) => `/api/v1/pages/${encodeURIComponent("@" + pageId)}/craft/${path}?${query}`
export const marker = (who: string) => `${who}${randomUUID().slice(0, 8)}`

export type App = N.NativeApp | "cadcraft" | "figcraft" | "pdfcraft"

/** A document in the person's own space, where an agent may work with their permission. CAD, FigCraft and PDF need `bytes`. */
export async function createDocument(api: APIRequestContext, app: App, chat: string, bytes?: Uint8Array): Promise<N.NativeRef & { name: string }> {
  const name = `shared-editing-${app}-${randomUUID().slice(0, 8)}`
  const page = await api.post(`/api/v1/pages?${query}`, { data: { name, slug: name, panels: [], allow_empty: true, created_by_test: true, private_audience: true } })
  expect(page.status(), await page.text()).toBe(201)
  const { id: pageId } = await page.json() as { id: string }
  const init = await api.post(craft(pageId, "initialize"), app === "gridcraft"
    ? { headers: { "X-Craft-Chat": chat, ...workbookHeaders({ application_id: app }) }, data: Buffer.from(bytes ?? emptyGridCraftWorkbook()), timeout: 120_000 }
    : { data: { application_id: app, bytes: Buffer.from(bytes ?? emptyWord(app)).toString("base64") }, timeout: 120_000 })
  expect(init.status(), await init.text()).toBe(201)
  const { generation, session_token, version } = await init.json() as { generation: string; session_token: string; version: string }
  const release = await api.post(craft(pageId, "lease/release"), { headers: { "X-Craft-Session": session_token }, data: { generation } })
  expect(release.status(), await release.text()).toBe(200)
  return { name, pageId, workspaceId: WORKSPACE, initVersion: version }
}

/** A document of a file the person added to the chat, opened the way the chat's Files opens it. */
export async function createChatDocument(api: APIRequestContext, agent: GateAgent, chat: string, extension: string, bytes: Uint8Array): Promise<N.NativeRef & { name: string }> {
  const name = `shared-editing-${extension}-${randomUUID().slice(0, 8)}`
  const files = `/api/v1/agents/${encodeURIComponent(agent.id)}/chats/${encodeURIComponent(chat)}/attachments`
  const upload = await api.post(`${files}?${query}`, { multipart: { share: "chat", file: { name: `${name}.${extension}`, mimeType: "application/octet-stream", buffer: Buffer.from(bytes) } } })
  expect(upload.ok(), `add the file to the chat: ${await upload.text()}`).toBe(true)
  const listed = await (await api.get(`${files}?${query}`)).json() as { id: string; filename: string }[]
  const attachment = listed.find((file) => file.filename === `${name}.${extension}`)
  expect(attachment, "the chat lists the file").toBeTruthy()
  const made = await api.post(`${files}/${encodeURIComponent(attachment!.id)}/document?${query}`, { timeout: 120_000 })
  expect(made.status(), await made.text()).toBe(201)
  const { page_id: pageId, generation, session_token, version } = await made.json() as { page_id: string; generation: string; session_token: string; version: string }
  const release = await api.post(craft(pageId, "lease/release"), { headers: { "X-Craft-Session": session_token }, data: { generation } })
  expect(release.status(), await release.text()).toBe(200)
  return { name, pageId, workspaceId: WORKSPACE, initVersion: version }
}

/** Another agent of the same person knows the document's id and is asked to change it, but was never given it. */
export async function expectClosedToOthers(api: APIRequestContext, ref: N.NativeRef & { name: string }, app: App, owner: GateAgent, tools: { read: [string, object]; write: [string, object] }) {
  const other = await gateAgent(api, 0).then((first) => first.id === owner.id ? gateAgent(api, 1) : first)
  expect(other.id, "another agent").not.toBe(owner.id)
  const before = await stored(api, ref, app)
  const sidecar = await Sidecar.start(other)
  try {
    const run = await sidecar.run(api, await openChat(api, other), `Change ${ref.name}, @${ref.pageId}.`)
    expect((await run.tool("documents")).documents, "another agent does not find the document").toEqual([])
    expectRefused(await read(run, ...tools.read, ref.pageId), "not_bound")
    expectRefused(await write(run, ...tools.write, before.version, ref.pageId), "not_bound")
    await run.finish()
  } finally {
    await sidecar.stop()
  }
  const after = await stored(api, ref, app)
  expect(after.version, "another agent wrote nothing").toBe(before.version)
  expect(after.raw.equals(before.raw)).toBe(true)
}

function emptyWord(app: App): Buffer {
  if (app !== "wordcraft") throw new Error(`${app} starts from a file`)
  return Buffer.from(JSON.stringify(JSON.parse(readFileSync(new URL("../../lib/mooring/wordcraft-native-empty.json", import.meta.url), "utf8"))))
}

export interface Stored { version: string; raw: Buffer; pin: string }

/** The saved document, read as any other reader would. */
export async function stored(api: APIRequestContext, ref: N.NativeRef, app: App): Promise<Stored> {
  const session = await api.post(craft(ref.pageId, "sessions"), { data: {} })
  expect(session.status()).toBe(201)
  const { session_token } = await session.json() as { session_token: string }
  const response = await api.get(craft(ref.pageId, "document"), { headers: { "X-Craft-Session": session_token, ...(app === "gridcraft" ? { Accept: WORKBOOK_MEDIA } : {}) }, timeout: 120_000 })
  expect(response.status(), "read the saved document").toBe(200)
  const body = (app === "gridcraft" ? await N.workbookResponse(response) : await response.json()) as { version: string | number; bytes: string | Uint8Array; enginePin: string }
  return { version: String(body.version), raw: typeof body.bytes === "string" ? Buffer.from(body.bytes, "base64") : Buffer.from(body.bytes), pin: body.enginePin }
}

/** Restores `target` as a new version, the way Version history does, once nobody edits. */
export async function restore(api: APIRequestContext, ref: N.NativeRef, app: App, target: string) {
  const head = await stored(api, ref, app)
  const session = await api.post(craft(ref.pageId, "sessions"), { data: {} })
  const { session_token, session_id } = await session.json() as { session_token: string; session_id: string }
  const headers = { "X-Craft-Session": session_token }
  const lease = await api.post(craft(ref.pageId, "lease/acquire"), { headers, data: {} })
  expect(lease.status(), `take the document: ${await lease.text()}`).toBe(200)
  const { generation } = await lease.json() as { generation: string }
  const response = await api.post(craft(ref.pageId, "document/restore"), {
    headers, timeout: 120_000,
    data: { workspaceId: WORKSPACE, pageId: ref.pageId, applicationId: app, enginePin: head.pin, sessionId: session_id, generation: String(generation), baseVersion: head.version, targetVersion: target },
  })
  expect(response.status(), `restore version ${target}: ${await response.text()}`).toBe(200)
  await api.post(craft(ref.pageId, "lease/release"), { headers, data: { generation } })
  const restored = await stored(api, ref, app)
  expect(BigInt(restored.version), "a restore adds a version").toBe(BigInt(head.version) + 1n)
  return restored
}

/** Turns version history on for the gate's workspace. No release defines the flag, so it is off until somebody does. */
async function turnHistoryOn(api: APIRequestContext) {
  const key = "craft_version_history"
  const defined = await api.post(`/api/v1/feature-flags?${query}`, { data: { key, description: "Version history of Craft documents", enabled: false } })
  expect([201, 409], `define ${key}: ${await defined.text()}`).toContain(defined.status())
  const on = await api.put(`/api/v1/feature-flags/${key}/override?${query}`, { data: { enabled: true } })
  expect(on.status(), `turn ${key} on: ${await on.text()}`).toBe(200)
}

/** In the open editor, restores `target` from the History panel. Returns the new version, which the editor then shows. */
export async function restoreFromHistory(api: APIRequestContext, page: Page, ref: N.NativeRef, app: App, target: Stored): Promise<Stored> {
  const before = await stored(api, ref, app)
  await page.getByRole("group", { name: "Artifact" }).getByRole("button", { name: "History", exact: true }).click()
  const history = page.getByRole("region", { name: "Version history" })
  const row = history.getByRole("listitem").filter({ has: page.getByRole("button", { name: `Download version ${target.version}`, exact: true }) })
  await row.getByRole("button", { name: "Restore", exact: true }).click()
  await row.getByRole("button", { name: "Restore as a new version", exact: true }).click()
  const version = String(BigInt(before.version) + 1n)
  await expect(page.getByTestId("file-craft-editor"), "the editor shows the restored version").toHaveAttribute("data-shown-version", version, { timeout: 60_000 })
  const restored = await stored(api, ref, app)
  expect(restored.version, "a restore adds one version").toBe(version)
  expect(restored.raw.equals(target.raw), `the document is version ${target.version} again, byte for byte`).toBe(true)
  return restored
}

/** Keeps the browser's saves back until released: the person's change exists only in their editor. */
export async function holdSaves(page: Page) {
  let release!: () => void
  const released = new Promise<void>((resolve) => { release = resolve })
  const pattern = "**/craft/document/save?**"
  await page.route(pattern, async (route) => {
    await released
    // The editor may have given this request up meanwhile and send another.
    await route.continue().catch(() => {})
  })
  return { release: async () => { release(); await page.unroute(pattern) } }
}

export async function signedIn(browser: Browser) {
  return browser.newContext({ baseURL: ORIGIN, storageState: await loginStorageState(ORIGIN, ACCOUNT), viewport: N.VIEWPORT, acceptDownloads: true })
}


/** One application's test: the person's API session, an agent without a model and its sidecar. */
export function sharedEditingTest(app: App, title: string, agentIndex: number, body: (gate: { api: APIRequestContext; agent: GateAgent; sidecar: Sidecar; browser: Browser }) => Promise<void>) {
  test(`${title}: a person and an agent edit one document`, async ({ browser }) => {
    test.setTimeout(6 * 60_000)
    const api = await apiAs(ORIGIN, await loginStorageState(ORIGIN, ACCOUNT))
    let sidecar: Sidecar | undefined
    try {
      await turnHistoryOn(api)
      const agent = await gateAgent(api, agentIndex)
      sidecar = await Sidecar.start(agent)
      await body({ api, agent, sidecar, browser })
      console.log(`Shared editing: ${title} (${app}) passed`)
    } finally {
      await sidecar?.stop()
      await api.dispose()
    }
  })
}
