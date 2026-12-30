// An agent without a model for the Craft package gate. The person's message, the
// run record, the run token, the sidecar and the tool route are the real ones;
// only the model that would choose the tool calls is replaced by the test.
//
//   message   sent over the product WebSocket. The agent has no model credential,
//             so the server keeps the message (with the person's consent) and starts
//             no run.
//   run       recorded over the host's internal route with the authority the server
//             kept for that message.
//   call      POST /craft/agent-tools on a real sidecar process with the run's token,
//             the same request `crewship agent craft` sends in a crew container.
//
// The host key and everything derived from it stay in this process: requests that
// carry them use fetch, because Playwright records its own requests in the trace.
import { spawn, type ChildProcess } from "node:child_process"
import { createHmac, randomUUID } from "node:crypto"
import { createServer, type AddressInfo } from "node:net"
import { DatabaseSync } from "node:sqlite"
import { expect, type APIRequestContext } from "@playwright/test"
import { trackGateRun } from "./run-lifecycle"

const origin = process.env.CRAFT_GATE_ORIGIN ?? ""
const workspace = process.env.CRAFT_GATE_WORKSPACE ?? ""
const database = process.env.CRAFT_GATE_LEGACY_DB ?? ""
const sidecarBinary = process.env.CRAFT_GATE_SIDECAR ?? ""
const hostKey = process.env.CRAFT_GATE_INTERNAL_TOKEN ?? ""
// The browser this worker starts later does not need it. Playwright's main process
// loads this file too and has to keep it for the workers it starts.
if (process.env.TEST_WORKER_INDEX !== undefined) delete process.env.CRAFT_GATE_INTERNAL_TOKEN

const query = `workspace_id=${encodeURIComponent(workspace)}`

export interface GateAgent { id: string; slug: string; name: string; crewId: string }

/** The answer of one agent tool request: internal/craftagent Outcome, or the documents and create replies. */
export interface ToolReply {
  http: number
  status?: string
  version?: number
  base_version?: number
  page_id?: string
  app?: string
  name?: string
  result?: unknown
  documents?: { page_id: string; app: string; version: number; write: boolean; source: string }[]
  refusal?: { reason: string; message?: string; hint?: string; retry?: string; detail?: Record<string, unknown> }
}

export interface AgentRun {
  tool(op: "documents" | "create" | "tools" | "call" | "undo", args?: Record<string, unknown>): Promise<ToolReply>
  /** The same request with a token this server never issued. */
  forged(op: "documents" | "call", args?: Record<string, unknown>): Promise<ToolReply>
  /** The run's documents. An empty list fails with the reason of the run's other tools; the gate prints the server's check. */
  documents(expected: { page_id: string; write: boolean; app?: string }): Promise<void>
  finish(): Promise<void>
}

// internal/auth/internaltoken. A mismatch is refused by the sidecar and the host.
const mac = (key: string, context: string, parts: string[]) => createHmac("sha256", key).update(`${context}\0${parts.join("\0")}`).digest("hex")
const runKey = (crew: string) => mac(hostKey, "crewship agent-run key v2", [workspace, crew])
const crewToken = (crew: string) => `crwv1.${workspace}.${crew}.${mac(hostKey, "crewship internal-token crew binding v1", [workspace, crew])}`
const runToken = (agent: GateAgent, run: string) =>
  ["agtv2", ...[workspace, agent.id, run].map((id) => Buffer.from(id).toString("base64url")),
    mac(runKey(agent.crewId), "crewship internal-token agent-run binding v2", [workspace, agent.id, run])].join(".")

