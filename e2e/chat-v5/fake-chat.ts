import { randomUUID } from "node:crypto"
import type { Page, Route, WebSocketRoute } from "@playwright/test"

/**
 * A scripted chat backend for the Chat v5 browser tests (PRD kap. 12).
 *
 * The app runs against the real server (session, workspace, agents), but one
 * fixture chat is answered here: its REST reads and writes through page.route,
 * and its frames on the real /ws socket through routeWebSocket. Frames that
 * name the fixture chat (channel `session:<id>` or payload `session_id`) are
 * answered locally; every other frame is forwarded to the real server, so the
 * rest of the app keeps its live socket. No model and no credential is used:
 * a run is "running" until the test calls finishRun().
 */

export interface FixtureAgent { id: string; slug: string; name: string; crewId?: string }
export interface FixtureScope { agent: FixtureAgent; humanId: string; workspaceId: string }

type Role = "user" | "assistant" | "system"
interface Superseded { reason: "answer_again" | "edit"; by_run_id: string; at: string }
interface Message {
  id: string
  role: Role
  content: string
  ts: string
  run_id?: string
  author_user_id?: string
  metadata?: Record<string, unknown>
  parts?: Array<{ type: string; content: string }>
  superseded?: Superseded
}
interface QueueItem { id: string; content: string; state: "queued" | "paused" | "starting"; created_at: string; client_message_id?: unknown }
interface CredentialWait { message_id: string; created_at: string }
interface Run { id: string; question?: string }
interface Approval { id: string; runId: string; triggerId: string; summary: string; audience: string; preview: string; status: "pending" | "approved" | "rejected"; answeredAt?: string }
type Frame = { type?: string; channel?: string; payload?: unknown }

const at = () => new Date().toISOString()

/** A minimal one-page PDF (pdf.js rebuilds the cross-reference table it leaves out). */
const ONE_PAGE_PDF = "%PDF-1.4\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n2 0 obj<</Type/Pages/Kids[3 0 R]/Count 1>>endobj\n3 0 obj<</Type/Page/Parent 2 0 R/MediaBox[0 0 200 260]>>endobj\ntrailer<</Root 1 0 R>>\n%%EOF\n"

/** The signed-in user, the workspace and the first chat-capable agent of the seeded instance. */
export async function fixtureScope(page: Page): Promise<FixtureScope> {
  const session = await page.request.get("/api/auth/session")
  if (!session.ok()) throw new Error(`session: ${session.status()}`)
  const humanId = (await session.json()).user?.id
  const workspaces = await page.request.get("/api/v1/workspaces")
  if (!workspaces.ok()) throw new Error(`workspaces: ${workspaces.status()}`)
  const workspaceId = (await workspaces.json())[0]?.id
  const agents = await page.request.get(`/api/v1/agents?workspace_id=${encodeURIComponent(workspaceId)}`)
  if (!agents.ok()) throw new Error(`agents: ${agents.status()}`)
  const agent = (await agents.json()).find((a: { id?: string; slug?: string; current_user_can_chat?: boolean }) => a.id && a.slug && a.current_user_can_chat !== false)
  if (typeof humanId !== "string" || typeof workspaceId !== "string" || !agent) throw new Error("the offline seed must have a user, a workspace and a chat-capable agent")
  return { agent: { id: agent.id, slug: agent.slug, name: agent.name ?? agent.slug, crewId: agent.crew_id }, humanId, workspaceId }
}

export class FakeChat {
  readonly chatId: string
  /** The title the chat list shows for this chat. */
  title = "Chat v5 browser fixture"
  /** Live and superseded transcript rows, in order. */
  private rows: Message[] = []
  private revision = 0
  private run: Run | null = null
  private lastStatus: "completed" | "stopped" | "idle" = "idle"
  private queue: QueueItem[] = []
  private waits: CredentialWait[] = []
  private sockets = new Set<WebSocketRoute>()
  private seq = 0

