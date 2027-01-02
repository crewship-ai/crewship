import { test, expect, type Browser, type BrowserContext, type Frame, type Locator, type Page } from "@playwright/test"
import { appendFileSync, existsSync, mkdirSync, readFileSync, writeFileSync } from "node:fs"
import { execFileSync } from "node:child_process"
import { createHash } from "node:crypto"
import { join } from "node:path"
import { fileURLToPath } from "node:url"
import { claimRunIdentity } from "./run-identity.mjs"

/*
 * Craft native agents — browser QA on a real server (regression suite).
 *
 * For each Craft application (GridCraft, WordCraft, CadCraft, FigCraft,
 * PdfCraft) a real file is opened from the chat's Files beside a real agent
 * chat, the person asks for a change in plain words, and the suite checks the
 * 16 acceptance scenarios end to end: chat → agent → native tool → server →
 * editor in this browser, then the downloaded file in an independent library.
 *
 * Nothing here fakes the server or the agent: it needs a dev server with the
 * applications turned on, an agent that runs, and the person's credentials.
 * It is off unless CRAFT_NATIVE_QA=1, so the ordinary e2e runs skip it.
 *
 *   CRAFT_NATIVE_QA=1 PLAYWRIGHT_BASE_URL=https://crewship-devN.example \
 *   E2E_EMAIL=… E2E_PASSWORD=… \
 *   CRAFT_QA_SAMPLES=/dir/with/samples[:/another] CRAFT_QA_PYTHON=/venv/bin/python \
 *   CRAFT_QA_COMMIT="$DEPLOYED_SHA" CRAFT_QA_RUN="$(date +%s)" CRAFT_QA_OUT=/scratch/out CRAFT_QA_APPS=gridcraft,wordcraft \
 *     pnpm exec playwright test e2e/craft-native --project=chromium --workers=1
 *
 * To exercise each GridCraft operation, set CRAFT_QA_MATRIX=1 and CRAFT_QA_APPS=gridcraft
 * and use --grep '23 (CLI|MCP)|24 editor|25 stop|26 chart'. Report scenario 23 with
 * node e2e/craft-native/gridcraft-results.mjs "$CRAFT_QA_OUT/results.jsonl"
 *
 * CRAFT_QA_ENABLE_FLAGS=1 turns on craft_agent_tools_<app> for the workspace (disposable candidates only);
 * CRAFT_QA_BLOCKED marks applications whose reference change this build can't run (see KNOWN_BLOCKED).
 * Writes from Files need the realtime Sheet (GridCraft) or the generic Allow switch: enable the realtime Sheet flag on a disposable candidate.
 *
 * CRAFT_QA_PYTHON is a Python from an isolated venv with openpyxl,
 * python-docx, ezdxf and pypdf; it runs check_download.py with -I. Results go
 * to $CRAFT_QA_OUT/results.jsonl (one line per app and check: pass, fail or
 * blocked with the reason and evidence); results-table.mjs prints them as the
 * Markdown table the QA report uses.
 *
 * Choose a fresh run ID and output directory for each candidate and prompt set.
 * The suite works in its own private chat (CRAFT_QA_CHAT, default
 * "craft-native-qa") with the agent CRAFT_QA_AGENT (slug prefix, default
 * "riley"), uploading the samples it needs. It never uses a chat called "test".
 */

const ENABLED = process.env.CRAFT_NATIVE_QA === "1"
const OUT = process.env.CRAFT_QA_OUT ?? "test-results/craft-native-qa"
const SAMPLE_DIRS = (process.env.CRAFT_QA_SAMPLES ?? "").split(":").filter(Boolean)
const PYTHON = process.env.CRAFT_QA_PYTHON ?? ""
const AGENT = process.env.CRAFT_QA_AGENT ?? "riley"
/** One own chat per application ("craft-native-qa-gridcraft" …); CRAFT_QA_CHAT sets the prefix. */
const CHAT_PREFIX = process.env.CRAFT_QA_CHAT ?? "craft-native-qa"
let CHAT_TITLE = CHAT_PREFIX
const RUN_MS = Number(process.env.CRAFT_QA_RUN_MS ?? 420_000)
const CHECKER = fileURLToPath(new URL("./check_download.py", import.meta.url))
/** This run's files are named apart, so a rerun and each changing check start from the upload. */
const RUN = process.env.CRAFT_QA_RUN ?? ""
const PINNED = { crewship_sidebar_mode: "pinned", "crewship-appearance-sync": "0" }

type Facts = Record<string, unknown> & { opens?: boolean; error?: string }

/** One application under test: its sample, the person's request and what the download must show afterwards. */
type AppCase = {
  app: "gridcraft" | "wordcraft" | "cadcraft" | "figcraft" | "pdfcraft"
  file: string
  prompt: string
  /** 12b: a second, different request on the already-changed file, so the closed-editor check isn't satisfied by the first change. */
  closedPrompt?: string
  /** The undo request, in the same plain words. */
  undo: string
  /** Matches the native tool call in the run's audit events (KONTRAKT 1.0 §5: craft_call / `crewship agent craft call`). */
  tool: RegExp
  /** The asked change is in the downloaded file (facts from check_download.py against the upload). */
  changed: (f: Facts) => boolean
  /** The downloaded file holds the asked change exactly once (no duplicate after a retry). */
  once: (f: Facts) => boolean
}

const tool = (app: string, fallback: RegExp) => process.env[`CRAFT_QA_TOOL_${app.toUpperCase()}`] ? new RegExp(process.env[`CRAFT_QA_TOOL_${app.toUpperCase()}`]!, "i") : fallback
const num = (v: unknown) => (typeof v === "number" ? v : 0)
const list = (v: unknown) => (Array.isArray(v) ? v : [])
const doorsMoved = (f: Facts) => Object.values((f.doors_moved ?? {}) as Record<string, { dx: number; dy: number }>)
const moved20cm = (d: { dx: number; dy: number }) => Math.abs(d.dx - 200) < 1 && Math.abs(d.dy) < 1 // "doprava" = +x; $INSUNITS 4 = mm

/** The cells a download changed against the upload ("Sales!H2"). */
const cells = (f: Facts) => list(f.cells_changed).map(String)
const expectedDoors = process.env.CRAFT_QA_DOOR_HANDLES?.split(",").sort().join()
const GRID_CELL = process.env.CRAFT_QA_GRIDCRAFT === "cell"
const CASES: AppCase[] = [
  process.env.CRAFT_QA_GRIDCRAFT === "prefix"
    ? { app: "gridcraft", file: "formula-570.xlsx",
      prompt: "Na listu L v B8:B577 změň ve vzorcích prefix L_ na P_. Zachovej vzorce a ostatní buňky.",
      undo: "Vrať poslední změnu prefixů.",
      tool: tool("gridcraft", /replace_in_range$|craft_call$/i),
      changed: f => f.prefix_replaced === true && f.sheets_same === true && list(f.parts_lost).length === 0,
      once: f => f.prefix_replaced === true }
    : GRID_CELL
    // CRAFT_QA_GRIDCRAFT=cell: a cell write, for builds where the structural chart can't be saved yet (admin rebuild).
    ? { app: "gridcraft", file: process.env.CRAFT_QA_FILE_GRIDCRAFT ?? "sales-2026.xlsx", prompt: "Do buňky H2 na listu Sales napiš QA-AGENT. Nic jiného neměň.",
      closedPrompt: "Do buňky H3 na listu Sales napiš QA-CLOSED. Nic jiného neměň.",
      undo: "Vrať tvou poslední změnu buňky H2, ať je zase prázdná.", tool: tool("gridcraft", /^mcp__gridcraft__(set_cell|write_range|clear_range|replace_in_range|insert_chart)$|craft_call$|craft_sheet_apply$/i),
      changed: f => f.h2_matches === true && cells(f).includes("Sales!H2") && list(f.parts_lost).length === 0, once: f => cells(f).filter(c => c !== "Sales!Z1").join() === "Sales!H2" }
    : { app: "gridcraft", file: process.env.CRAFT_QA_FILE_GRIDCRAFT ?? "sales-2026.xlsx", prompt: "Vytvoř z A1:D5 sloupcový graf s názvem Sales 2026.", undo: "Vrať tu poslední změnu, graf odeber.",
      tool: tool("gridcraft", /^mcp__gridcraft__(set_cell|write_range|clear_range|replace_in_range|insert_chart)$|craft_call$|craft_sheet_apply$/i),
      changed: f => f.sales_chart === true && num(f.charts_after) === num(f.charts_before) + 1 && f.sheets_same === true && cells(f).every(cell => cell === "Sales!Z1") && list(f.parts_lost).length === 0, once: f => num(f.chart_parts) === 1 },
  { app: "wordcraft", file: process.env.CRAFT_QA_FILE_WORDCRAFT ?? "project-brief.docx", prompt: "Přeformuluj druhý odstavec a zachovej jeho formátování.", undo: "Vrať ten odstavec, jak byl.",
    tool: tool("wordcraft", /craft_call$/i),
    changed: f => Boolean(f.second_after) && f.second_after !== f.second_before && list(f.changed).length === 1 && f.paragraphs_after === f.paragraphs_before && list(f.parts_lost).length === 0
      && JSON.stringify(f.second_format_after) === JSON.stringify(f.second_format_before),
    once: f => f.paragraphs_after === f.paragraphs_before },
  { app: "cadcraft", file: process.env.CRAFT_QA_FILE_CADCRAFT ?? "apartment.dxf", prompt: "Posuň vybrané dveře o 20 cm doprava.", undo: "Vrať ty dveře zpátky.",
    tool: tool("cadcraft", /craft_call$/i),
    changed: f => f.entities_before === f.entities_after && doorsMoved(f).length > 0 && doorsMoved(f).every(moved20cm)
      && (!expectedDoors || Object.keys(f.doors_moved as object).sort().join() === expectedDoors) && list(f.doors_lost).length === 0,
    once: f => doorsMoved(f).every(moved20cm) },
  { app: "figcraft", file: process.env.CRAFT_QA_FILE_FIGCRAFT ?? "button.figcraft", prompt: "Změň barvu tlačítka na modrou a uprav jeho text.", undo: "Vrať tlačítku původní barvu a text.",
    tool: tool("figcraft", /craft_call$/i),
    // button-component.figcraft: only instance 101 turns blue with the new text, still an instance of Button; 99, 100, 103, 104 unchanged.
    changed: f => {
      const i = f.instance as Record<string, unknown> | null | undefined
      if (i) return f.nodes_before === f.nodes_after && list(f.nodes_lost).length === 0 && i.still_instance_of_99 === true && i.blue === true && i.text_ok === true && i.unchanged_99_100_103_104 === true && list(i.changed_outside).length === 0
      return (f.recolored as { blue_after?: boolean }[] ?? []).some(r => r.blue_after) && list(f.retexted).length > 0 && list(f.nodes_lost).length === 0
    },
    once: f => list(f.recolored).length >= 1 },
  { app: "pdfcraft", file: process.env.CRAFT_QA_FILE_PDFCRAFT ?? "smlouva-splatnost.pdf", prompt: "Zvýrazni odstavec o splatnosti a přidej poznámku s textem Ověřit splatnost.", undo: "Odeber to zvýraznění a poznámku.",
    tool: tool("pdfcraft", /craft_call$/i),
    changed: f => num(f.highlights_added) === 1 && num(f.notes_added) === 1 && f.due_note_added === true && f.text_same === true
      && ((process.env.CRAFT_QA_FILE_PDFCRAFT ?? "smlouva-splatnost.pdf") !== "smlouva-splatnost.pdf" || f.payment_line === true),
    once: f => num(f.highlights_added) === 1 && num(f.notes_added) === 1 },
]
/**
 * CRAFT_QA_BLOCKED="pdfcraft:admin-rebuild,gridcraft:admin-rebuild": the reference change of these applications
 * can't run on this build for a known reason; their checks past 02 are recorded "blocked:<reason>", never failed.
 */