/** An agent of the demo seed that belongs to a crew and has no model credential. */
export async function gateAgent(api: APIRequestContext, index = 0): Promise<GateAgent> {
  expect(origin && workspace && database && sidecarBinary && hostKey, "the gate passes its server, database, sidecar and host key").toBeTruthy()
  expect(new URL(origin).hostname, "an agent without a model runs only against the gate's own server").toBe("127.0.0.1")
  const response = await api.get(`/api/v1/agents?${query}`)
  expect(response.status(), "list agents").toBe(200)
  const body = await response.json() as unknown
  const list = (Array.isArray(body) ? body : (body as { agents: unknown[] }).agents) as { id: string; slug: string; name: string; crew_id?: string | null }[]
  const found = list.filter((agent) => agent.crew_id)[index]
  expect(found, `the demo seed has crew agent ${index}`).toBeTruthy()
  const agent = { id: found.id, slug: found.slug, name: found.name, crewId: found.crew_id! }
  await expectNoModel(api, agent)
  return agent
}

/** A message to an agent with a model credential would start a real model run. */
async function expectNoModel(api: APIRequestContext, agent: GateAgent) {
  const readiness = await api.get(`/api/v1/agents/${encodeURIComponent(agent.id)}/credential-readiness?${query}`)
  expect(readiness.status(), "model credential readiness").toBe(200)
  const { model_credential } = await readiness.json() as { model_credential: { state: string } }
  expect(model_credential.state, `${agent.slug} must have no model credential`).toBe("missing")
}

export async function openChat(api: APIRequestContext, agent: GateAgent): Promise<string> {
  const response = await api.post(`/api/v1/agents/${encodeURIComponent(agent.id)}/chats?${query}`, { data: { origin: "UI" } })
  expect(response.status(), "create chat").toBe(201)
  return (await response.json() as { id: string }).id
}

/** What the person lets the agent do with this message: "Allow agent edits", or only the document open beside the chat. */
export type MessageDocument = { allowEdits: { pageId: string; version: string } } | { open: { pageId: string; version: string } }

/** Sends one message as the person. Returns its id once the server kept it without starting a run. */
async function sendMessage(api: APIRequestContext, agent: GateAgent, chat: string, content: string, document?: MessageDocument): Promise<string> {
  await expectNoModel(api, agent)
  const issued = await api.get(`/api/v1/ws-token?${query}`)
  expect(issued.status(), "WebSocket ticket").toBe(200)
  const ticket = (await issued.json() as { token: string }).token
  const metadata = !document ? {} : "allowEdits" in document
    ? { artifact_refs: [{ page_id: document.allowEdits.pageId, version: document.allowEdits.version }] }
    : { open_document: { page_id: document.open.pageId, version: Number(document.open.version) } }
  return new Promise<string>((resolve, reject) => {
    const socket = new WebSocket(origin.replace(/^http/, "ws") + "/ws")
    let saved = ""
    const finish = (error?: string) => {
      clearTimeout(timer)
      socket.onclose = null
      socket.close()
      if (error) reject(new Error(error))
      else resolve(saved)
    }
    const timer = setTimeout(() => finish("the server did not answer the message in 60 s"), 60_000)
    socket.onerror = () => finish("chat WebSocket failed")
    socket.onclose = () => finish("chat WebSocket closed early")
    socket.onopen = () => {
      socket.send(JSON.stringify({ type: "auth", token: ticket }))
      socket.send(JSON.stringify({ type: "subscribe", channel: `session:${chat}` }))
      socket.send(JSON.stringify({ type: "send_message", channel: `agent:${agent.id}`, payload: { session_id: chat, content, metadata, defer_on_missing_credential: true } }))
    }
    socket.onmessage = (event) => {
      const frame = JSON.parse(String(event.data)) as { type?: string; payload?: unknown }
      if (frame.type === "error" || frame.type === "session_revoked") return finish(`chat refused the message: ${String(event.data).slice(0, 300)}`)
      if (frame.type !== "chat_event") return
      const payload = (typeof frame.payload === "string" ? JSON.parse(frame.payload) : frame.payload) as { type?: string; content?: string; metadata?: Record<string, unknown> }
      if (payload.type === "user_message" && payload.content === content) saved = String(payload.metadata?.message_id ?? "")
      if (payload.type === "error") {
        if (saved && payload.metadata?.reason === "model_credential_missing" && payload.metadata.message_id === saved) return finish()
        return finish(`the message was not kept: ${String(payload.content).slice(0, 300)}`)
      }
      if (payload.type === "text" || payload.type === "tool_call" || payload.type === "done") finish(`the message started a run (${payload.type})`)
    }
  })
}