  /** Every send_message frame the page sent for this chat. */
  readonly sends: Record<string, unknown>[] = []
  /** Every cancel_message frame. */
  readonly cancels: Record<string, unknown>[] = []
  /** Bodies of POST …/answer-again and …/edit-last. */
  readonly answerAgainPosts: Record<string, unknown>[] = []
  readonly editLastPosts: Record<string, unknown>[] = []
  /** Files recorded on seeded messages, and the preview reads the page made. */
  private attachments: { id: string; content_type: string }[] = []
  readonly previewReads: string[] = []
  /** Bodies of PATCH …/chats/{id} (Rename). */
  readonly renames: Record<string, unknown>[] = []
  /** The `q` of every title search the list sent (lower case). */
  readonly titleSearches: string[] = []
  /** Resume frames answered (each sends the run state at the revision of that moment). */
  resumes = 0
  /** POST /api/v1/agents/{id}/chats/start calls (new chat page). */
  startPosts = 0
  /** The bodies of the start calls this chat accepted (JSON fields, or the form fields and the file name). */
  readonly starts: Record<string, unknown>[] = []
  /** The new chat page's first send is accepted and becomes this chat (otherwise it answers 503). */
  acceptStart = false
  /** Names of the files the page uploaded to this chat (the paperclip, drop and paste path). */
  readonly uploads: string[] = []
  /** What the running reply has streamed so far; saved as a stopped (interrupted) partial when Stop is pressed. */
  private partial = ""
  /** The model credential is missing: sends with defer_on_missing_credential are kept, not run (B9). */
  credentialMissing = false
  /** The next resume finds the run already finished: its answer is saved, nothing is replayed. */
  finishBeforeResume: string | null = null
  /** What GET …/execution-profile answers (P13: only a trusted chat has the side panel). */
  executionProfile: "trusted" | "restricted" = "trusted"
  /** Whole-run approvals the chat's decision route lists (K3). */
  private approvals: Approval[] = []
  /** Bodies of POST …/decisions/run_approval/{id}/answer. */
  readonly approvalAnswers: Record<string, unknown>[] = []
  /** Every socket the page opened for this chat's group, and whether new ones are refused (connection lost). */
  private routes = new Map<WebSocketRoute, WebSocketRoute>()
  private offline = false
  /** The number of the last frame of a turn, and the frames of the turn that has not ended. */
  private frameSeq = 0
  private recorded: ({ seq: number } & Record<string, unknown>)[] | null = null

  constructor(readonly scope: FixtureScope, chatId = `e2e-chat-v5-${randomUUID()}`) {
    this.chatId = chatId
  }

  get url(): string {
    return `/chat/${encodeURIComponent(this.scope.agent.slug)}?session=${encodeURIComponent(this.chatId)}`
  }

  get running(): boolean { return this.run !== null }

  /** Seed a finished exchange. */
  exchange(question: string, answer: string): this {
    const run = this.nextId("run")
    this.push({ id: this.nextId("u"), role: "user", content: question, ts: at(), author_user_id: this.scope.humanId })
    this.push({ id: this.nextId("a"), role: "assistant", content: answer, ts: at(), run_id: run })
    this.lastStatus = "completed"
    return this
  }

  /**
   * Seed a finished exchange whose question carried files (V15): the text ends
   * with the attachment block and the saved row records each file under
   * metadata.attachments, the way a native-attachments send is saved.
   */
  exchangeWithFiles(question: string, files: { name: string; type: string; size: number }[], answer: string): this {
    const run = this.nextId("run")
    const records = files.map((file, i) => {
      const id = `att_${this.seq + i + 1}`
      return { id, filename: file.name, content_type: file.type, size_bytes: file.size, path: `attachments/${this.chatId}/${id}/${file.name}`, preview_url: `/api/v1/agents/${this.scope.agent.id}/chats/${this.chatId}/attachments/${id}` }
    })
    const lead = records.length === 1
      ? "I've attached a file to this message. The path is relative to your working directory:"
      : `I've attached ${records.length} files to this message. The paths are relative to your working directory:`
    const content = `${question}\n\n${lead}\n\n${records.map(r => `- ${r.path}`).join("\n")}`
    this.attachments.push(...records)
    this.push({ id: this.nextId("u"), role: "user", content, ts: at(), author_user_id: this.scope.humanId, metadata: { attachments: records } })
    this.push({ id: this.nextId("a"), role: "assistant", content: answer, ts: at(), run_id: run })
    this.lastStatus = "completed"
    return this
  }

  /** The ids of the seeded files, in the order they were given (the ids depend on what was seeded before). */
  get attachmentIds(): string[] { return this.attachments.map(a => a.id) }

  /** Another tab wrote to the chat without this page hearing about it. */
  changeElsewhere(): void { this.revision++ }

  /** The transcript revision the server would report now. */
  get revisionNow(): number { return this.revision }

  /** A run that started before the page opened (another tab, another device). */
  beginRun(question: string): void {
    if (this.run) throw new Error("a run is already going")
    this.startRun(question, {})
  }