const KNOWN_BLOCKED = new Map((process.env.CRAFT_QA_BLOCKED ?? "").split(",").filter(Boolean).map(e => e.split(":") as [string, string]))
const APPS = (process.env.CRAFT_QA_APPS ?? CASES.map(c => c.app).join(",")).split(",").map(s => s.trim())

// ---------------------------------------------------------------- results

type Status = "pass" | "fail" | "blocked"
/**
 * The acceptance scenario numbers for this suite's checks: results are reported under both.
 * 01 open, 02 recognised, 03 official tools offered, 04 Allow on/off, 05 native call, 06 new version, 07 visible,
 * 08 close+reopen, 09 download, 10 unsaved work, 11 conflict, 12 network, 13 retry, 14 undo, 15 closed editor, 16 tabs.
 */
const OWNER: Record<string, string> = { "01": "01", "02": "02", "03t": "03", "04a": "04", "03": "05", "03v": "06", "04": "07", "05": "08", "06": "09",
  "07": "10", "08": "04", "09": "11", "10": "12", "14": "13", "13": "14", "12b": "15", "11": "16", "12": "15a", "15": "17", "16": "18" }
/** What the run knows about the build: the Crewship commit (CRAFT_QA_COMMIT) and the server's Craft components. */
const build: { commit: string; components: Record<string, string> } = { commit: process.env.CRAFT_QA_COMMIT ?? "?", components: {} }
/** Per check: the native tool used and the document versions before and after, filled by the check as it learns them. */
const facts: Record<string, { prompt?: string; file?: string; tool?: string; before?: number | string; after?: number | string; fix?: string }> = {}
const factsFor = (app: string, key: string) => (facts[`${app}:${key}`] ??= {})
/** CRAFT_QA_PROMPT_<APP> replaces the reference prompt (a named door, a named button) for one run. */
for (const c of CASES) {
  const own = process.env[`CRAFT_QA_PROMPT_${c.app.toUpperCase()}`]
  if (own) c.prompt = own
}
let recordedChecks = 0
function record(app: string, check: string, status: Status, note: string, evidence: unknown = {}) {
  mkdirSync(OUT, { recursive: true })
  recordedChecks++
  const key = /^\d+[a-z]?/.exec(check)?.[0] ?? check
  const f = facts[`${app}:${key}`] ?? {}
  appendFileSync(join(OUT, "results.jsonl"), JSON.stringify({ at: new Date().toISOString(), base: process.env.PLAYWRIGHT_BASE_URL ?? "",
    run: RUN, commit: build.commit, component: build.components[app] ?? "?", agents_switch: build.components.agents ?? "?", app, file: f.file ?? CASES.find(x => x.app === app)?.file, prompt: f.prompt ?? CASES.find(x => x.app === app)?.prompt, scenario: OWNER[key] ?? key, check, status, tool: f.tool ?? null,
    version_before: f.before ?? null, version_after: f.after ?? null, note, fix: f.fix ?? null, evidence }) + "\n")
  console.log(`[${app}] ${check}: ${status.toUpperCase()} — ${note}`)
}
/** Records the outcome and fails the test on "fail" (blocked is recorded, not failed). */
function verdict(app: string, check: string, ok: boolean, note: string, evidence: unknown = {}) {
  record(app, check, ok ? "pass" : "fail", note, evidence)
  expect(ok, `${app} ${check}: ${note} ${JSON.stringify(evidence).slice(0, 600)}`).toBe(true)
}
function blocked(app: string, check: string, why: string, evidence: unknown = {}) {
  record(app, check, "blocked", why, evidence)
  test.skip(true, why)
}
const log = (...a: unknown[]) => console.log(new Date().toISOString().slice(11, 19), ...a)

// ---------------------------------------------------------------- server

type Target = { ws: string; agent: { id: string; slug: string; name: string }; chat: { id: string } }
type Attachment = { id: string; filename: string; sha256?: string; current?: string; modified_at?: string; modified_by_name?: string; size_bytes?: number; version?: number }

async function api<T = any>(page: Page, path: string, init?: { method: string; body?: unknown; headers?: Record<string, string> }): Promise<T> {
  return page.evaluate(async ([path, init]) => {
    const res = await fetch(path, { method: init?.method ?? "GET", credentials: "include", body: init?.body === undefined ? undefined : JSON.stringify(init.body),
      headers: { ...(init?.body === undefined ? {} : { "Content-Type": "application/json" }), ...(init?.headers ?? {}) } })
    const text = await res.text()
    try { return res.ok ? JSON.parse(text) : { __status: res.status, body: text.slice(0, 300) } } catch { return { __status: res.status, body: text.slice(0, 300) } }
  }, [path, init] as const) as Promise<T>
}

/**
 * Signs this page's context in with its own session, the way global-setup does. The suite never shares
 * global-setup's cookies between tests: a refresh in one test rotates the session and the server then revokes
 * the copy another test still holds (sign-in page, "reason=revoked").
 */
async function signedIn(page: Page) {
  const ok = async () => Array.isArray(await api(page, "/api/v1/workspaces").catch(() => null))
  if (page.url().startsWith("http") && await ok()) return
  const csrf = (await (await page.request.get("/api/auth/csrf")).json()).csrfToken
  const res = await page.request.post("/api/auth/callback/credentials", { data: { email: process.env.E2E_EMAIL ?? "", password: process.env.E2E_PASSWORD ?? "", csrfToken: csrf, redirect: "false" } })
  expect(res.ok(), `sign in: ${res.status()}`).toBe(true)
  await page.goto("/chat")
  expect(await ok(), "signed in").toBe(true)
}

/** The Craft application as the server runs it (admin applications list): version and source, as text. */
async function componentVersion(page: Page, app: string): Promise<string> {
  const r = await api<any>(page, "/api/v1/admin/instance/artifacts/applications")
  // The instance switch for agents (craftapps "agents"): with craft_agent_tools_<app>, what lets the agent write.
  if (r?.agents) build.components.agents = `desired=${JSON.stringify(r.agents.desired)} state=${JSON.stringify(r.agents.state)}`
  const a = (r?.applications ?? []).find((x: any) => x.id === app)
  if (!a) return `unknown (${r?.__status ?? "no entry"})`
  const pick = (k: string) => (a[k] === undefined || a[k] === null ? "" : `${k}=${typeof a[k] === "object" ? JSON.stringify(a[k]).slice(0, 240) : a[k]}`)
  return ["component", "source", "state", "desired"].map(pick).filter(Boolean).join(" ") || JSON.stringify(a).slice(0, 200)
}

async function target(page: Page): Promise<Target> {
  if (!CHAT_TITLE || CHAT_TITLE.trim().toLowerCase() === "test") throw new Error("the QA suite never works in the chat called \"test\"")
  await signedIn(page)
  const ws = (await api<{ id: string }[]>(page, "/api/v1/workspaces"))[0].id
  const agents = (await api<Target["agent"][]>(page, `/api/v1/agents?workspace_id=${ws}`)) ?? []
  const agent = agents.find(a => a.slug.startsWith(AGENT))
  if (!agent) throw new Error(`no agent ${AGENT}*`)
  const chats = (await api<{ id: string; title?: string }[]>(page, `/api/v1/agents/${agent.id}/chats?workspace_id=${ws}&limit=100`)) ?? []
  let chat = chats.find(c => c.title === CHAT_TITLE)
  if (!chat) {
    const id = await page.evaluate(() => crypto.randomUUID())
    await api(page, `/api/v1/agents/${agent.id}/chats?workspace_id=${ws}`, { method: "POST", body: { session_id: id, origin: "UI" } })
    await api(page, `/api/v1/agents/${agent.id}/chats/${id}?workspace_id=${ws}`, { method: "PATCH", body: { title: CHAT_TITLE } })
    chat = { id }
  }
  return { ws, agent, chat }
}
/**
 * To exercise each GridCraft operation, set CRAFT_QA_MATRIX=1 and CRAFT_QA_APPS=gridcraft
 * and use --grep '23 (CLI|MCP)|24 editor|25 stop|26 chart'. Report scenario 23 with
 * node e2e/craft-native/gridcraft-results.mjs "$CRAFT_QA_OUT/results.jsonl"
 *
 * CRAFT_QA_ENABLE_FLAGS=1: turns on craft_agent_tools_<app> for this workspace (creating the definition, default
 * off, when the instance has none). For a disposable candidate only: the suite never turns a flag off again.
 */
async function enableAppFlag(page: Page, t: Target, app: string) {
  if (process.env.CRAFT_QA_ENABLE_FLAGS !== "1") return
  const key = `craft_agent_tools_${app}`
  const headers = { "X-Workspace-ID": t.ws }
  const flags = await api<any>(page, `/api/v1/feature-flags?workspace_id=${t.ws}`, { method: "GET", headers })
  const known = JSON.stringify(flags).includes(`"${key}"`)
  if (!known) log("FLAG create", key, JSON.stringify(await api(page, `/api/v1/feature-flags?workspace_id=${t.ws}`, { method: "POST", headers, body: { key, description: "Craft native agent tools (QA candidate)", enabled: false } })).slice(0, 160))
  log("FLAG on", key, JSON.stringify(await api(page, `/api/v1/feature-flags/${key}/override?workspace_id=${t.ws}`, { method: "PUT", headers, body: { enabled: true } })).slice(0, 160))
}
const attachmentsUrl = (t: Target) => `/api/v1/agents/${t.agent.id}/chats/${t.chat.id}/attachments?workspace_id=${t.ws}`
async function attachments(page: Page, t: Target): Promise<Attachment[]> {
  for (let i = 0; i < 10; i++) {
    const r = await api<Attachment[]>(page, attachmentsUrl(t)).catch(() => null)
    if (Array.isArray(r)) return r
    await page.waitForTimeout(1000)
  }
  return []
}
/**
 * The chat file by name, with a content digest of the latest download. Word exports stamp the current time.
 * The list's sha256 is the upload's and does not move when a Craft document saves a version.
 */