/** The authority the server kept with the waiting message. It names a sign-in, so it is never printed. */
function keptAuthority(chat: string, message: string): unknown {
  const db = new DatabaseSync(database, { readOnly: true })
  try {
    const row = db.prepare("SELECT authority FROM chat_credential_waits WHERE chat_id=? AND message_id=?").get(chat, message) as { authority?: string } | undefined
    if (!row?.authority) throw new Error("the server kept no authority with the message")
    return JSON.parse(row.authority)
  } finally {
    db.close()
  }
}

async function host(method: string, path: string, body: unknown, signal?: AbortSignal): Promise<void> {
  const response = await fetch(origin + path, { method, signal, headers: { "Content-Type": "application/json", "X-Internal-Token": hostKey }, body: JSON.stringify(body) })
  const text = await response.text()
  if (!response.ok) throw new Error(`${method} ${path.replace(/runs\/.*/, "runs/…")}: HTTP ${response.status} ${text.slice(0, 300)}`)
}

async function freePort(): Promise<number> {
  const server = createServer()
  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve))
  const { port } = server.address() as AddressInfo
  await new Promise((resolve) => server.close(resolve))
  return port
}

/** A crew's sidecar process outside a container, configured on stdin as the server configures it. */
export class Sidecar {
  /** An agent works on one run at a time, so a test that fails must not leave its run open. */
  private open?: () => Promise<void>

  private constructor(private readonly process: ChildProcess, private readonly address: string, readonly agent: GateAgent) {}

  static async start(agent: GateAgent): Promise<Sidecar> {
    const address = `127.0.0.1:${await freePort()}`
    const child = spawn(sidecarBinary, ["--addr", address], { stdio: ["pipe", "pipe", "pipe"], env: { NODE_ENV: process.env.NODE_ENV, PATH: process.env.PATH, HOME: process.env.HOME } })
    let log = ""
    child.stderr!.on("data", (chunk: Buffer) => { log = (log + chunk.toString()).slice(-2000) })
    const ready = new Promise<void>((resolve, reject) => {
      const timer = setTimeout(() => reject(new Error(`the sidecar did not start in 30 s: ${log}`)), 30_000)
      child.stdout!.on("data", (chunk: Buffer) => { if (chunk.toString().includes("SIDECAR_READY")) { clearTimeout(timer); resolve() } })
      child.once("error", (error) => { clearTimeout(timer); reject(error) })
      child.once("exit", (code) => { clearTimeout(timer); reject(new Error(`the sidecar ended with ${code}: ${log}`)) })
    })
    child.stdin!.end(JSON.stringify({
      credentials: [],
      ipc: {
        base_url: origin, token: crewToken(agent.crewId), agent_run_key: runKey(agent.crewId), craft_sheet_enabled: true,
        agent_id: agent.id, agent_slug: agent.slug, crew_id: agent.crewId, workspace_id: workspace, chat_id: "", container_id: "",
      },
    }))
    try { await ready } catch (error) { child.kill("SIGKILL"); throw error }
    return new Sidecar(child, address, agent)
  }

  async stop(): Promise<void> {
    try {
      await this.open?.()
    } finally {
      if (this.process.exitCode === null && this.process.signalCode === null) {
        const ended = new Promise((resolve) => this.process.once("exit", resolve))
        this.process.kill("SIGTERM")
        const timer = setTimeout(() => this.process.kill("SIGKILL"), 10_000)
        await ended
        clearTimeout(timer)
      }
    }
  }