  /**
   * Answer this chat on the page. Pass further chats to let one page switch between them (A, B, A):
   * REST and socket frames go to the chat that owns them, and the agent's chat list shows all of them.
   */
  async install(page: Page, ...others: FakeChat[]): Promise<void> {
    const group = [this, ...others]
    await page.route("**/api/v1/**", async route => {
      const request = route.request(), path = new URL(request.url()).pathname
      if (path === `/api/v1/agents/${this.scope.agent.id}/chats` && request.method() === "GET") {
        // The server's title search (`q`): a case-insensitive match on the session title.
        const params = new URL(request.url()).searchParams
        const chatId = params.get("chat_id")
        const q = params.get("q")?.toLowerCase()
        if (q) this.titleSearches.push(q)
        return route.fulfill({ status: 200, json: group.filter(chat => (!chatId || chat.chatId === chatId) && (!q || chat.title.toLowerCase().includes(q))).map(chat => chat.listRow()) })
      }
      if (path === `/api/v1/agents/${this.scope.agent.id}/chats/start` && request.method() === "POST") {
        await (group.find(chat => chat.acceptStart) ?? this).onRequest(route)
        return
      }
      for (const chat of group) if (await chat.onRequest(route)) return
      // fallback, not continue: a route a spec adds for other calls (the
      // panel preference store) still sees them; without one it goes to the server.
      return route.fallback()
    })
    await page.routeWebSocket(url => url.pathname === "/ws" || url.pathname.endsWith("/ws"), ws => FakeChat.onGroupSocket(group, ws))
  }

  private listRow() {
    return {
      id: this.chatId, agent_id: this.scope.agent.id, workspace_id: this.scope.workspaceId,
      title: this.title, mode: "CHAT", kind: "direct", origin: "UI", visibility: "private",
      created_by_caller: true, caller_participates: true, caller_can_write: true,
      status: this.run ? "RUNNING" : "IDLE", message_count: this.live().length, started_at: "2026-12-02T00:00:00Z",
    }
  }

  // ── runs ────────────────────────────────────────────────────────────────

  /** A piece of the running reply as the server streams it (no row is saved until finishRun). */
  streamText(chunk: string): void {
    const run = this.run
    if (!run) throw new Error("no run to stream")
    this.partial += chunk
    this.event("text", chunk, { run_id: run.id })
  }

  /** Send a context update on the same socket, after all preceding text. */
  reportContext(tokens: number): void {
    if (!this.run) throw new Error("no run to report")
    this.event("context_report", "", { run_id: this.run.id, prompt_tokens: tokens })
  }

  /** End the current run with `answer`, the way the server does: text, then done. */
  finishRun(answer: string): void {
    const run = this.run
    if (!run) throw new Error("no run to finish")
    const id = this.nextId("a")
    this.push({ id, role: "assistant", content: answer, ts: at(), run_id: run.id })
    this.run = null
    this.partial = ""
    this.lastStatus = "completed"
    this.event("text", answer, { run_id: run.id })
    this.event("done", "", { message_id: id, run_id: run.id, replied_at: at() })
    // B4 rule 1: a successful run starts the first queued item.
    const next = this.queue.find(item => item.state === "queued")
    if (next) {
      this.queue = this.queue.filter(item => item !== next)
      this.startRun(next.content, { echo: true, sentAs: next.client_message_id, queueItem: next.id })
    }
    this.broadcastQueue()
  }

  /**
   * End the current run with an error, the way a failed run does: the error is
   * saved as a system row, the live error frame carries the run id but not the
   * saved row's id (so the page knows the turn only by its own id), and a
   * terminal done follows.
   */
  failRun(error: string): string {
    const run = this.run
    if (!run) throw new Error("no run to fail")
    const id = this.nextId("err")
    // Every system row the server saves for a failed run carries its error part
    // (internal/chatbridge/bridge.go, internal/server/server_lifecycle.go).
    this.push({ id, role: "system", content: error, ts: at(), run_id: run.id, parts: [{ type: "error", content: error }] })
    this.run = null
    this.partial = ""
    this.lastStatus = "completed"
    // The server's failed-run shape (internal/ws/client.go): the error, then a terminal done without a message id.
    this.event("error", error, { run_id: run.id })
    this.event("done", "", {})
    return id
  }