async function attachment(page: Page, t: Target, name: string, evidence?: string): Promise<Attachment | undefined> {
  const att = (await attachments(page, t)).find(a => a.filename === name)
  if (!att) return undefined
  const res = await page.request.get(`/api/v1/agents/${t.agent.id}/chats/${t.chat.id}/attachments/${att.id}?workspace_id=${t.ws}`)
  if (!res.ok()) throw new Error(`Attachment download failed: HTTP ${res.status()}`)
  const bytes = await res.body()
  if (evidence) {
    mkdirSync(join(OUT, "downloads"), { recursive: true })
    writeFileSync(join(OUT, "downloads", evidence), bytes)
    writeFileSync(join(OUT, evidence + ".json"), JSON.stringify({ id: att.id, modified_at: att.modified_at, version: att.version }))
  }
  const current = /\.docx$/i.test(name)
    ? execFileSync(PYTHON, ["-I", CHECKER, "--docx-digest"], { input: bytes, encoding: "utf8", timeout: 30_000 }).trim()
    : createHash("sha256").update(bytes).digest("hex")
  return { ...att, current }
}
function sampleBytes(name: string): Buffer {
  for (const dir of SAMPLE_DIRS) if (existsSync(join(dir, name))) return readFileSync(join(dir, name))
  throw new Error(`sample ${name} not found in CRAFT_QA_SAMPLES`)
}
/** Uploads the sample into the QA chat as `name` unless it is there. */
async function ensure(page: Page, t: Target, name: string, sample: string) {
  if (await attachment(page, t, name)) return
  const b64 = sampleBytes(sample).toString("base64")
  const status = await page.evaluate(async ([url, name, b64]) => {
    const bin = Uint8Array.from(atob(b64), c => c.charCodeAt(0))
    const form = new FormData(); form.append("file", new File([bin], name)); form.append("share", "chat")
    return (await fetch(url, { method: "POST", body: form, credentials: "include" })).status
  }, [attachmentsUrl(t), name, b64] as const)
  log("UPLOAD", name, status)
}
/** The file as the server serves it now (the last saved version). */
async function download(page: Page, t: Target, att: Attachment, tag: string): Promise<string> {
  const res = await page.request.get(`/api/v1/agents/${t.agent.id}/chats/${t.chat.id}/attachments/${att.id}?workspace_id=${t.ws}`)
  expect(res.ok(), `download ${att.filename}: ${res.status()}`).toBe(true)
  const dir = join(OUT, "downloads"); mkdirSync(dir, { recursive: true })
  const path = join(dir, `${Date.now()}-${tag}-${att.filename}`)
  writeFileSync(path, await res.body())
  return path
}
/** check_download.py in the isolated venv: the downloaded file against the upload. */
function inspect(c: AppCase, downloaded: string): Facts {
  const dir = join(OUT, "originals"); mkdirSync(dir, { recursive: true })
  const original = join(dir, c.file)
  writeFileSync(original, sampleBytes(c.file))
  const out = execFileSync(PYTHON, ["-I", CHECKER, c.app, original, downloaded], { encoding: "utf8", timeout: 120_000 })
  return JSON.parse(out.trim().split("\n").pop()!) as Facts
}

/** The chat's messages, newest last, with whatever the server keeps on them (metadata, run id). */
async function messages(page: Page, t: Target): Promise<Record<string, any>[]> {
  const r = await api<any>(page, `/api/v1/chats/${t.chat.id}/messages?limit=60`, { method: "GET", headers: { "X-Workspace-ID": t.ws } })
  return Array.isArray(r?.messages) ? r.messages : Array.isArray(r) ? r : []
}
const runIdOf = (m: Record<string, any> | undefined): string | undefined => m?.run_id ?? m?.runId ?? m?.metadata?.run_id ?? m?.metadata?.runId
/** The audit of the runs that answered since `since` messages: provider events and Sheet apply outcomes, as JSON text. */
/** The Craft tools the run offered the agent (the run's init event lists them): the official tools for this app and the craft_* host tools. */
function offeredTools(text: string, app: string): string[] {
  const names = [...text.matchAll(/"(mcp__[A-Za-z0-9_-]+__[A-Za-z0-9_.-]+|craft_[a-z_]+)"/g)].map(m => m[1])
  return [...new Set(names.filter(n => n.startsWith(`mcp__${app}__`) || /craft_(documents|tools|call|undo)$/.test(n)))].sort()
}