  /** The person sends `content`; the run it would have started is recorded and handed to the test. */
  async run(api: APIRequestContext, chat: string, content: string, document?: MessageDocument): Promise<AgentRun> {
    if (this.open) throw new Error("Finish the previous gate run before starting another")
    const message = await sendMessage(api, this.agent, chat, content, document)
    const id = `gate_${randomUUID().replaceAll("-", "")}`
    await host("POST", "/api/v1/internal/runs", {
      id, agent_id: this.agent.id, chat_id: chat, workspace_id: workspace, trigger_type: "USER", host_chat_work: true,
      human_authority: keptAuthority(chat, message), trigger_message_id: message,
    })
    const path = `/api/v1/internal/runs/${id}`
    const turn = trackGateRun(
      phase => host("PATCH", path, { status: "RUNNING", host_chat_proof: { phase } },
        phase === "heartbeat" ? AbortSignal.timeout(5_000) : undefined),
      async exit => {
        await host("PATCH", path, {
          status: exit ? "FAILED" : "COMPLETED", host_chat_proof: { phase: "finish", observed_exit: exit },
          completed_at: new Date().toISOString(), exit_code: exit,
        })
        this.open = undefined
      },
    )
    // Register cleanup before startup. A failed assertion must also release this run.
    this.open = turn.fail
    await turn.start()
    const token = runToken(this.agent, id)
    const send = async (bearer: string, op: string, args: Record<string, unknown>): Promise<ToolReply> => {
      const response = await fetch(`http://${this.address}/craft/agent-tools`, {
        method: "POST", headers: { "Content-Type": "application/json", Authorization: `Bearer ${bearer}` }, body: JSON.stringify({ op, ...args }),
      })
      return { http: response.status, ...await response.json() as object }
    }
    return {
      tool: (op, args = {}) => send(token, op, args),
      documents: async (expected) => {
        const { documents } = await send(token, "documents", {})
        let why = ""
        if (!documents?.length) {
          why = `none; craft_tools answers ${(await send(token, "tools", {})).refusal?.reason ?? "with tools"}`
          // Changes nothing. When binding refused, the server logs the number of the check (craft-package-gate.sh prints it).
          await fetch(`${origin}/api/v1/internal/craft-native/chat-run`, {
            method: "POST", body: JSON.stringify({ operation: "prewarm" }),
            headers: { "Content-Type": "application/json", "X-Internal-Token": crewToken(this.agent.crewId), Authorization: `Bearer ${token}` },
          }).then((response) => response.arrayBuffer()).catch(() => {})
        }
        expect(documents, `the run's document: ${why || "listed"}`).toMatchObject([expected])
      },
      forged: (op, args = {}) => send(token.slice(0, -1) + (token.endsWith("0") ? "1" : "0"), op, args),
      finish: turn.finish,
    }
  }
}

/** One write by the agent, with a fresh request id. */
export const write = (run: AgentRun, tool: string, params: object, base: string, doc?: string) =>
  run.tool("call", { tool, params, base_version: Number(base), request_id: randomUUID(), ...(doc ? { doc } : {}) })

export const read = (run: AgentRun, tool: string, params: object = {}, doc?: string) => run.tool("call", { tool, params, ...(doc ? { doc } : {}) })

/** Fails with the agent's own answer: the reason and message it would act on. */
export function expectSaved(reply: ToolReply, after: string): string {
  expect(reply, `the agent's write: ${JSON.stringify(reply.refusal ?? reply.status)}`).toMatchObject({ http: 200, status: "saved", base_version: Number(after) })
  expect(reply.version!, "a new version").toBeGreaterThan(Number(after))
  return String(reply.version)
}

/** A refusal must name its reason and tell the agent in words what happened and what to do. */
export function expectRefused(reply: ToolReply, reason: string) {
  expect(reply.status, `the agent's write must be refused with ${reason}`).toBe("refused")
  expect(reply.refusal?.reason).toBe(reason)
  expect(reply.refusal?.message, "the refusal says what happened").toBeTruthy()
  expect(reply.refusal?.retry, "the refusal says whether to try again").toBeTruthy()
}