  /** A credential was added: each kept message runs once, as a resend (B9). */
  credentialAdded(): void {
    this.credentialMissing = false
    const waits = this.waits
    this.waits = []
    this.broadcastQueue()
    for (const wait of waits) {
      this.rows = this.rows.filter(row => row.id !== `notrun-${wait.message_id}`)
      this.startRun(undefined, {})
    }
  }

  /**
   * The person's message is saved and its run waits for a whole-run approval (K3):
   * no reply yet, one pending decision anchored to that message and run.
   */
  awaitApproval(question: string, card: { summary: string; audience: string; preview: string }): this {
    const triggerId = this.nextId("u")
    this.push({ id: triggerId, role: "user", content: question, ts: at(), author_user_id: this.scope.humanId })
    this.approvals.push({ id: this.nextId("approval"), runId: this.nextId("run"), triggerId, ...card, status: "pending" })
    return this
  }

  /** A model_retry event on the running reply (B3), as the runtime adapters send it. */
  modelRetry(retry: { runtime: string; attempt: number; max_attempts: number; reason: string; status: number; delay_ms: number }): void {
    const run = this.run
    if (!run) throw new Error("no run to retry")
    this.event("model_retry", "", { ...retry, run_id: run.id })
  }

  /** The connection drops: every open socket closes and new ones are refused until reconnect(). */
  dropConnection(): void {
    this.offline = true
    for (const [ws, server] of this.routes) {
      try { void ws.close(); void server.close() } catch { /* already closed */ }
    }
    this.routes.clear()
    this.sockets.clear()
  }

  /** The server is reachable again. */
  reconnect(): void { this.offline = false }

  private approvalRef(a: Approval) {
    const pending = a.status === "pending"
    return {
      event_id: `decision:${a.id}`, operation_id: "", kind: "decision", verb: "asked",
      entity: { id: a.id, identifier: "", workspace_id: this.scope.workspaceId },
      provenance: { actor: { type: "system", id: "crew-whole-run-approval" }, at: at() },
      anchor: { trigger_message_id: a.triggerId, run_id: a.runId, run_status: pending ? "waiting_for_approval" : "running" },
      revision_at_action: { revision: this.revision, aggregate_revision: this.revision },
      decision: {
        schema_version: 1, source: { type: "run_approval", id: a.id, version: pending ? "v1" : "v2" }, decision_type: "whole_run_approval", status: a.status,
        title: "crew-whole-run-approval: RequireWhen predicate matched", fields: [], expires_at: null,
        allowed_actions: pending ? ["view", "approve", "reject"] : ["view"],
        resolution: pending ? null : { answered_by: this.scope.humanId, answered_at: a.answeredAt ?? at(), values: {} },
        action_summary: a.summary, audience: a.audience, action_preview: a.preview,
      },
    }
  }

  /** The saved echo names the send and the queue item it came from, as the server's does (bridge.go broadcastUserMsgAs). */
  private echo(content: string, id: string, sentAs?: unknown, queueItem?: string): void {
    this.event("user_message", content, {
      author_user_id: this.scope.humanId, message_id: id,
      ...(queueItem ? { queue_item_id: queueItem } : {}), ...(sentAs ? { client_message_id: sentAs } : {}),
    })
  }

  private startRun(question: string | undefined, { echo, sentAs, queueItem }: { echo?: boolean; sentAs?: unknown; queueItem?: string }): Run {
    const run: Run = { id: this.nextId("run"), question }
    if (question !== undefined) {
      const id = this.nextId("u")
      this.push({ id, role: "user", content: question, ts: at(), author_user_id: this.scope.humanId })
      if (echo) this.echo(question, id, sentAs, queueItem)
    }
    this.run = run
    this.event("status", "Thinking…", { run_id: run.id })
    return run
  }

  // ── REST ────────────────────────────────────────────────────────────────