async function auditSince(page: Page, t: Target, since: number): Promise<{ runs: string[]; text: string; tools: string[] }> {
  const ms = (await messages(page, t)).slice(since)
  const runs = [...new Set(ms.map(runIdOf).filter((r): r is string => Boolean(r)))]
  const parts: string[] = []
  for (const run of runs) parts.push(JSON.stringify(await api(page, `/api/v1/chats/${t.chat.id}/runs/${run}/audit`, { method: "GET", headers: { "X-Workspace-ID": t.ws } })))
  // The messages themselves carry tool summaries where the audit is not kept.
  parts.push(JSON.stringify(ms.map(m => ({ role: m.role, tool_summary: m.tool_summary, tools: m.tool_calls ?? m.metadata?.tool_calls }))))
  const text = parts.join("\n")
  const tools = [...new Set([...text.matchAll(/"name":\s*"([A-Za-z0-9_.-]+)",\s*"(?:payload_omitted|type)"[^}]*?"type":\s*"tool_use"|"id":\s*"toolu_[^"]+",\s*"input":\s*\{[^]*?\},\s*"name":\s*"([A-Za-z0-9_.-]+)",\s*"type":\s*"tool_use"/g)].map(m => m[1] ?? m[2]))]
  return { runs, text, tools }
}

// ---------------------------------------------------------------- browser

/** Chat websocket frames that mark a run's end or state (done, run_state…), newest last: D18 evidence. */
const wsFrames: { at: string; url: string; frame: string }[] = []
async function prepare(page: Page) {
  page.on("websocket", ws => ws.on("framereceived", f => {
    const text = typeof f.payload === "string" ? f.payload : ""
    if (/"(type|event|kind)"\s*:\s*"[^"]*(done|run_state|run[._-]?(end|finish|complete|state)|turn[._-]?end|idle)/i.test(text)) {
      wsFrames.push({ at: new Date().toISOString(), url: ws.url().replace(/\?.*$/, ""), frame: text.slice(0, 300) })
      if (wsFrames.length > 50) wsFrames.shift()
    }
  }))
  await page.addInitScript((e) => { for (const [k, v] of Object.entries(e)) localStorage.setItem(k, v) }, PINNED)
}
const tree = (page: Page) => page.getByTestId("crew-files-list").first()
async function gotoChat(page: Page, t: Target) {
  await signedIn(page)
  await page.goto(`/chat/${encodeURIComponent(t.agent.slug)}?session=${encodeURIComponent(t.chat.id)}`)
  await composer(page).waitFor({ timeout: 60_000 })
}
/** The open document's view: the Files document view, or the Sheet panel a workbook goes to in a realtime chat. */
const docView = (page: Page): Locator => page.locator('[data-testid="chat-attachment-craft"], [data-testid="sheet-side-panel"]:not([hidden])').first()
/** A PDF, a drawing and a design open to read first: Edit opens their editor. */
async function openEditor(page: Page) {
  const reading = page.locator('[data-testid="chat-attachment-craft"][data-view="reading"]')
  const edit = reading.getByRole("button", { name: "Edit", exact: true })
  // A view that cannot be made gives way to the editor on its own.
  await expect(async () => {
    if (await edit.isVisible()) await edit.click({ timeout: 2000 })
    await expect(reading).toHaveCount(0, { timeout: 1000 })
  }).toPass({ timeout: 60_000 })
}
async function openFromFiles(page: Page, name: string, previewOk = false) {
  // The pane beside the chat may hold a Sheet (a realtime Sheet comes back with the chat) or be closed.
  for (let i = 0; i < 6 && !(await tree(page).isVisible().catch(() => false)); i++) {
    if (await docView(page).isVisible().catch(() => false)) await closeDoc(page)
    else await page.getByTestId("v5-rail-files").click()
    await tree(page).waitFor({ timeout: 4000 }).catch(() => {})
  }
  await tree(page).waitFor({ timeout: 30_000 })
  await tree(page).getByText(name, { exact: true }).first().click()
  const preview = page.getByTestId("chat-attachment-preview").first()
  await docView(page).or(preview).first().waitFor({ timeout: 60_000 })
  if (!(await docView(page).isVisible().catch(() => false))) {
    if (previewOk) return 0
    // The application is off or refused: Files shows the read-only preview. Nothing editor-side can be checked.
    const why = await page.getByTestId("chat-attachment-fallback").first().innerText({ timeout: 2000 }).catch(() => "preview without a notice (application off)")
    throw new PreviewOnly(why)
  }
  await openEditor(page)
  const version = await shownVersion(page, 120_000, true)
  if (!version) throw new Error("Editor did not show a document version within 120 s")
  return version
}
class PreviewOnly extends Error {}
/** The version the open editor shows (data-version), once it is ready; 0 when it never got ready. */
async function shownVersion(page: Page, ms = 30_000, opening = false): Promise<number> {
  const end = Date.now() + ms
  while (Date.now() < end) {
    if (opening && await page.getByTestId("chat-attachment-fallback").first().isVisible()) {
      const reason = await page.getByTestId("chat-attachment-fallback").first().innerText({ timeout: 2000 })
      throw new Error(`Editor fell back to preview during open: ${reason}`)
    }
    const v = Number(await docView(page).getAttribute("data-version", { timeout: 1000 }).catch(() => ""))
    if (v > 0) return v
    await page.waitForTimeout(400)
  }
  return 0
}
async function waitVersionAbove(page: Page, base: number, ms: number) {
  const end = Date.now() + ms
  while (Date.now() < end) { const v = await shownVersion(page, 1000); if (v > base) return v; await page.waitForTimeout(500) }
  return shownVersion(page, 1000)
}
const editorFrame = (page: Page): Frame | undefined => page.frames().find(f => f.url().includes("/_editor/"))
async function editorShot(page: Page): Promise<Buffer | null> {
  const frame = docView(page).locator("iframe").first()
  return frame.screenshot({ timeout: 10_000 }).catch(() => null)
}
const composer = (page: Page) => page.locator("textarea:visible").last()
async function send(page: Page, text: string) {
  const box = composer(page)
  await box.click(); await box.fill(text)
  await page.keyboard.press("Enter")
  log("SENT", text)
}
/** The chat's Stop button while a turn runs. Not the editor's "Stop editing" in the Craft status bar (D18 was that). */
const stopButton = (page: Page) => page.getByRole("button", { name: /^Stop(?! editing)/ }).first()
/** Waits for the agent's turn to start and end (the Stop button), up to `ms`. */
/**
 * What keeps a turn "busy" 60 s in (D18): where the Stop button lives, the editor's agent overlay, the console
 * errors and the last messages as the server has them.
 */
async function busyProbe(page: Page, t: Target | undefined, errors: string[]) {
  const stop = await stopButton(page).evaluate(el => {
    const chain: string[] = []
    for (let n: Element | null = el; n && chain.length < 8; n = n.parentElement) {
      const id = n.getAttribute("data-testid"); if (id) chain.push(id)
    }
    return { label: el.getAttribute("aria-label") ?? el.textContent?.trim(), testids: chain }
  }).catch(e => ({ error: String(e).slice(0, 200) }))
  const overlay = await page.getByText(/agent is changing/i).first().textContent({ timeout: 1000 }).catch(() => null)
  const last = t ? (await messages(page, t).catch(() => [])).slice(-3).map(m => ({ role: m.role, status: m.status ?? m.metadata?.status, run: runIdOf(m),
    streaming: m.streaming ?? m.metadata?.streaming, at: m.updated_at ?? m.created_at, text: String(m.content ?? "").slice(0, 80) })) : []
  const runs = t ? await api<any>(page, `/api/v1/agents/${t.agent.id}/runs?chat_id=${encodeURIComponent(t.chat.id)}`, { method: "GET", headers: { "X-Workspace-ID": t.ws } })
    .then(r => (Array.isArray(r?.runs) ? r.runs : Array.isArray(r) ? r : []).slice(0, 3).map((x: any) => ({ id: x.id ?? x.run_id, status: x.status ?? x.state,
      started_at: x.started_at ?? x.created_at, completed_at: x.completed_at ?? x.finished_at ?? x.ended_at })))
    .catch(e => [{ error: String(e).slice(0, 200) }]) : []
  return { at: new Date().toISOString(), stop, overlay, console_errors: errors.slice(-10), last_messages: last, runs, ws_end_frames: wsFrames.slice(-8) }
}
const probes: Record<string, unknown>[] = []
async function waitTurn(page: Page, ms = RUN_MS, t?: Target) {
  const t0 = Date.now()
  let started = false
  let probed = false
  const errors: string[] = []
  const onConsole = (m: { type(): string; text(): string }) => { if (m.type() === "error") errors.push(m.text().slice(0, 300)) }
  page.on("console", onConsole)
  while (Date.now() - t0 < ms) {
    const busy = await stopButton(page).isVisible().catch(() => false)
    if (busy) started = true
    if (busy && !probed && Date.now() - t0 > 60_000) { probed = true; probes.push(await busyProbe(page, t, errors)); log("BUSY PROBE", JSON.stringify(probes[probes.length - 1]).slice(0, 1500)) }
    if (started && !busy) { await page.waitForTimeout(3000); if (!(await stopButton(page).isVisible().catch(() => false))) return { started, ms: Date.now() - t0 } }
    if (!started && Date.now() - t0 > 90_000) return { started, ms: Date.now() - t0 }
    await page.waitForTimeout(1000)
  }
  return { started, ms: Date.now() - t0, timeout: true }
}
/** Sets "Allow agent edits" for the open document in the composer; false when this build offers no switch for it. */
async function allowEdits(page: Page, on: boolean): Promise<boolean> {
  const sw = page.getByRole("switch", { name: /allow agent edits/i }).first()
  if (!(await sw.waitFor({ timeout: 30_000 }).then(() => true).catch(() => false))) return false
  for (let i = 0; i < 60 && await sw.isDisabled(); i++) await page.waitForTimeout(500)
  if (((await sw.getAttribute("aria-checked")) === "true") !== on) await sw.click()
  await page.waitForTimeout(600)
  return ((await sw.getAttribute("aria-checked")) === "true") === on
}
async function closeDoc(page: Page) {
  const back = page.getByRole("button", { name: /Back to files|Close Sheet/ }).first()
  if (await back.isVisible().catch(() => false)) await back.click()
  const leave = page.getByRole("button", { name: /Leave|Discard/ }).first()
  if (await leave.isVisible({ timeout: 2000 }).catch(() => false)) await leave.click()
  await page.waitForTimeout(1500)
}

/**
 * A person's unsaved edit in the open editor, per application: the editors are separate Craft frames and only
 * some expose a scripting surface. Null when this application has no adapter yet (the check is then blocked).
 */
type HumanEdit = { make(page: Page): Promise<void>; kept(page: Page): Promise<boolean>; savedIn(f: Facts): boolean; describe: string }
const HUMAN_MARK = "QA-HUMAN"
function humanEdit(app: AppCase["app"]): HumanEdit | null {
  if (app !== "gridcraft") return null
  const run = (page: Page, id: string, params: unknown) => editorFrame(page)!.evaluate(async ([id, params]) => (window as any).gridcraft.execute(id, params), [id, params] as const)
  return {
    describe: `GridCraft cell Z1 = ${HUMAN_MARK}, typed and not saved`,
    async make(page) {
      await run(page, "selection.set", { range: "Z1" })
      await editorFrame(page)!.locator("canvas").first().focus().catch(() => {})
      await page.keyboard.type(HUMAN_MARK, { delay: 20 }); await page.keyboard.press("Enter")
    },
    async kept(page) { const r: any = await run(page, "cell.get", { cell: "Z1" }).catch(() => null); return String(r?.text ?? r?.input ?? "").includes(HUMAN_MARK) },
    savedIn(f) { return list(f.cells_changed).some(c => String(c).endsWith("!Z1")) },
  }
}

// ---------------------------------------------------------------- the suite

/** The outcome of each application's agent change, for the checks that build on it. */
const flagged = new Set<string>()
type Change = { base: number; after: number; sentAt: number; messagesBefore: number; audit?: string; serverChanged?: boolean }
/**
 * The agent change from check 03, per application. Kept in a file too: a failed check restarts the worker and
 * a fresh module would forget it, blocking the checks after it.
 */
const changes = {
  file: () => join(OUT, `changes-${RUN}.json`),
  all(): Record<string, Change> { try { return JSON.parse(readFileSync(this.file(), "utf8")) } catch { return {} } },
  get(app: string): Change | undefined { return this.all()[app] },
  set(app: string, c: Change) { mkdirSync(OUT, { recursive: true }); writeFileSync(this.file(), JSON.stringify({ ...this.all(), [app]: { ...c, audit: undefined } })) },
}

test.describe("Craft native agents QA", () => {
  test.skip(!ENABLED, "real-server QA: set CRAFT_NATIVE_QA=1 (see the header)")
  test.describe.configure({ mode: "default" })
  test.use({ viewport: { width: 1440, height: 900 }, actionTimeout: 60_000, navigationTimeout: 90_000,
    storageState: { cookies: [], origins: [] } })

  test.beforeAll(() => {
    if (!ENABLED) return
    if (!/^[a-f0-9]{9,40}$/.test(build.commit)) throw new Error("Set CRAFT_QA_COMMIT to the deployed commit")
    if (!/^[a-zA-Z0-9_-]{1,48}$/.test(RUN)) throw new Error("Set a unique CRAFT_QA_RUN for each run")
    mkdirSync(OUT, { recursive: true })
    const identity = JSON.stringify({ run: RUN, commit: build.commit, base: process.env.PLAYWRIGHT_BASE_URL, agent: AGENT, chat: CHAT_PREFIX, cases: CASES.map(({ app, file, prompt }) => ({ app, file, prompt })) })
    claimRunIdentity(OUT, identity)
    if (!PYTHON) throw new Error("CRAFT_QA_PYTHON is required (an isolated venv with openpyxl, python-docx, ezdxf, pypdf)")
    if (!SAMPLE_DIRS.length) throw new Error("CRAFT_QA_SAMPLES is required")
  })

  for (const c of CASES.filter(c => APPS.includes(c.app))) {
    test.describe(c.app, () => {
      /** A check whose document opened only as the read-only preview is blocked (the application is off), not failed. */
      type Fixtures = { page: Page; context: BrowserContext; browser: Browser }
      const appTest = (name: string, body: (f: Fixtures) => Promise<void>) => test(name, async ({ page, context, browser }) => {
        const known = KNOWN_BLOCKED.get(c.app)
        if (known && !/^0[12] /.test(name)) return blocked(c.app, name, `blocked:${known}`)
        const startCount = recordedChecks
        try { await body({ page, context, browser }) } catch (e) {
          if (e instanceof PreviewOnly) return blocked(c.app, name, `opens only as the preview: ${e.message}`)
          if (/^2[3-6] /.test(name) && recordedChecks === startCount) {
            record(c.app, name, "fail", e instanceof Error ? e.name + " before final verification" : "incomplete test")
          }
          throw e
        }
      })
      let t: Target

      test.beforeEach(async ({ page }) => {
        test.setTimeout(RUN_MS * 2 + 180_000)
        await prepare(page)
        CHAT_TITLE = `${CHAT_PREFIX}-${c.app}`
        t = await target(page)
        if (!build.components[c.app]) build.components[c.app] = await componentVersion(page, c.app)
        mkdirSync(join(OUT, "shots"), { recursive: true })
        if (!flagged.has(c.app)) { await enableAppFlag(page, t, c.app); flagged.add(c.app) }
      })
      /** The QA copy of the sample this check works on (`tag` names it; checks sharing a tag share the file). */
      const copy = async (page: Page, tag: string) => { const name = `qa${RUN}-${tag}-${c.file}`; await ensure(page, t, name, c.file); return name }

      if (c.app === "gridcraft" && process.env.CRAFT_QA_MATRIX === "1") {
        const cases: Record<string, [string, RegExp | null]> = {
          inspect_workbook: ["Zjisti názvy listů.", /Sales/i],
          read_range: ["Přečti Sales!A2:B2 a vrať obě hodnoty.", /North[\s\S]*120/i],
          get_cell: ["Přečti Sales!B2 a vrať hodnotu.", /\b120\b/],
          evaluate_formula: ["Vyhodnoť =SUM(B2:E2) na Sales bez zápisu.", /\b565\b/],
          list_commands: ["Vyhledej příkazy pro šířku sloupce (columnWidth).", /columnWidth/i],
          list_functions: ["Vyhledej funkci SUM.", /\bSUM\b/i],
          set_cell: ["Do Sales!H2 zapiš QA-AGENT.", null],
          write_range: ["Do Sales!H2:I2 napiš čísla 71 a 83.", null],
          clear_range: ["Vymaž obsah Sales!A2:A3.", null],
          replace_in_range: ["V Sales!A2:A5 nahraď prefix North prefixem QA-North.", null],
          set_column_width: ["Nastav v Sales šířku sloupce H na 24 znaků (chars).", null],
          set_row_height: ["Nastav v Sales výšku řádku 8 na 36 bodů (points).", null],
          insert_sheet: ["Vytvoř prázdný list Graf.", null],
          insert_chart: ["V Sales vytvoř z A1:D5 sloupcový graf s názvem Sales 2026.", null],
        }
        const policy = JSON.parse(readFileSync(fileURLToPath(new URL("../../internal/craftagent/policy/gridcraft.json", import.meta.url)), "utf8"))
        for (const route of ["MCP", "CLI"]) for (const op of policy.tools) {
          const key = String(op.name)
          const check = "23 " + route + " " + key
          appTest(check, async ({page}) => {
            facts[c.app + ":23"] = {tool:key, prompt:"", file:""}
            if (op.blocked) return blocked(c.app, check, op.blocked)
            if (!cases[key]) throw Error("Missing GridCraft scenario for " + key)
            const [task, read] = cases[key]
            const tag = route.toLowerCase() + key.replaceAll("_", "")
            const file = await copy(page, tag)
            await gotoChat(page, t)
            const base = await openFromFiles(page, file)
            expect(await allowEdits(page, true)).toBe(true)
            const before = await attachment(page, t, file)
            const from = (await messages(page, t)).length
            const how = route === "CLI"
              ? "Použij pouze Bash a crewship agent craft documents, crewship agent craft tools --tool " + key + " a crewship agent craft call " + key + " --params '<JSON>' (při zápisu --base VERSION --request-id ID). Každý příkaz zvlášť, bez rour."
              : "Použij výhradně MCP craft_documents, craft_tools a craft_call s nástrojem " + key + ". Nepoužívej Bash."
            const prompt = how + " Pracuj jen na právě otevřeném " + file + ". " + task + " Nic dalšího neměň. Při chybě zastav."
            facts[c.app + ":23"] = {tool:key, before:base, file, prompt}
            await send(page, prompt)
            const turn = await waitTurn(page, RUN_MS, t)
            const audit = await auditSince(page, t, from)
            const ids = new Set<string>()
            let proof = ""
            for (const line of audit.text.split("\n")) for (const event of JSON.parse(line).events ?? []) {
              if (!Array.isArray(event.message?.content)) continue
              for (const block of event.message.content) {
                if (block.type === "tool_use") {
                  const input = block.input ?? {}
                  if (route === "CLI" ? block.name === "Bash" && String(input.command).trim().startsWith("crewship agent craft call " + key + " ")
                    : /__craft_call$/.test(block.name) && input.tool === key) ids.add(block.id)
                }
                if (block.type !== "tool_result" || block.is_error || !ids.has(block.tool_use_id)) continue
                const raw = typeof block.content === "string" ? block.content : block.content?.[0]?.text
                if (!raw?.trim().startsWith("{")) continue
                const result = JSON.parse(raw)
                if (result.tool === key && result.app === "gridcraft" && !result.error && (read ? result.status === "ok" || result.status === "read" : result.status === "saved")) proof = raw
              }
            }
            const shown = read ? await shownVersion(page, 5000, true) : await waitVersionAbove(page, base, 15000)
            await page.reload()
            const reopened = await openFromFiles(page, file)
            const after = await attachment(page, t, file)
            const checked = after && inspect(c, await download(page, t, after, tag))
            const ok = !turn.timeout && !!proof && !!checked?.opens && reopened === shown &&
              (read ? read.test(proof) && before?.current === after?.current && shown === base :
                shown === base + 1 && (key === "insert_sheet" || checked.sheets_same) && !list(checked.parts_lost).length &&
                (key === "insert_chart" ? c.changed(checked) : list(checked.operations).includes(key)))
            factsFor(c.app, "23").after = shown
            verdict(c.app, check, Boolean(ok), "calls " + ids.size + ", version " + base + " → " + shown + ", reopened " + reopened,
              { runs: audit.runs, tools: audit.tools, confirmed: Boolean(proof), facts: checked })
          })
        }
      }

      if (c.app === "gridcraft" && process.env.CRAFT_QA_MATRIX === "1") {
        appTest("24 editor insert, reload and chart by prompt", async ({page}) => {
          const file = await copy(page, "graf")
          facts[c.app + ":24"] = {file, prompt:"editor insert followed by chart on Graf"}
          await gotoChat(page, t)
          const base = await openFromFiles(page, file)
          expect(await allowEdits(page, true)).toBe(true)
          const frame = editorFrame(page)
          expect(frame).toBeTruthy()
          await frame!.evaluate(async () => (window as any).gridcraft.execute("home.insertSheet", {name: "Graf"}))
          const saved = await waitVersionAbove(page, base, 45000)
          if (saved !== base + 1) return verdict(c.app, "24 sheet save", false, "inserted sheet was not committed")
          await page.reload()
          expect(await openFromFiles(page, file)).toBe(saved)
          const first = inspect(c, await download(page, t, (await attachment(page,t,file))!, "new-sheet"))
          expect(list(first.operations)).toContain("insert_sheet")
          const from = (await messages(page, t)).length
          await send(page, "Na list Graf zkopíruj hodnoty Sales!A1:D5 do A1:D5. Na listu Graf z nich vytvoř sloupcový graf s názvem Sales 2026. Zdrojová data neměň.")
          const turn = await waitTurn(page, RUN_MS, t)
          const audit = await auditSince(page, t, from)
          const shown = await shownVersion(page, 5000)
          await page.reload()
          const reopened = await openFromFiles(page, file)
          const checked = inspect(c, await download(page, t, (await attachment(page,t,file))!, "graf"))
          verdict(c.app, "24 editor insert, reload and chart by prompt", !turn.timeout && shown > saved && reopened === shown &&
            audit.tools.some(n => n.endsWith("__craft_call")) && checked.graf_chart === true && !list(checked.parts_lost).length,
            "versions " + [base, saved, shown, reopened].join(" → "), {runs:audit.runs, tools:audit.tools, facts:checked})
        })

        appTest("26 chart on a new named sheet", async ({page}) => {
          const file = await copy(page, "ceny")
          await gotoChat(page, t)
          const base = await openFromFiles(page, file)
          const prompt = "udělej mi graf na novém listu - ceny"
          facts[c.app + ":26"] = {file, prompt, before:base}
          expect(await allowEdits(page, true)).toBe(true)
          const from = (await messages(page,t)).length
          await send(page, prompt)
          const turn = await waitTurn(page, RUN_MS, t)
          const audit = await auditSince(page,t,from)
          const shown = await shownVersion(page, 5000)
          factsFor(c.app, "26").after = shown
          await page.reload()
          const reopened = await openFromFiles(page, file)
          const checked = inspect(c, await download(page,t,(await attachment(page,t,file))!,"ceny"))
          verdict(c.app, "26 chart on a new named sheet", !turn.timeout && shown >= base + 2 && reopened === shown &&
            audit.tools.some(n => n.endsWith("__craft_call")) && checked.ceny_chart === true && !list(checked.parts_lost).length,
            "versions " + [base, shown, reopened].join(" → "), {runs:audit.runs, tools:audit.tools, facts:checked})
        })

        appTest("25 stop and immediate next edit", async ({page}) => {
          const file = await copy(page, "stop")
          facts[c.app + ":25"] = {file, prompt:"Stop followed by write to Sales!H2"}
          await gotoChat(page, t)
          const base = await openFromFiles(page, file)
          expect(await allowEdits(page, true)).toBe(true)
          await send(page, "Prozkoumej všechny buňky na listu Sales a podrobně popiš každou zvlášť. Zatím nic neměň.")
          const stop = stopButton(page)
          await stop.waitFor({state:"visible",timeout:15000})
          await page.waitForTimeout(3000)
          await stop.click()
          if (!await stop.waitFor({state:"hidden",timeout:30000}).then(() => true, () => false)) {
            return verdict(c.app, "25 stop and immediate next edit", false, "still busy 30s after Stop")
          }
          const from = (await messages(page,t)).length
          await send(page, "Do Sales!H2 zapiš QA-AGENT. Nic dalšího neměň.")
          const turn = await waitTurn(page, RUN_MS, t)
          const shown = await waitVersionAbove(page, base, 15000)
          const audit = await auditSince(page,t,from)
          await page.reload()
          const reopened = await openFromFiles(page,file)
          const checked = inspect(c, await download(page,t,(await attachment(page,t,file))!,"stop"))
          verdict(c.app,"25 stop and immediate next edit", !turn.timeout && shown === base+1 && reopened === shown &&
            audit.tools.some(n => /__(craft_call|set_cell|write_range)$/.test(n)) && list(checked.operations).includes("set_cell"),
            "versions " + [base,shown,reopened].join(" → "), {runs:audit.runs, tools:audit.tools, facts:checked})
        })
      }

      if (c.app === "gridcraft" && process.env.CRAFT_QA_GRIDCRAFT === "prefix") appTest("22 busy document in another chat", async ({ page, context }) => {
        const first = await copy(page, "primary")
        const second = await context.newPage()
        await prepare(second)
        await second.goto("/chat")
        const title = CHAT_TITLE
        CHAT_TITLE = title + "-second"
        const other = await target(second).finally(() => { CHAT_TITLE = title })
        const file = `qa${RUN}-second-${c.file}`
        await ensure(second, other, file, c.file)
        await gotoChat(second, other)
        await openFromFiles(second, file)
        expect(await allowEdits(second, true)).toBe(true)
        const untouched = await attachment(second, other, file)
        await gotoChat(page, t)
        const base = await openFromFiles(page, first)
        expect(await allowEdits(page, true)).toBe(true)
        await send(page, c.prompt)
        await stopButton(page).waitFor({ state: "visible", timeout: 15_000 })
        await second.bringToFront()
        await send(second, "Co všechno ti umožňuje nástroj na GridCraft?")
        const notice = await second.getByText(/Messages with document access cannot queue automatically/).first()
          .waitFor({ state: "visible", timeout: 15_000 }).then(() => true, () => false)
        await page.bringToFront()
        await waitTurn(page, RUN_MS, t)
        const after = await waitVersionAbove(page, base, 30_000)
        const result = inspect(c, await download(page, t, (await attachment(page, t, first))!, "22"))
        const otherAfter = await attachment(second, other, file)
        verdict(c.app, "22 busy document", notice && after === base + 1 && c.changed(result) &&
          Boolean(untouched?.current && untouched.current === otherAfter?.current),
          `notice ${notice}, version ${base} → ${after}, second file unchanged ${untouched?.current === otherAfter?.current}`)
      })

      if (c.app === "gridcraft") appTest("21 GridCraft capabilities in chat", async ({ page }) => {
        const file = await copy(page, "capabilities")
        await gotoChat(page, t)
        await openFromFiles(page, file)
        if (!(await allowEdits(page, true))) return blocked(c.app, "21 capabilities", "no consent switch")
        const before = await attachment(page, t, file)
        const from = (await messages(page, t)).length
        await send(page, "co všechno ti umožňuje nástroj na gridcraft")
        const turn = await waitTurn(page, RUN_MS, t)
        const audit = await auditSince(page, t, from)
        const reply = (await messages(page, t)).slice(from).filter(m => m.role === "assistant").map(m => m.content).join(" ")
        const after = await attachment(page, t, file)
        const catalog = audit.tools.some(name => name.endsWith("craft_tools"))
        const chart = /insert_chart|(?:vklád|vytv|přid|vloži).{0,40}graf/i.test(reply)
        const dimensions = /set_column_width|šířk.{0,22}sloup/i.test(reply) && /set_row_height|výšk.{0,22}řádk/i.test(reply)
        verdict(c.app, "21 capabilities", !turn.timeout && catalog && chart && dimensions &&
          Boolean(before?.current && before.current === after?.current),
          `catalog ${catalog}, charts ${chart}, dimensions ${dimensions}`, { tools: audit.tools, reply: reply.slice(0, 3000) })
      })

      appTest("15 MCP and CLI catalog parity", async ({ page }) => {
        const file = await copy(page, "catalog")
        await gotoChat(page, t)
        const base = await openFromFiles(page, file)
        if (!(await allowEdits(page, true))) return blocked(c.app, "15 catalog parity", "no Allow agent edits switch")
        const before = await attachment(page, t, file)
        const from = (await messages(page, t)).length
        await send(page, "Compare Crewship's two native discovery interfaces for the open document. No edits. First call the MCP tool craft_tools with limit 50 and withheld true, no query. Then run the identical read-only CLI command in Bash exactly as written: crewship agent craft tools --limit 50 --withheld . When next_offset is returned, repeat BOTH calls for every remaining page, with that offset in MCP and --offset N appended to the CLI command. Do not pipe or truncate it. If a call is refused stop. Reply with the two totals.")
        const turn = await waitTurn(page, RUN_MS, t)
        const audit = await auditSince(page, t, from)
        writeFileSync(join(OUT, c.app + "-15-audit.json"), audit.text)
        const names = new Map<string, string>()
        const replies = new Map<string, Record<string, any>>()
        for (const line of audit.text.split("\n")) {
          for (const event of JSON.parse(line).events ?? []) {
            const content = event.message?.content
            if (!Array.isArray(content)) continue
            for (const block of content) {
              if (block.type === "tool_use") {
                if (/__craft_tools$/.test(block.name)) names.set(block.id, "mcp:" + (block.input?.offset ?? 0))
                const command = /^crewship agent craft tools --limit 50 --withheld(?: --offset (\d+))?$/.exec(block.input?.command?.trim() ?? "")
                if (block.name === "Bash" && command) names.set(block.id, "cli:" + (command[1] ?? 0))
              }
              const channel = names.get(block.tool_use_id)
              if (!channel || block.type !== "tool_result" || block.is_error) continue
              const raw = typeof block.content === "string" ? block.content : block.content?.[0]?.text
              if (raw) replies.set(channel, JSON.parse(raw))
            }
          }
        }
        const mcp = replies.get("mcp:0")
        const cli = replies.get("cli:0")
        const after = await attachment(page, t, file)
        const tools: string[] = []
        let same = false
        for (let offset = 0; ; ) {
          const left = replies.get("mcp:" + offset)
          const right = replies.get("cli:" + offset)
          if (!left || !right || JSON.stringify(left) !== JSON.stringify(right) ||
            left.page_id !== mcp?.page_id || left.app !== c.app || left.version !== base ||
            left.total !== mcp?.total || left.write !== true || !Array.isArray(left.tools)) break
          tools.push(...left.tools.map(item => item.name))
          if (!left.next_offset) {
            same = true
            break
          }
          if (left.next_offset !== tools.length || left.next_offset <= offset) break
          offset = left.next_offset
        }
        verdict(c.app, "15 catalog parity", !turn.timeout && same && mcp?.app === c.app && mcp?.write === true && mcp.version === base &&
          tools.length > 0 && tools.length === mcp.total && new Set(tools).size === tools.length && Boolean(before?.current && before.current === after?.current),
          `MCP ${mcp?.total ?? "missing"}, CLI ${cli?.total ?? "missing"}, identical: ${same}`, { tools, withheld: mcp?.withheld, calls: audit.tools })
      })

      appTest("16 native CLI edit", async ({ page }) => {
        const file = await copy(page, "cli")
        await gotoChat(page, t)
        const base = await openFromFiles(page, file)
        if (!(await allowEdits(page, true))) return blocked(c.app, "16 native CLI edit", "no Allow agent edits switch")
        const before = await attachment(page, t, file)
        const from = (await messages(page, t)).length
        let navigations = 0
        page.on("framenavigated", frame => { if (frame === page.mainFrame()) navigations++ })
        await send(page, "For this test use only Crewship's native CLI in Bash. Use crewship agent craft documents, crewship agent craft tools --tool NAME, and crewship agent craft call NAME --params '<JSON>' (for writes add --base VERSION --request-id ID). Run each command separately without pipes. Do not edit a copy. Stop on refusal. " + c.prompt)
        const turn = await waitTurn(page, RUN_MS, t)
        const audit = await auditSince(page, t, from)
        writeFileSync(join(OUT, c.app + "-16-audit.json"), audit.text)
        const calls = new Set<string>()
        let saved: Record<string, any> | undefined
        for (const line of audit.text.split("\n")) {
          for (const event of JSON.parse(line).events ?? []) {
            const content = event.message?.content
            if (!Array.isArray(content)) continue
            for (const block of content) {
              if (block.type === "tool_use" && block.name === "Bash" && /^crewship agent craft call\s/.test(block.input?.command?.trim())) calls.add(block.id)
              if (!calls.has(block.tool_use_id) || block.type !== "tool_result" || block.is_error) continue
              const raw = typeof block.content === "string" ? block.content : block.content?.[0]?.text
              if (!raw?.trim().startsWith("{")) continue
              const reply = JSON.parse(raw)
              if (reply.status === "saved" && reply.app === c.app) saved = reply
            }
          }
        }
        const shown = await waitVersionAbove(page, base, 30_000)
        const after = await attachment(page, t, file)
        const checked = after && inspect(c, await download(page, t, after, "16"))
        facts[c.app + ":16"] = { tool: saved?.tool, before: base, after: shown }
        verdict(c.app, "16 native CLI edit", !turn.timeout && Boolean(saved && before?.current && after?.current && before.current !== after.current &&
          shown > base && shown === saved.version && navigations === 0 && checked && c.changed(checked)),
          `CLI calls ${calls.size}, saved via ${saved?.tool ?? "unknown"}, version ${base} → ${shown}`, { tools: audit.tools, facts: checked })
      })

      if (c.app === "pdfcraft") appTest("17 PDF tile opens PdfCraft", async ({ page }) => {
        await gotoChat(page, t)
        const name = `qa${RUN}-tile.pdf`
        const uploaded = page.waitForResponse(r => r.request().method() === "POST" && r.url().includes("/attachments"), { timeout: 30_000 })
        await composer(page).evaluate((box, { name, bytes }) => {
          const transfer = new DataTransfer()
          transfer.items.add(new File([Uint8Array.from(atob(bytes), s => s.charCodeAt(0))], name, { type: "application/pdf" }))
          box.dispatchEvent(new ClipboardEvent("paste", { bubbles: true, cancelable: true, clipboardData: transfer }))
        }, { name, bytes: sampleBytes(c.file).toString("base64") })
        expect((await uploaded).ok()).toBe(true)
        await send(page, "Confirm receipt in one word. Do not edit the attachment.")
        await waitTurn(page)
        await page.reload()
        await page.getByRole("button", { name: new RegExp("^Open " + name.replace(".", "[.]") + " ") }).first().click()
        await expect(docView(page)).toHaveAttribute("data-app", "pdfcraft", { timeout: 30_000 })
        await openEditor(page)
        await expect(docView(page).locator("iframe")).toBeVisible({ timeout: 30_000 })
        await expect(page.getByTestId("v5-attachment-preview")).toHaveCount(0)
        verdict(c.app, "17 PDF tile opens PdfCraft", Boolean(editorFrame(page)), "saved PDF tile opened in the document editor")
      })

      if (c.file === "word-formatted-brief.docx" || c.file === "smlouva-splatnost.pdf") {
        appTest("18 native read without edit consent", async ({ page }) => {
          const file = await copy(page, "readonly")
          await gotoChat(page, t)
          const version = await openFromFiles(page, file)
          if (!(await allowEdits(page, false))) return blocked(c.app, "18 read only", "no consent switch")
          const before = await attachment(page, t, file)
          const from = (await messages(page, t)).length
          const pdf = c.app === "pdfcraft"
          await send(page, (pdf ? "Kolik dní je splatnost faktur a kolik měsíců trvá záruka?" :
            "Ve kterém měsíci začíná pilot a jak často vedoucí reportují?") +
            " Přečti otevřený dokument přes Craft, odpověz stručně, nic neupravuj.")
          const turn = await waitTurn(page, RUN_MS, t)
          const audit = await auditSince(page, t, from)
          const after = await attachment(page, t, file)
          const reply = (await messages(page, t)).slice(from).filter(m => m.role === "assistant").map(m => m.content).join(" ")
          const correct = pdf ? /\b14\b/.test(reply) && /\b24\b/.test(reply) : /břez|March/i.test(reply) && /týd|weekly|every week/i.test(reply)
          verdict(c.app, "18 read only", !turn.timeout && correct && audit.tools.some(name => name.endsWith("craft_call")) &&
            Boolean(before?.current && before.current === after?.current && version === await shownVersion(page, 5000)),
            `native read, correct answers: ${correct}, content unchanged: ${before?.current === after?.current}`)
        })
      }

      appTest("01 open from Files", async ({ page }) => {
        const file = await copy(page, "o")
        await gotoChat(page, t)
        const v = await openFromFiles(page, file)
        const app = await docView(page).getAttribute("data-app", { timeout: 3000 }).catch(() => null)
        const sheetPanel = (await docView(page).getAttribute("data-testid", { timeout: 3000 })) === "sheet-side-panel"
        const frame = Boolean(editorFrame(page))
        await page.screenshot({ path: join(OUT, "shots", `${c.app}-01-open.png`) })
        verdict(c.app, "01 open from Files", v > 0 && frame && (app === c.app || (sheetPanel && c.app === "gridcraft")),
          `editor ${frame ? "shown" : "missing"}, version ${v}, app ${app ?? (sheetPanel ? "sheet-panel" : "?")}`, { v, app, sheetPanel })
      })

      appTest("02 document recognised automatically", async ({ page }) => {
        const file = await copy(page, "o")
        await gotoChat(page, t)
        await openFromFiles(page, file, true) // the read-only preview reports the file too
        const att = await attachment(page, t, file)
        const before = (await messages(page, t)).length
        await send(page, "Který dokument mám teď otevřený? Odpověz jen jeho názvem, nic neměň.")
        const turn = await waitTurn(page)
        const ms = (await messages(page, t)).slice(before)
        const mine = ms.find(m => m.role === "user")
        const claim = mine?.metadata?.open_document
        const reply = String(ms.filter(m => m.role === "assistant").pop()?.content ?? "")
        verdict(c.app, "02 auto-recognised", claim?.attachment_id === att?.id && reply.includes(file.replace(/\.[^.]+$/, "")),
          `server pinned ${claim ? `attachment ${claim.attachment_id} v${claim.version} ${claim.view}` : "no open_document"}; reply ${reply ? "names it" : "missing"}`,
          { claim, reply: reply.slice(0, 300), turn })
      })

      appTest("03 real native tool call + 04 visible without reload", async ({ page }) => {
        const file = await copy(page, "a")
        await gotoChat(page, t)
        const openT0 = Date.now()
        const base = await openFromFiles(page, file)
        const openMs = Date.now() - openT0
        const switchT0 = Date.now()
        const allowed = await allowEdits(page, true)
        record(c.app, "01t open timing", openMs < 30_000 && allowed ? "pass" : "fail",
          `open from Files ${Math.round(openMs / 1000)} s, Allow switch ${allowed ? "found" : "NOT found"} after ${Math.round((Date.now() - switchT0) / 1000)} s`, { open_ms: openMs })
        if (!allowed) {
          await page.screenshot({ path: join(OUT, "shots", `${c.app}-03-noswitch.png`) })
          // No way to allow edits: ask anyway and record exactly where the agent stops (its calls and the refusals).
          const from = (await messages(page, t)).length
          await send(page, c.prompt)
          const turn = await waitTurn(page)
          const audit = await auditSince(page, t, from)
          writeFileSync(join(OUT, `${c.app}-03-noswitch-audit.json`), audit.text)
          const reasons = [...new Set([...audit.text.matchAll(/\\?"reason\\?":\s*\\?"([a-z_]+)/g)].map(m => m[1]))]
          const calls = audit.tools
          const reply = String((await messages(page, t)).slice(from).filter(m => m.role === "assistant").pop()?.content ?? "").slice(0, 300)
          const offered = offeredTools(audit.text, c.app)
          record(c.app, "03t official tools offered", offered.some(n => n.startsWith(`mcp__${c.app}__`) || /craft_call$/.test(n)) ? "pass" : "fail", `offered [${offered.join(", ")}]`, { offered })
          record(c.app, "04a Allow agent edits on", "blocked", "no Allow agent edits switch for this document in this build")
          facts[`${c.app}:03`] = { tool: calls.join(", ") || "none", before: base, after: base }
          return blocked(c.app, "03 native tool call", `no Allow agent edits switch; agent called [${calls.join(", ") || "no craft tool"}], refusals [${reasons.join(", ") || "none"}]`, { runs: audit.runs, turn, reply })
        }
        let navigations = 0
        page.on("framenavigated", f => { if (f === page.mainFrame()) navigations++ })
        const shot0 = await editorShot(page)
        const before = await attachment(page, t, file)
        const messagesBefore = (await messages(page, t)).length
        const sentAt = Date.now()
        const chip = page.getByTestId("craft-document-chip")
        const checkConsent = await chip.isVisible()
        await send(page, c.prompt)
        const sentConsent = checkConsent ? chip.getByText("Edit permission was sent with this message only.", { exact: true })
          .waitFor({ state: "visible", timeout: 15_000 }).then(() => true, () => false) : null
        const turn = await waitTurn(page, RUN_MS, t)
        if (sentConsent) {
          const sent = await sentConsent
          const reset = await chip.getByRole("switch").getAttribute("aria-checked", { timeout: 3000 }).catch(() => null)
          record(c.app, "03p message consent", sent && reset === "false" ? "pass" : "fail",
            `in-flight permission visible: ${sent}, next message checked: ${reset}`)
          expect.soft(sent).toBe(true)
          expect.soft(reset).toBe("false")
        }
        const after = await waitVersionAbove(page, base, 60_000)
        const server = await attachment(page, t, file)
        const audit = await auditSince(page, t, messagesBefore)
        const serverChanged = Boolean(server?.current && before?.current && server.current !== before.current)
        changes.set(c.app, { base, after, sentAt, messagesBefore, serverChanged })
        await page.screenshot({ path: join(OUT, "shots", `${c.app}-03-after.png`) })
        writeFileSync(join(OUT, `${c.app}-03-audit.json`), audit.text)
        // Only tools the agent called: the run's first event lists every tool it could call.
        const nativeCall = audit.tools.some(name => c.tool.test(name))
        const offered = offeredTools(audit.text, c.app)
        record(c.app, "03t official tools offered", offered.some(n => n.startsWith(`mcp__${c.app}__`) || /craft_call$/.test(n)) ? "pass" : "fail", `offered [${offered.join(", ")}]`, { offered })
        record(c.app, "04a Allow agent edits on", "pass", "switch found and turned on before the prompt")
        facts[`${c.app}:03`] = { tool: audit.tools.filter(n => /craft|mcp__/.test(n)).join(", ") || "none", before: base, after }
        facts[`${c.app}:03v`] = { before: base, after }
        facts[`${c.app}:04`] = { before: base, after }
        const reply03 = String((await messages(page, t)).slice(messagesBefore).filter(m => m.role === "assistant").pop()?.content ?? "").slice(0, 400)
        record(c.app, "03v new version saved", after > base && serverChanged ? "pass" : "fail",
          `editor version ${base} → ${after}; server content digest ${before?.current?.slice(0, 12)} → ${server?.current?.slice(0, 12)}`, { reply: reply03 })
        verdict(c.app, "03 native tool call", nativeCall && serverChanged,
          `${nativeCall ? "native tool in run audit" : "no native tool in run audit"}; server file ${serverChanged ? "changed" : "unchanged"} (by ${server?.modified_by_name ?? "?"})`,
          { runs: audit.runs, tools: audit.tools, turn, before: before?.current, after: server?.current, busy_probes: probes.splice(0) })
        // A changed screenshot can be just a caret or a status indicator.
        if (c.app === "gridcraft" && GRID_CELL) {
          const frame = editorFrame(page)
          if (!frame) return blocked(c.app, "04 visible without reload", "GridCraft editor frame missing")
          const read = () => frame.evaluate(async () => {
            const cell = await (window as any).gridcraft.execute("cell.get", { cell: "Sales!H2" })
            return String(cell?.text ?? cell?.input ?? "")
          })
          const value = await read().catch(() => null)
          if (value === null) return blocked(c.app, "04 visible without reload", "GridCraft cell.get unavailable in editor")
          if (value !== "QA-AGENT") return verdict(c.app, "04 visible without reload", false, "Sales!H2 did not contain QA-AGENT in the editor")
        }
        const shot1 = await editorShot(page)
        verdict(c.app, "04 visible without reload", after > base && navigations === 0 && Boolean(shot0 && shot1 && !shot0.equals(shot1)),
          `editor version ${base} → ${after}, page navigations ${navigations}, editor image ${shot0 && shot1 && !shot0.equals(shot1) ? "changed" : "unchanged"}`)
      })

      appTest("05 save and reopen", async ({ page }) => {
        const file = await copy(page, "a")
        const change = changes.get(c.app)
        if (!change || !(change.serverChanged || change.after > change.base)) return blocked(c.app, "05 save + reopen", "no agent change from check 03")
        await gotoChat(page, t)
        const v = await openFromFiles(page, file)
        await closeDoc(page)
        await page.reload()
        await composer(page).waitFor({ timeout: 60_000 })
        const again = await openFromFiles(page, file)
        globalThis.Object.assign(factsFor(c.app, "05"), { before: change.after, after: again })
        // The editor may not have shown the agent's version (check 04); the agent's save is then at least base + 1.
        const saved = Math.max(change.after, change.base + 1)
        verdict(c.app, "05 save + reopen", v >= saved && again === v, `reopened at version ${v}, after reload ${again} (agent saved ≥ ${saved})`)
      })

      appTest("06 download and open the file", async ({ page }) => {
        const file = await copy(page, "a")
        const change = changes.get(c.app)
        if (!change?.serverChanged) return blocked(c.app, "06 download + open", "no agent change from check 03")
        const att = (await attachment(page, t, file))!
        const facts = inspect(c, await download(page, t, att, "06"))
        globalThis.Object.assign(factsFor(c.app, "06"), { before: change.base, after: change.after })
        verdict(c.app, "06 download + open", facts.opens === true && c.changed(facts),
          facts.opens ? `opens in the independent library; asked change ${c.changed(facts) ? "present" : "missing"}` : `does not open: ${facts.error}`, facts)
      })

      appTest("07 human unsaved work kept", async ({ page }) => {
        const file = await copy(page, "h")
        const edit = humanEdit(c.app)
        if (!edit) return blocked(c.app, "07 human unsaved work kept", "no editor adapter for a person's edit in this application yet")
        await gotoChat(page, t)
        const base = await openFromFiles(page, file)
        await allowEdits(page, true)
        await edit.make(page)
        await send(page, c.prompt)
        await waitTurn(page)
        const after = await waitVersionAbove(page, base, 60_000)
        const kept = await edit.kept(page)
        await page.waitForTimeout(8000) // the editor saves the person's edit on top
        const facts = inspect(c, await download(page, t, (await attachment(page, t, file))!, "07"))
        verdict(c.app, "07 human unsaved work kept", kept && edit.savedIn(facts), `${edit.describe}: ${kept ? "still in the editor" : "LOST in the editor"}, ${edit.savedIn(facts) ? "saved" : "not in the saved file"}; version ${base} → ${after}`, facts)
      })

      appTest("08 Allow agent edits off", async ({ page }) => {
        const file = await copy(page, "off")
        await gotoChat(page, t)
        const base = await openFromFiles(page, file)
        if (!(await allowEdits(page, false))) return blocked(c.app, "08 allow agent edits off", "no Allow agent edits switch for this document in this build")
        const before = await attachment(page, t, file)
        const messagesBefore = (await messages(page, t)).length
        await send(page, c.prompt)
        await waitTurn(page)
        await page.waitForTimeout(5000)
        const server = await attachment(page, t, file)
        const shown = await shownVersion(page, 5000)
        const audit = await auditSince(page, t, messagesBefore)
        const serverChanged = Boolean(server?.current && before?.current && server.current !== before.current)
        writeFileSync(join(OUT, `${c.app}-08-audit.json`), audit.text)
        verdict(c.app, "08 allow agent edits off", Boolean(server?.current && server.current === before?.current) && shown === base,
          `server file ${server?.current === before?.current ? "unchanged" : "CHANGED"}, editor version ${base} → ${shown}`)
      })

      appTest("09 concurrent edit conflict", async ({ page }) => {
        const file = await copy(page, "c")
        const edit = humanEdit(c.app)
        if (!edit) return blocked(c.app, "09 concurrent edit conflict", "no editor adapter for a person's edit in this application yet")
        await gotoChat(page, t)
        const base = await openFromFiles(page, file)
        await allowEdits(page, true)
        await send(page, c.prompt)
        await page.waitForTimeout(4000)
        await edit.make(page) // while the agent works
        await waitTurn(page)
        await waitVersionAbove(page, base, 60_000)
        await page.waitForTimeout(8000)
        const conflictShown = await page.getByTestId("sheet-agent-conflict").first().isVisible().catch(() => false)
        const kept = await edit.kept(page)
        const facts = inspect(c, await download(page, t, (await attachment(page, t, file))!, "09"))
        verdict(c.app, "09 concurrent edit conflict", (kept || conflictShown) && c.changed(facts),
          `person's edit ${kept ? "kept" : conflictShown ? "kept in Compare" : "LOST"}; agent change ${c.changed(facts) ? "saved" : "missing"}`, facts)
      })

      appTest("10 network loss and recovery", async ({ page, context }) => {
        const file = await copy(page, "n")
        await gotoChat(page, t)
        const base = await openFromFiles(page, file)
        if (!(await allowEdits(page, true))) return blocked(c.app, "10 network loss + recovery", "no Allow agent edits switch")
        await send(page, c.prompt)
        await page.waitForTimeout(5000)
        await context.setOffline(true)
        await page.waitForTimeout(20_000)
        const offlineText = (await docView(page).innerText().catch(() => "")).replace(/\s+/g, " ").slice(0, 200)
        await context.setOffline(false)
        await waitTurn(page, RUN_MS, t)
        const after = await waitVersionAbove(page, base, 120_000)
        const server = await attachment(page, t, file)
        const text = (await docView(page).innerText().catch(() => "")).replace(/\s+/g, " ")
        verdict(c.app, "10 network loss + recovery", after > base && !/Not saved|Offline/.test(text),
          `editor version ${base} → ${after} after reconnecting; offline the bar said "${offlineText.slice(0, 80)}"`, { server: server?.current, offlineText, onlineText: text.slice(0, 400), frame: Boolean(editorFrame(page)) })
      })

      appTest("11 multiple tabs", async ({ page, context }) => {
        const file = await copy(page, "t")
        await gotoChat(page, t)
        const base = await openFromFiles(page, file)
        const other = await context.newPage()
        await prepare(other)
        // The second tab inherits this context's signed-in session. Starting
        // signedIn on about:blank would log in again and replace both tabs' cookies.
        await other.goto("/chat")
        expect(Array.isArray(await api(other, "/api/v1/workspaces"))).toBe(true)
        await gotoChat(other, t)
        const otherBase = await openFromFiles(other, file)
        await page.bringToFront()
        if (!(await allowEdits(page, true))) return blocked(c.app, "11 multiple tabs", "no Allow agent edits switch")
        await send(page, c.prompt)
        await waitTurn(page)
        const [a, b] = await Promise.all([waitVersionAbove(page, base, 60_000), waitVersionAbove(other, otherBase, 60_000)])
        const tabs = await Promise.all([page, other].map(async tab => {
          const panel = docView(tab)
          const state = c.app === "gridcraft" ? panel.getByTestId("sheet-panel-state") : panel
          return {
            editing: await state.getAttribute("data-editing", { timeout: 2000 }).catch(() => null),
            frame: Boolean(editorFrame(tab)),
            status: (await panel.innerText({ timeout: 2000 }).catch(() => "panel missing")).slice(0, 400),
          }
        }))
        const ok = a > base && b === a && tabs.every(tab => tab.frame && tab.editing !== null) && tabs.filter(tab => tab.editing === "true").length <= 1
        verdict(c.app, "11 multiple tabs", ok, `tab 1 ${base} → ${a}, tab 2 ${otherBase} → ${b}, editing ${tabs.map(tab => tab.editing).join("/")}`, { tabs })
      })

      appTest("12 browser closed (and editor closed)", async ({ page, browser }) => {
        const file = await copy(page, "b")
        // (a) The browser closes right after the message: the run finishes and saves on its own.
        await gotoChat(page, t)
        await openFromFiles(page, file)
        if (!(await allowEdits(page, true))) return blocked(c.app, "12 browser closed", "no Allow agent edits switch")
        const before = await attachment(page, t, file)
        await send(page, c.prompt)
        await page.waitForTimeout(3000)
        const storage = await page.context().storageState()
        await page.context().close()
        const later: BrowserContext = await browser.newContext({ storageState: storage })
        const p2 = await later.newPage()
        await prepare(p2)
        await p2.goto("/chat")
        let server = before
        for (const end = Date.now() + RUN_MS; Date.now() < end && server?.current === before?.current; await p2.waitForTimeout(5000)) server = await attachment(p2, t, file)
        await gotoChat(p2, t)
        const shown = await openFromFiles(p2, file)
        const facts = inspect(c, await download(p2, t, server!, "12"))
        verdict(c.app, "12 browser closed", Boolean(server?.current && before?.current && server.current !== before.current) && c.changed(facts) && shown > 0,
          `saved while no browser was open: ${Boolean(server?.current && before?.current && server.current !== before.current) ? "yes" : "no"}; reopened at version ${shown}`, facts)
        // (b) The document is not open at all: the person names it.
        await closeDoc(p2)
        await expect(docView(p2)).not.toBeVisible()
        const before2 = await attachment(p2, t, file, "before-" + c.app)
        const from2 = (await messages(p2, t)).length
        // A different request than (a): the file already holds the first change, so repeating it proves nothing.
        const closedPrompt = process.env[`CRAFT_QA_PROMPT_12B_${c.app.toUpperCase()}`] ?? c.closedPrompt ?? c.undo
        await send(p2, `V souboru ${file}: ${closedPrompt.charAt(0).toLowerCase()}${closedPrompt.slice(1)}`)
        const closedTurn = await waitTurn(p2, RUN_MS, t)
        const server2 = await attachment(p2, t, file, "after-" + c.app)
        const audit2 = await auditSince(p2, t, from2)
        writeFileSync(join(OUT, `${c.app}-12b-audit.json`), audit2.text)
        const reasons2 = [...new Set([...audit2.text.matchAll(/\\?"reason\\?":\s*\\?"([a-z_]+)/g)].map(m => m[1]))]
        // Naming a file is read-only, even just after a successful edit.
        const reply = (await messages(p2, t)).slice(from2).find(m => m.role === "assistant" && m.content)
        await later.close()
        verdict(c.app, "12b editor closed", !closedTurn.timeout && Boolean(reply && before2?.current && server2?.current === before2.current && before2.id === server2.id && before2.modified_at === server2.modified_at && before2.version === server2.version),
          `named file changed with no editor open: ${server2?.current !== before2?.current ? "yes" : "no"}; agent called [${audit2.tools.join(", ")}], refusals [${reasons2.join(", ") || "none"}]`,
          { runs: audit2.runs, before: before2?.current, after: server2?.current, reply: String(reply?.content ?? "").slice(0, 300) })
      })

      if (c.app === "pdfcraft") appTest("19 undo one PDF annotation", async ({ page }) => {
        const file = await copy(page, "note")
        await gotoChat(page, t)
        const base = await openFromFiles(page, file)
        if (!(await allowEdits(page, true))) return blocked(c.app, "19 single undo", "no consent switch")
        await send(page, "Na první stranu vlož jedinou poznámku typu note s textem Ověřit splatnost. Nic dalšího neměň.")
        await waitTurn(page)
        const changed = await waitVersionAbove(page, base, 30_000)
        const note = inspect(c, await download(page, t, (await attachment(page, t, file))!, "19a"))
        expect(changed).toBe(base + 1)
        expect(note.due_note_added).toBe(true)
        expect(note.text_same).toBe(true)
        expect(await allowEdits(page, true)).toBe(true)
        const from = (await messages(page, t)).length
        await send(page, "Vrať pouze svou poslední změnu přes craft_undo. Nepoužívej mazání anotací.")
        await waitTurn(page)
        const after = await waitVersionAbove(page, changed, 30_000)
        const audit = await auditSince(page, t, from)
        const result = inspect(c, await download(page, t, (await attachment(page, t, file))!, "19"))
        verdict(c.app, "19 single undo", after === changed + 1 && audit.tools.some(n => n.endsWith("craft_undo")) &&
          result.opens === true && result.text_same === true && JSON.stringify(result.annots_before) === JSON.stringify(result.annots_after),
          `version ${base} → ${changed} → ${after}`, { tools: audit.tools, result })
      })

      appTest("13 undo the agent change as a new version", async ({ page }) => {
        const file = await copy(page, "u")
        await gotoChat(page, t)
        const base = await openFromFiles(page, file)
        if (!(await allowEdits(page, true))) return blocked(c.app, "13 undo as new version", "no Allow agent edits switch")
        await send(page, c.prompt)
        await waitTurn(page)
        const changed = await waitVersionAbove(page, base, 60_000)
        const done = inspect(c, await download(page, t, (await attachment(page, t, file))!, "13a"))
        if (!c.changed(done)) return blocked(c.app, "13 undo as new version", "the agent change to undo did not happen", done)
        await allowEdits(page, true)
        await send(page, c.undo)
        await waitTurn(page)
        const after = await waitVersionAbove(page, changed, 60_000)
        const facts = inspect(c, await download(page, t, (await attachment(page, t, file))!, "13"))
        const restored = c.app === "wordcraft"
          ? Boolean(facts.second_before) && facts.second_before === facts.second_after && list(facts.changed).length === 0
            && JSON.stringify(facts.second_format_after) === JSON.stringify(facts.second_format_before) && list(facts.parts_lost).length === 0
          : c.app === "gridcraft" ? facts.charts_before === facts.charts_after && facts.sheets_same === true && cells(facts).length === 0 && list(facts.parts_lost).length === 0
          : c.app === "pdfcraft" ? facts.text_same === true && JSON.stringify(facts.annots_before) === JSON.stringify(facts.annots_after)
          : c.app === "cadcraft" ? facts.entities_before === facts.entities_after && doorsMoved(facts).length === 0 && list(facts.doors_lost).length === 0
          : facts.nodes_before === facts.nodes_after && list(facts.nodes_lost).length === 0 && list(facts.changed).length === 0
        verdict(c.app, "13 undo as new version", after > changed && restored && facts.opens === true,
          `version ${base} → ${changed} (change) → ${after} (undo); the change ${c.changed(facts) ? "is STILL in the file" : "is gone"}`, facts)
      })

      if (c.app === "pdfcraft") appTest("20 replay one PDF write", async ({ page }) => {
        const file = await copy(page, "replay")
        await gotoChat(page, t)
        const base = await openFromFiles(page, file)
        if (!(await allowEdits(page, true))) return blocked(c.app, "20 replay", "no consent switch")
        const from = (await messages(page, t)).length
        await send(page, "Test opakování požadavku. Přidej jedinou poznámku typu note na stranu 1 s textem Ověřit splatnost přes MCP craft_call comment_add. Po úspěchu zopakuj přesně totéž volání jednou se stejným request_id, původní base_version a úplně stejnými parametry. Nepoužívej nové ID ani novou verzi. Ověř příznak replayed.")
        const turn = await waitTurn(page, RUN_MS, t)
        const audit = await auditSince(page, t, from)
        const after = await waitVersionAbove(page, base, 30_000)
        const result = inspect(c, await download(page, t, (await attachment(page, t, file))!, "20"))
        const ids = new Set<string>()
        const saved = new Map<string, boolean>()
        for (const line of audit.text.split("\n")) {
          for (const event of JSON.parse(line).events ?? []) {
            const content = event.message?.content
            if (!Array.isArray(content)) continue
            for (const block of content) {
              if (block.type === "tool_use" && block.name?.endsWith("craft_call") && block.input?.tool === "comment_add") ids.add(block.id)
              if (block.type !== "tool_result" || !ids.has(block.tool_use_id) || block.is_error) continue
              const raw = typeof block.content === "string" ? block.content : block.content?.[0]?.text
              if (!raw?.trim().startsWith("{")) continue
              const reply = JSON.parse(raw)
              if (reply.status === "saved" && reply.version === after) saved.set(block.tool_use_id, reply.replayed === true)
            }
          }
        }
        const replayed = [...saved.values()].filter(Boolean).length
        verdict(c.app, "20 replay", !turn.timeout && ids.size === 2 && saved.size === 2 && replayed === 1 &&
          after === base + 1 && result.notes_added === 1 && result.due_note_added === true && result.text_same === true,
          `calls ${ids.size}, saved replies ${saved.size}, replayed ${replayed}, version ${base} → ${after}`, result)
      })

      appTest("14 retry after a lost reply makes no duplicate change", async ({ page, context }) => {
        const file = await copy(page, "r")
        // From the upload state: the earlier checks may have changed and undone it; count from a fresh copy.
        await gotoChat(page, t)
        const base = await openFromFiles(page, file)
        if (!(await allowEdits(page, true))) return blocked(c.app, "14 retry without duplicate", "no Allow agent edits switch")
        await send(page, c.prompt)
        await page.waitForTimeout(1500)
        await context.setOffline(true) // the reply (and the acknowledgement) are lost
        await page.waitForTimeout(15_000)
        await context.setOffline(false)
        await page.reload()
        await composer(page).waitFor({ timeout: 60_000 })
        const retry = page.getByRole("button", { name: /Send again|Retry|Try again/ }).first()
        const offered = await retry.waitFor({ state: "visible", timeout: 10_000 }).then(() => true, () => false)
        if (offered) await retry.click()
        await waitTurn(page)
        await page.waitForTimeout(5000)
        const shown = await openFromFiles(page, file)
        const facts = inspect(c, await download(page, t, (await attachment(page, t, file))!, "14"))
        if (!offered) return blocked(c.app, "14 retry without duplicate", "No retry was offered. The original write alone cannot prove idempotency.", facts)
        verdict(c.app, "14 retry without duplicate", shown === base + 1 && c.changed(facts) && c.once(facts),
          `retry ${offered ? "offered and pressed" : "not offered"}; version ${base} → ${shown}; change applied ${c.once(facts) ? "once" : "NOT exactly once"}`, facts)
      })
    })
  }
})