  /** Answers the request when it belongs to this chat; false leaves it to the next chat or the real server. */
  private async onRequest(route: Route): Promise<boolean> {
    const request = route.request(), url = new URL(request.url()), path = url.pathname, method = request.method()
    const chat = `/api/v1/chats/${this.chatId}`
    const agentChat = `/api/v1/agents/${this.scope.agent.id}/chats/${this.chatId}`
    const json = async (status: number, body: unknown) => { await route.fulfill({ status, json: body }); return true }

    if (path === `/api/v1/agents/${this.scope.agent.id}/chats/start` && method === "POST") {
      // The new chat page's first send, routed here by install() to the chat that accepts it.
      this.startPosts++
      if (!this.acceptStart) return json(503, { error: "browser fixture: not started" })
      return this.onStart(route)
    }
    if (path === `${chat}/messages` && method === "GET") {
      // versions=1: the whole transcript with replaced answers; versions=superseded: only the replaced answers.
      const versions = url.searchParams.get("versions")
      const messages = versions === "1" ? this.rows : versions === "superseded" ? this.rows.filter((row) => !!row.superseded) : this.live()
      return json(200, { messages, revision: this.revision, run_state: this.runState() })
    }
    if (path === `${chat}/execution-profile`) return json(200, { mode: this.executionProfile, audience: "private" })
    if (path === `${chat}/participants`) return json(200, { participants: [] })
    if (path === `${chat}/document-results`) return json(200, { results: [] })
    if (path === `${chat}/decisions` && method === "GET") {
      return json(200, { contract_version: 1, reset: true, next_cursor: "", snapshot_id: `snapshot-${this.revision}`, snapshot_complete: true, has_more: false, refs: this.approvals.map(a => this.approvalRef(a)) })
    }
    const approval = this.approvals.find(a => path === `${chat}/decisions/run_approval/${a.id}/answer`)
    if (approval && method === "POST") {
      const body = (request.postDataJSON() ?? {}) as Record<string, unknown>
      this.approvalAnswers.push(body)
      if (approval.status !== "pending") return json(409, { error: "decision_version_conflict", current: this.approvalRef(approval) })
      approval.status = body.action === "reject" ? "rejected" : "approved"
      approval.answeredAt = at()
      // Allowed: the held run starts (no new user message; the trigger is the person's message).
      if (approval.status === "approved") { this.run = { id: approval.runId }; this.event("status", "Thinking…", { run_id: approval.runId }) }
      return json(200, this.approvalRef(approval))
    }
    if (path === `${chat}/run-preflight`) {
      return json(200, {
        scope: "configured_chat_agent", agent_id: this.scope.agent.id, model: "fixture-model",
        payer: this.credentialMissing ? { state: "missing", category: "provider", label: "No credential", provider: "ANTHROPIC" } : { state: "ready", category: "provider", label: "Fixture credential" },
        budgets: [], gate: { configured_mode: "auto", predicted_mode: "auto", rule_matches: false, blocking: false, reason: "" },
        estimate_usd: null, estimate_state: "unknown", constraints: [],
      })
    }
    const workspaceId = url.searchParams.get("workspace_id") || request.headers()["x-workspace-id"]
    if (path === `${agentChat}/attachments` && method === "POST") {
      if (workspaceId !== this.scope.workspaceId) return json(400, { error: "workspace_id is required" })
      const data = await new Response(new Uint8Array(request.postDataBuffer() ?? []), {
        headers: { "content-type": request.headers()["content-type"] },
      }).formData()
      const file = data.get("file")
      if (!file || typeof file === "string") return json(400, { error: "file is required" })
      const crew = data.get("share") === "crew"
      if (crew && !this.scope.agent.crewId) return json(400, { error: "this chat's agent has no crew to share the file with" })
      this.uploads.push(file.name)
      const id = `att_${randomUUID()}`
      return json(201, {
        id, filename: file.name, size: file.size, storage: "blob", agent_path: "",
        path: `attachments/${this.chatId}/${id}/${file.name}`,
        audience: crew ? { kind: "crew", crew_id: this.scope.agent.crewId } : { kind: "chat" },
      })
    }
    if (path === agentChat && method === "PATCH") {
      // Rename: the server keeps the trimmed title and answers with the session.
      const body = (request.postDataJSON() ?? {}) as Record<string, unknown>
      this.renames.push(body)
      if (typeof body.title === "string" && body.title.trim()) this.title = body.title.trim()
      return json(200, this.listRow())
    }
    if ((path === `${agentChat}/answer-again` || path === `${agentChat}/edit-last`) && method === "POST") {
      const body = (request.postDataJSON() ?? {}) as Record<string, unknown>
      const edit = path.endsWith("/edit-last")
      ;(edit ? this.editLastPosts : this.answerAgainPosts).push(body)
      const refusal = this.rerunRefusal(body, edit)
      if (refusal) return json(409, { error: refusal, reason: refusal, revision: this.revision })
      return json(202, this.acceptRerun(body, edit))
    }
    const attachment = path.startsWith(`${agentChat}/attachments/`) ? this.attachments.find(a => path === `${agentChat}/attachments/${a.id}`) : undefined
    if (attachment && method === "GET") {
      // Like the server: the route needs the workspace (query or header).
      if (workspaceId !== this.scope.workspaceId) return json(400, { error: "workspace_id is required" })
      this.previewReads.push(attachment.id)
      // A 1×1 PNG for images, a one-page PDF for PDFs (the page draws its first page).
      const png = Buffer.from("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==", "base64")
      await route.fulfill({ status: 200, contentType: attachment.content_type, body: attachment.content_type === "image/png" ? png : Buffer.from(ONE_PAGE_PDF) })
      return true
    }
    // Anything else about the fixture chat is not part of these scenarios.
    if (path.startsWith(`${chat}/`) || path === chat || path.startsWith(`${agentChat}/`)) {
      return method === "GET" ? json(404, { error: "browser fixture" }) : json(405, { error: "browser fixture" })
    }
    return false
  }

  /** POST …/chats/start: files are stored one per request (send=false); the last request carries the message. */
  private async onStart(route: Route): Promise<boolean> {
    const request = route.request()
    const type = request.headers()["content-type"] ?? ""
    let body: Record<string, unknown> = {}
    let filename: string | undefined
    if (type.includes("multipart/form-data")) {
      const raw = request.postDataBuffer()?.toString("latin1") ?? ""
      filename = /filename="([^"]+)"/.exec(raw)?.[1]
      body = { send: /name="send"\r\n\r\n(\w+)/.exec(raw)?.[1] === "true", content: /name="content"\r\n\r\n([^\r]*)/.exec(raw)?.[1] ?? "", filename }
    } else {
      body = (request.postDataJSON() ?? {}) as Record<string, unknown>
    }
    this.starts.push(body)
    const stored = filename ? `/output/${this.scope.agent.slug}/attachments/${this.chatId}/${filename}` : ""
    const attachments = filename ? [{ filename, size: 1, path: stored, agent_path: stored }] : []
    let messageId: string | undefined
    let state = "prepared"
    if (body.send === true) {
      if (this.run) throw new Error("a run is already going")
      this.startRun(String(body.content ?? ""), {})
      messageId = this.rows.at(-1)?.id
      state = "sent"
    }
    await route.fulfill({ status: 200, json: { chat_id: this.chatId, ...(messageId ? { message_id: messageId } : {}), state, replayed: false, attachments } })
    return true
  }

  private rerunRefusal(body: Record<string, unknown>, edit: boolean): string | null {
    if (this.run) return "run_active"
    if (typeof body.expected_revision === "number" && body.expected_revision !== this.revision) return "conversation_changed"
    const live = this.live()
    const lastUser = [...live].reverse().find(row => row.role === "user")
    if (!lastUser) return "unsupported_turn"
    if (edit && body.message_id !== lastUser.id) return "not_last_turn"
    if (!edit) {
      const answer = live.at(-1)
      if (!answer || (answer.role !== "assistant" && answer.role !== "system") || (body.turn_id !== undefined && body.turn_id !== answer.id && body.turn_id !== lastUser.id)) return "not_last_turn"
    }
    return null
  }

  private acceptRerun(body: Record<string, unknown>, edit: boolean) {
    const live = this.live()
    const lastUserIndex = live.map(row => row.role).lastIndexOf("user")
    const lastUser = live[lastUserIndex]
    const replaced = live.slice(edit ? lastUserIndex : lastUserIndex + 1)
    const run = this.nextId("run")
    for (const row of replaced) row.superseded = { reason: edit ? "edit" : "answer_again", by_run_id: run, at: at() }
    let trigger = lastUser.id
    if (edit) {
      trigger = this.nextId("u")
      this.push({ id: trigger, role: "user", content: String(body.content ?? ""), ts: at(), author_user_id: this.scope.humanId, metadata: { edit_of: lastUser.id } })
    } else {
      this.revision++ // the supersede control row
    }
    this.run = { id: run }
    return { status: "accepted", kind: edit ? "edit_last" : "answer_again", run_id: run, trigger_message_id: trigger, superseded_message_ids: replaced.map(row => row.id), revision: this.revision }
  }

  // ── socket ──────────────────────────────────────────────────────────────

  private get channel(): string { return `session:${this.chatId}` }

  private static onGroupSocket(group: FakeChat[], ws: WebSocketRoute): void {
    // Connection lost: the page's socket is refused until the test reconnects.
    if (group.some(chat => chat.offline)) { void ws.close(); return }
    const server = ws.connectToServer()
    for (const chat of group) chat.routes.set(ws, server)
    ws.onMessage(raw => {
      const frame = group[0].parse(raw)
      const owner = frame ? group.find(chat => chat.owns(frame)) : undefined
      if (frame && owner) { owner.onFrame(ws, frame); return }
      server.send(raw)
    })
    ws.onClose(() => { for (const chat of group) { chat.sockets.delete(ws); chat.routes.delete(ws) } void server.close() })
  }

  private parse(raw: string | Buffer): Frame | null {
    try {
      const frame = JSON.parse(typeof raw === "string" ? raw : raw.toString("utf8"))
      return frame && typeof frame === "object" ? frame as Frame : null
    } catch { return null }
  }

  private payload(frame: Frame): Record<string, unknown> {
    if (typeof frame.payload === "string") {
      try { return JSON.parse(frame.payload) as Record<string, unknown> } catch { return {} }
    }
    return frame.payload && typeof frame.payload === "object" ? frame.payload as Record<string, unknown> : {}
  }

  private owns(frame: Frame): boolean {
    return frame.channel === this.channel || this.payload(frame).session_id === this.chatId
  }

  private onFrame(ws: WebSocketRoute, frame: Frame): void {
    const payload = this.payload(frame)
    switch (frame.type) {
      case "subscribe":
        this.sockets.add(ws)
        return
      case "unsubscribe":
        this.sockets.delete(ws)
        return
      case "resume": {
        this.sockets.add(ws)
        this.resumes++
        if (this.run && this.finishBeforeResume !== null) {
          // The run ended after the history read and before this socket subscribed.
          const run = this.run, id = this.nextId("a")
          this.push({ id, role: "assistant", content: this.finishBeforeResume, ts: at(), run_id: run.id })
          this.run = null
          this.recorded = null
          this.lastStatus = "completed"
          this.finishBeforeResume = null
        }
        // The frames of a running turn that the page has not seen come first, then its state (internal/ws/client.go handleResume).
        for (const missed of this.recorded ?? []) if (missed.seq > Number(payload.last_seq ?? 0)) this.send(ws, missed)
        this.send(ws, { type: "run_state", channel: this.channel, payload: this.runState() })
        return
      }
      case "send_message": {
        this.sends.push(payload)
        const content = String(payload.content ?? "")
        if (this.run && payload.queue_if_busy === true) {
          const item: QueueItem = { id: this.nextId("cq"), content, state: "queued", created_at: at(), client_message_id: payload.client_message_id }
          this.queue.push(item)
          // Everybody hears of the queue first; the sender's own answer names its receipt.
          this.broadcastQueue()
          this.send(ws, { type: "message_queued", channel: this.channel, payload: { session_id: this.chatId, item_id: item.id, position: this.queue.length, ...(payload.receipt_id ? { receipt_id: payload.receipt_id } : {}) } })
          return
        }
        if (this.run) {
          this.event("agent_busy", "The agent is still answering.", {})
          return
        }
        if (this.credentialMissing && payload.defer_on_missing_credential === true) {
          const id = this.nextId("u")
          this.push({ id, role: "user", content, ts: at(), author_user_id: this.scope.humanId })
          const metadata = { reason: "model_credential_missing", code: "model_credential_missing", not_run_reason: "model_credential_missing", status: "not_run", message_id: id, waiting_for_credential: true, provider: "ANTHROPIC" }
          this.echo(content, id, payload.client_message_id)
          this.push({ id: `notrun-${id}`, role: "system", content: "This agent can't run yet: no model credential it can use is set up for it. Your message is kept and will be answered after that.", ts: at(), metadata })
          this.event("error", "This agent can't run yet: no model credential it can use is set up for it. Your message is kept and will be answered after that.", metadata)
          this.event("done", "", {})
          this.waits.push({ message_id: id, created_at: at() })
          this.broadcastQueue()
          return
        }
        this.startRun(content, { echo: true, sentAs: payload.client_message_id })
        return
      }
      case "cancel_message": {
        this.cancels.push(payload)
        const run = this.run
        const result = { session_id: this.chatId, request_id: payload.request_id }
        if (!run) {
          this.send(ws, { type: "cancel_result", payload: { ...result, cancelled: false, reason: "no_active_run" } })
          return
        }
        // The server's order: the Stop is taken, the run ends, and only then its result (internal/ws/client.go awaitCancelResult).
        this.send(ws, { type: "cancel_accepted", payload: result })
        this.run = null
        this.lastStatus = "stopped"
        this.revision++ // the interrupted marker
        if (this.partial) {
          // B2: the part of the reply that streamed is saved as a stopped (interrupted) message.
          const id = this.nextId("a")
          this.push({ id, role: "assistant", content: this.partial, ts: at(), run_id: run.id, metadata: { interrupted: true } })
          this.event("message_saved", "", { run_id: run.id, message_id: id, interrupted: true, replied_at: at(), revision: this.revision })
        }
        this.partial = ""
        // B4 rule 2: Stop pauses every queued item.
        this.queue = this.queue.map(item => item.state === "queued" ? { ...item, state: "paused" } : item)
        this.broadcastQueue()
        this.event("done", "", {})
        this.send(ws, { type: "cancel_result", payload: { ...result, cancelled: true } })
        return
      }
      case "queue_list":
        this.send(ws, { type: "queue_updated", channel: this.channel, payload: this.queueState() })
        return
      case "queue_remove":
      case "queue_send_now": {
        const item = this.queue.find(i => i.id === payload.item_id)
        let started = false
        if (item && frame.type === "queue_remove") this.queue = this.queue.filter(i => i !== item)
        if (item && frame.type === "queue_send_now") {
          this.queue = [item, ...this.queue.filter(i => i !== item)]
          if (!this.run) {
            this.queue = this.queue.filter(i => i !== item)
            this.startRun(item.content, { echo: true, sentAs: item.client_message_id, queueItem: item.id })
            started = true
          } else item.state = "queued"
        }
        this.send(ws, { type: "queue_action_result", channel: this.channel, payload: { session_id: this.chatId, item_id: payload.item_id, action: frame.type, ok: !!item, ...(item ? {} : { error: "not_found" }), ...(frame.type === "queue_send_now" ? { started } : {}), request_id: payload.request_id } })
        this.broadcastQueue()
        return
      }
      default:
        return
    }
  }

  // ── helpers ─────────────────────────────────────────────────────────────

  private live(): Message[] { return this.rows.filter(row => !row.superseded) }

  private push(row: Message): void {
    this.rows.push(row)
    this.revision++
  }

  private nextId(prefix: string): string { return `${prefix}-${++this.seq}` }

  private runState() {
    const last = [...this.live()].reverse().find(row => row.role === "assistant")
    return this.run
      ? { session_id: this.chatId, status: "running", run_id: this.run.id, revision: this.revision, partial_saved: false }
      : { session_id: this.chatId, status: this.lastStatus, revision: this.revision, ...(last ? { last_message_id: last.id, run_id: last.run_id } : {}), partial_saved: false }
  }

  private queueState() {
    return {
      chat_id: this.chatId,
      paused: this.queue.some(item => item.state === "paused"),
      items: this.queue.map((item, index) => ({ ...item, chat_id: this.chatId, user_id: this.scope.humanId, position: index + 1, attachments: [] })),
      credential_waits: this.waits.map(wait => ({ chat_id: this.chatId, message_id: wait.message_id, user_id: this.scope.humanId, agent_id: this.scope.agent.id, provider: "ANTHROPIC", state: "waiting", created_at: wait.created_at })),
    }
  }

  /**
   * A frame of a turn: numbered, kept for a resume and sent to every open tab.
   * The first one is preceded by run_begin; `done` ends the recording
   * (internal/ws/session_run.go). The numbers go on across turns.
   */
  private event(type: string, content: string, metadata: Record<string, unknown>): void {
    if (!this.recorded) {
      this.recorded = []
      this.record({ type: "run_begin", channel: this.channel, payload: { from_seq: this.frameSeq } })
    }
    this.record({ type: "chat_event", channel: this.channel, payload: { type, content, metadata } })
    if (type === "done") this.recorded = null
  }

  private record(frame: Record<string, unknown>): void {
    const numbered = { ...frame, seq: ++this.frameSeq }
    this.recorded?.push(numbered)
    this.broadcast(numbered)
  }

  private broadcastQueue(): void {
    this.broadcast({ type: "queue_updated", channel: this.channel, payload: this.queueState() })
  }

  private broadcast(frame: Record<string, unknown>): void {
    for (const ws of this.sockets) this.send(ws, frame)
  }

  private send(ws: WebSocketRoute, frame: Record<string, unknown>): void {
    try { ws.send(JSON.stringify(frame)) } catch { this.sockets.delete(ws) }
  }
}
