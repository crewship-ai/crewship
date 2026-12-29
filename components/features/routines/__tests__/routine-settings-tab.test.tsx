// The routine page is the editor: Settings and Steps share one document and
// one save bar. Name and purpose alone apply at once; everything else becomes
// a draft (compare-and-set on the revision the edit started from).

import * as React from "react"
import { describe, it, expect, vi, beforeEach } from "vitest"
import { act, render, screen, fireEvent, waitFor, within } from "@testing-library/react"
import { toast } from "sonner"
import { PageSaveBar, PageSaveProvider } from "@/components/ui/page-save-bar"
import { useEditorSaveBar } from "../routine-page"
import { useRoutineEditor } from "../use-routine-editor"
import { RoutineSettingsTab } from "../routine-settings-tab"
import { RoutineStepsTab, agentSteps } from "../routine-steps-tab"
import type { RoutineDetail } from "../routines-detail-panel"
import type { RoutineFile } from "@/lib/routine-files"

const h = vi.hoisted(() => ({ fetcher: vi.fn(), push: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: h.fetcher, broadcastSessionExpired: vi.fn() }))
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }))
vi.mock("next/navigation", () => ({ useRouter: () => ({ push: h.push, replace: vi.fn() }), useSearchParams: () => new URLSearchParams() }))
vi.mock("@/hooks/use-realtime", () => ({ useRealtimeEvent: () => {}, useRealtimeEventSafe: () => {} }))
vi.mock("@/hooks/use-workspace-agent-directory", () => ({
  useWorkspaceAgentDirectory: () => ({ agents: [{ id: "a1", slug: "nora", name: "Nora", crew_id: "crew_fin", agent_role: "LEAD" }], error: false }),
}))
vi.mock("@/components/features/settings/resource-share-dialog", () => ({ ResourceShareDialog: () => <button type="button">Share</button> }))
vi.mock("../routine-budget-card", () => ({ RoutineBudgetCard: () => <div data-testid="budget" /> }))
vi.mock("../routine-step-spine", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../routine-step-spine")>()),
  RoutineStepSpine: () => <div data-testid="spine" />,
}))
vi.mock("../routine-definition-canvas", () => ({ RoutineDefinitionCanvas: () => <div data-testid="map" /> }))
vi.mock("@/components/features/access/your-access", () => ({ YourAccess: () => null }))
vi.mock("../routine-reach-card", () => ({ RoutineReachCard: () => null }))

const definition = {
  display_name: "Invoice intake",
  description: "Reads invoices.",
  inputs: [
    { name: "auto_approve_limit", label: "Auto-approve up to", type: "number", min: 0, max: 5000, default: 1500, description: "0 to 5 000." },
    { name: "cost_center", label: "Cost center", type: "string", options: ["Operations", "Marketing"], default: "Operations" },
  ],
  steps: [
    { id: "extract", type: "agent_run", name: "Read the invoice", agent_slug: "nora", prompt: "Read {{ inputs.invoice_path }}" },
    { id: "loop", type: "foreach", foreach: { items: "x", steps: [{ id: "judge", type: "agent_run", name: "Judge", agent_slug: "nora", prompt: "Judge it", outcomes: { grader_agent_slug: "vale", criteria: [{ name: "a", rule: "a" }] } }] } },
  ],
  slash: { enabled: false },
}
const routine = {
  id: "pipe-1", slug: "invoice-intake", name: "Invoice intake", description: "Reads invoices.", definition, definition_hash: "h", dsl_version: "1.0",
  ephemeral: false, workspace_visible: true, invocation_count: 0, authored_via: "user_api", created_at: "", updated_at: "", head_version: 3, author_crew_id: "crew_fin",
} as unknown as RoutineDetail
const json = (body: unknown, status = 200) => ({ ok: status < 400, status, json: async () => body, clone() { return this }, text: async () => JSON.stringify(body) })

function mockServer(existingDraft = false) {
  h.fetcher.mockImplementation(async (url: string, init?: RequestInit) => {
    if (url.endsWith("/invoice-intake/draft") && !init?.method)
      return json(existingDraft
        ? { id: "drf_1", slug: "invoice-intake", revision: 2, base_pipeline_id: "pipe-1", base_revision: 3, document: { slug: "invoice-intake", name: "Invoice intake", description: "Reads invoices.", definition: { ...definition, max_cost_usd: 9 }, author_crew_id: "crew_fin" } }
        : { id: "", slug: "invoice-intake", revision: 0, base_pipeline_id: "pipe-1", base_revision: 3, document: {} })
    if (url.endsWith("/pipelines/drafts") && init?.method === "POST") {
      const sent = JSON.parse(String(init.body))
      return json({ ...sent, id: sent.id || "drf_new", revision: sent.revision + 1 })
    }
    if (url.endsWith("/pipelines/save") && init?.method === "POST") return json({ slug: "invoice-intake" })
    if (url.endsWith("/appearance")) return json({})
    throw new Error(`unexpected ${init?.method ?? "GET"} ${url}`)
  })
}

function Editor({ r, onChanged, tab, depth = "simple", files = [] }: { r: RoutineDetail; onChanged: () => void; tab: "settings" | "steps"; depth?: "simple" | "full"; files?: RoutineFile[] }) {
  const editor = useRoutineEditor("ws", r, onChanged)
  useEditorSaveBar(editor)
  return (
    <div className="relative">
      {tab === "settings" ? (
        <RoutineSettingsTab routine={r} workspaceId="ws" editor={editor} canEdit canManage depth={depth} lifecycle="active" onGovernance={vi.fn()} onDelete={vi.fn()} />
      ) : (
        <RoutineStepsTab routine={r} workspaceId="ws" editor={editor} canEdit depth={depth} files={files} routines={[]} />
      )}
      <PageSaveBar />
    </div>
  )
}
function renderEditor(props: Partial<React.ComponentProps<typeof Editor>> = {}) {
  const changed = props.onChanged ?? vi.fn()
  const view = render(
    <PageSaveProvider>
      <Editor r={props.r ?? routine} onChanged={changed} tab={props.tab ?? "settings"} depth={props.depth} files={props.files} />
    </PageSaveProvider>,
  )
  return { ...view, changed }
}
const loaded = () => waitFor(() => expect(screen.queryByText(/Loading the current draft/)).toBeNull())
const bar = () => within(screen.getByRole("region", { name: "Unsaved changes" }))
const draftPost = () => h.fetcher.mock.calls.find(([url, init]) => String(url).endsWith("/pipelines/drafts") && init?.method === "POST")

beforeEach(() => {
  h.fetcher.mockReset()
  vi.mocked(toast.success).mockReset()
})

describe("agentSteps", () => {
  it("finds agent steps at the top level and inside a foreach", () => {
    expect(agentSteps(definition).map((a) => a.path.join("."))).toEqual(["steps.0", "steps.1.foreach.steps.0"])
  })
})

describe("Settings", () => {
  it("identity saves immediately through the rename path, without a draft", async () => {
    mockServer()
    const { changed } = renderEditor()
    await loaded()
    fireEvent.change(screen.getByLabelText(/^Name/), { target: { value: "Invoice intake v2" } })
    expect(screen.getByTestId("routine-save-hint")).toHaveTextContent("Name and purpose apply at once")
    fireEvent.click(bar().getByRole("button", { name: "Save" }))
    await waitFor(() => expect(changed).toHaveBeenCalled())
    const save = h.fetcher.mock.calls.find(([url]) => String(url).endsWith("/pipelines/save"))!
    const body = JSON.parse(String(save[1].body))
    expect(body).toMatchObject({ slug: "invoice-intake", name: "Invoice intake v2", description: "Reads invoices.", skip_test_gate: true, skip_governance_gate: true })
    expect(body.definition.display_name).toBe("Invoice intake v2")
    expect(draftPost()).toBeUndefined()
    expect(toast.success).toHaveBeenCalledWith("Name and purpose saved")
  })

  it("keeps a draft-only routine unpublished when only its name changes", async () => {
    mockServer(true)
    renderEditor({ r: { ...routine, head_version: 0 } })
    await loaded()
    fireEvent.change(screen.getByLabelText(/^Name/), { target: { value: "Renamed unpublished copy" } })
    fireEvent.click(bar().getByRole("button", { name: "Save" }))
    await waitFor(() => expect(toast.success).toHaveBeenCalled())
    expect(h.fetcher.mock.calls.some(([url]) => String(url).endsWith("/pipelines/save"))).toBe(false)
    expect(JSON.parse(String(draftPost()![1].body)).document).toMatchObject({ name: "Renamed unpublished copy" })
  })

  it("inputs and limits go to the draft; identity edited with them goes there too", async () => {
    mockServer()
    renderEditor()
    await loaded()
    fireEvent.change(screen.getByLabelText(/^Name/), { target: { value: "New invoice name" } })
    fireEvent.change(screen.getByLabelText("Default", { selector: "#routine-edit-input-auto_approve_limit-default" }), { target: { value: "500" } })
    expect(screen.getByTestId("routine-save-hint")).toHaveTextContent("saved as draft r1; the live version keeps running")
    fireEvent.click(bar().getByRole("button", { name: "Save" }))
    await waitFor(() => expect(toast.success).toHaveBeenCalled())
    expect(h.fetcher.mock.calls.some(([url]) => String(url).endsWith("/pipelines/save"))).toBe(false)
    const body = JSON.parse(String(draftPost()![1].body))
    expect(body).toMatchObject({ id: "", slug: "invoice-intake", revision: 0, base_pipeline_id: "pipe-1", base_revision: 3 })
    expect(body.document).toMatchObject({ name: "New invoice name", author_crew_id: "crew_fin", definition: { display_name: "New invoice name" } })
    expect(body.document.definition.inputs[0].default).toBe(500)
    expect(toast.success).toHaveBeenCalledWith("Saved as draft r1 · publish to make it live")
  })

  it("preserves identity authored in the draft when only an input changes", async () => {
    mockServer(true)
    const fetch = h.fetcher.getMockImplementation()!
    h.fetcher.mockImplementation(async (url: string, init?: RequestInit) => {
      const response = await fetch(url, init)
      if (url.endsWith("/invoice-intake/draft") && !init?.method) {
        const draft = await response.json()
        draft.document.name = "Next release name"
        draft.document.description = "Next release purpose"
        return json(draft)
      }
      return response
    })
    renderEditor()
    await loaded()
    fireEvent.change(screen.getByLabelText("Default", { selector: "#routine-edit-input-auto_approve_limit-default" }), { target: { value: "500" } })
    fireEvent.click(bar().getByRole("button", { name: "Save" }))
    await waitFor(() => expect(toast.success).toHaveBeenCalled())
    expect(JSON.parse(String(draftPost()![1].body)).document).toMatchObject({ name: "Next release name", description: "Next release purpose" })
  })

  it("shows an unavailable draft baseline and refuses to save", async () => {
    h.fetcher.mockResolvedValue(json({ error: "temporarily unavailable" }, 503))
    renderEditor()
    await screen.findByText(/Could not load the routine draft/)
    expect(screen.getByLabelText(/^Name/)).toBeDisabled()
    expect(h.fetcher.mock.calls.some(([, init]) => init?.method === "POST")).toBe(false)
  })

  it("maps limits and the chat command onto DSL fields (guardrails in Full detail)", async () => {
    mockServer()
    renderEditor({ depth: "full" })
    await loaded()
    fireEvent.change(screen.getByLabelText(/Cost cap per run/), { target: { value: "5" } })
    fireEvent.click(screen.getByRole("radio", { name: "One at a time" }))
    fireEvent.click(screen.getByRole("radio", { name: "Clean it and continue" }))
    fireEvent.click(screen.getByRole("switch", { name: "Offer as a slash command" }))
    fireEvent.change(screen.getByLabelText(/^Label/, { selector: "#routine-edit-slash" }), { target: { value: "Invoice" } })
    fireEvent.click(bar().getByRole("button", { name: "Save" }))
    await waitFor(() => expect(draftPost()).toBeDefined())
    const def = JSON.parse(String(draftPost()![1].body)).document.definition
    expect(def.max_cost_usd).toBe(5)
    expect(def).toMatchObject({ concurrency_key: "invoice-intake", max_concurrent: 1, guardrails: { input: { prompt_injection: { action: "sanitize" } } }, slash: { enabled: true, label: "Invoice" } })
  })

  it("keeps model tiers and guardrails out of Simple", async () => {
    mockServer()
    renderEditor()
    await loaded()
    expect(screen.queryByRole("radiogroup", { name: "Suspicious text in inputs" })).toBeNull()
    expect(screen.getByText(/Model tiers, input guardrails and estimates are in Full detail/)).toBeInTheDocument()
  })

  it("sends the revision it opened on, not the revision the server has at save time", async () => {
    let serverRevision = 2
    h.fetcher.mockImplementation(async (url: string, init?: RequestInit) => {
      if (url.endsWith("/invoice-intake/draft") && !init?.method)
        return json({ id: "drf_1", slug: "invoice-intake", revision: serverRevision, base_pipeline_id: "pipe-1", base_revision: 3, document: { slug: "invoice-intake", name: "Invoice intake", description: "Reads invoices.", definition: { ...definition, max_cost_usd: 9 }, author_crew_id: "crew_fin" } })
      if (url.endsWith("/pipelines/drafts") && init?.method === "POST") {
        const sent = JSON.parse(String(init.body))
        if (sent.revision !== serverRevision) return json({ error: "routine draft changed or its published recipe changed; reload and review before publishing" }, 409)
        return json({ ...sent, revision: sent.revision + 1 })
      }
      throw new Error(`unexpected ${init?.method ?? "GET"} ${url}`)
    })
    renderEditor({ r: { ...routine, draft: { id: "drf_1", revision: 2, updated_at: "" } } })
    await loaded()
    serverRevision = 3
    fireEvent.change(screen.getByLabelText(/Cost cap per run/), { target: { value: "7" } })
    fireEvent.click(bar().getByRole("button", { name: "Save" }))
    await waitFor(() => expect(screen.getByText(/Someone saved a newer draft or published recipe/)).toBeInTheDocument())
    expect(JSON.parse(String(draftPost()![1].body))).toMatchObject({ id: "drf_1", revision: 2 })
    expect(toast.success).not.toHaveBeenCalled()
  })

  it.each([false, true])("guards unsaved edits without treating an existing draft as dirty (%s)", async (existingDraft) => {
    mockServer(existingDraft)
    renderEditor()
    await loaded()
    const clean = new Event("beforeunload", { cancelable: true })
    window.dispatchEvent(clean)
    expect(clean.defaultPrevented).toBe(false)
    fireEvent.change(screen.getByLabelText(/^Name/), { target: { value: "Unsaved invoice name" } })
    const dirty = new Event("beforeunload", { cancelable: true })
    window.dispatchEvent(dirty)
    expect(dirty.defaultPrevented).toBe(true)
  })

  it("leaving with unsaved changes asks in the app's dialog, not the browser's", async () => {
    mockServer()
    const previousConfirm = window.confirm
    const confirm = vi.fn(() => false)
    window.confirm = confirm
    const anchor = document.createElement("a")
    anchor.href = "/activity"
    document.body.append(anchor)
    try {
      renderEditor()
      await loaded()
      fireEvent.change(screen.getByLabelText(/^Name/), { target: { value: "Retain this name" } })
      const click = new MouseEvent("click", { bubbles: true, cancelable: true, button: 0 })
      anchor.dispatchEvent(click)
      expect(click.defaultPrevented).toBe(true)
      expect(confirm).not.toHaveBeenCalled()
      expect(await screen.findByText(/Leave with 1 unsaved change/)).toBeInTheDocument()
      fireEvent.click(screen.getByRole("button", { name: "Stay" }))
      expect(screen.getByLabelText(/^Name/)).toHaveValue("Retain this name")
    } finally {
      anchor.remove()
      window.confirm = previousConfirm
    }
  })

  it("Discard drops only local edits; nothing is sent", async () => {
    mockServer(true)
    renderEditor()
    await loaded()
    fireEvent.change(screen.getByLabelText(/^Name/), { target: { value: "Discard local name" } })
    fireEvent.click(bar().getByRole("button", { name: "Discard" }))
    await waitFor(() => expect(screen.getByLabelText(/^Name/)).toHaveValue("Invoice intake"))
    expect(h.fetcher.mock.calls.some(([, init]) => init?.method && init.method !== "GET")).toBe(false)
  })
})

describe("Steps editor", () => {
  const openEditor = async (r: RoutineDetail = routine, files: RoutineFile[] = []) => {
    renderEditor({ tab: "steps", r, files })
    fireEvent.click(screen.getByRole("button", { name: "Edit steps" }))
    await loaded()
  }

  it("adds an agent step and saves a draft with a new revision", async () => {
    mockServer(true)
    await openEditor({ ...routine, draft: { id: "drf_1", revision: 2, updated_at: "" } })
    fireEvent.click(screen.getByRole("button", { name: "Add a step" }))
    fireEvent.click(screen.getByRole("button", { name: /Agent does a task/ }))
    fireEvent.click(screen.getByRole("radio", { name: "Nora" }))
    fireEvent.change(screen.getByLabelText("Instructions"), { target: { value: "Summarise {{ steps.extract.output }}" } })
    fireEvent.click(bar().getByRole("button", { name: "Save" }))
    await waitFor(() => expect(draftPost()).toBeDefined())
    const body = JSON.parse(String(draftPost()![1].body))
    expect(body).toMatchObject({ id: "drf_1", revision: 2 })
    const steps = body.document.definition.steps
    expect(steps).toHaveLength(3)
    // Untouched steps stay exactly as they were; the new one is a valid agent step.
    expect(steps[0]).toEqual(definition.steps[0])
    expect(steps[1]).toEqual(definition.steps[1])
    expect(steps[2]).toMatchObject({ id: "task1", type: "agent_run", agent_slug: "nora", prompt: "Summarise {{ steps.extract.output }}" })
    expect(toast.success).toHaveBeenCalledWith("Saved as draft r3 · publish to make it live")
  })

  it("code and loop steps stay read-only with the CLI path; their agent prompts are editable", async () => {
    mockServer(true)
    await openEditor({ ...routine, draft: { id: "drf_1", revision: 2, updated_at: "" } }, [{ path: "scripts/a.py", language: "py", step_ids: ["extract"], present: false, status: "missing" }])
    expect(screen.getByText(/Code, transform, query and loop steps, checks, hooks and scripts are read-only here. 2 steps, 1 file/)).toBeInTheDocument()
    expect(screen.getByText(/crewship routine draft get invoice-intake/)).toBeInTheDocument()
    expect(screen.getByText("used by Read the invoice")).toBeInTheDocument()
    expect(screen.getByText("missing on the share")).toBeInTheDocument()
    expect(screen.getByText(/checked by vale/)).toBeInTheDocument()
    fireEvent.change(screen.getByLabelText("Judge"), { target: { value: "Judge it carefully" } })
    fireEvent.click(bar().getByRole("button", { name: "Save" }))
    await waitFor(() => expect(draftPost()).toBeDefined())
    const body = JSON.parse(String(draftPost()![1].body))
    // Built on the draft's definition (max_cost_usd 9 came from it), with the new prompt.
    expect(body.document.definition.max_cost_usd).toBe(9)
    expect(body.document.definition.steps[1].foreach.steps[0].prompt).toBe("Judge it carefully")
  })

  it("does not call an unverified file missing", async () => {
    mockServer()
    await openEditor(routine, [{ path: "scripts/a.py", language: "py", step_ids: ["extract"], present: false, status: "unverified" }])
    expect(screen.queryByText("missing on the share")).toBeNull()
    expect(screen.getByText("not verified")).toBeInTheDocument()
  })

  it("refuses to remove a step whose result a later step reads", async () => {
    mockServer()
    const r = { ...routine, definition: { ...definition, steps: [definition.steps[0], { id: "tell", type: "notify", name: "Tell", notify: { to: "workspace", title: "Tell", body: "{{ steps.extract.output }}" } }] } } as unknown as RoutineDetail
    await openEditor(r)
    fireEvent.click(screen.getByRole("button", { name: "Step 1: Read the invoice" }))
    fireEvent.click(screen.getByRole("button", { name: "Remove" }))
    expect(screen.getByRole("alert")).toHaveTextContent("“Read the invoice” cannot be removed: “Tell” reads its result.")
    expect(screen.queryByRole("region", { name: "Unsaved changes" })).toBeNull()
  })

  it("reorders steps", async () => {
    mockServer()
    const r = { ...routine, definition: { ...definition, steps: [definition.steps[0], { id: "tell", type: "notify", name: "Tell", notify: { to: "workspace", title: "Tell", body: "done" } }] } } as unknown as RoutineDetail
    await openEditor(r)
    fireEvent.click(screen.getByRole("button", { name: "Move Tell up" }))
    fireEvent.click(bar().getByRole("button", { name: "Save" }))
    await waitFor(() => expect(draftPost()).toBeDefined())
    expect(JSON.parse(String(draftPost()![1].body)).document.definition.steps.map((s: { id: string }) => s.id)).toEqual(["tell", "extract"])
  })

  it("authors typed questions and custom decisions through the draft path", async () => {
    mockServer()
    const approval = { id: "review", type: "wait", name: "Review invoice", wait: { kind: "approval", timeout_seconds: 86400, approval_title: "Review" } }
    await openEditor({ ...routine, definition: { ...definition, steps: [approval] } } as unknown as RoutineDetail)
    fireEvent.click(screen.getByRole("button", { name: "Customize decision" }))
    fireEvent.click(screen.getByRole("button", { name: "+ Add question" }))
    fireEvent.change(screen.getByLabelText("Question"), { target: { value: "Approved amount" } })
    fireEvent.change(screen.getByLabelText("Answer type"), { target: { value: "number" } })
    fireEvent.change(screen.getByLabelText("Variable name"), { target: { value: "amount" } })
    fireEvent.change(screen.getByLabelText("Decision 1"), { target: { value: "Pay invoice" } })
    fireEvent.click(bar().getByRole("button", { name: "Save" }))
    await waitFor(() => expect(draftPost()).toBeDefined())
    const body = JSON.parse(String(draftPost()![1].body))
    expect(body).toMatchObject({ revision: 0, base_revision: 3, document: { definition: { steps: [{ wait: {
      kind: "approval", timeout_seconds: 86400, decision_form: {
        fields: [{ name: "amount", label: "Approved amount", type: "number" }],
        actions: [{ id: "continue", label: "Pay invoice", approved: true }, { id: "reject", approved: false }],
      },
    } }] } } })
    expect(approval.wait).not.toHaveProperty("decision_form")
  })

  it("an unchanged editor has nothing to save", async () => {
    mockServer()
    await openEditor()
    expect(screen.queryByRole("region", { name: "Unsaved changes" })).toBeNull()
  })
})

describe("the same routine changes on the server while it is being edited", () => {
  const ui = (r: RoutineDetail, tab: "settings" | "steps" = "settings") => (
    <PageSaveProvider><Editor r={r} onChanged={vi.fn()} tab={tab} /></PageSaveProvider>
  )
  const envelopeLoads = () => h.fetcher.mock.calls.filter(([url, init]) => String(url).endsWith("/draft") && !init?.method).length

  it("keeps the typed name and takes the new purpose", async () => {
    mockServer()
    const view = render(ui(routine))
    await loaded()
    fireEvent.change(screen.getByLabelText(/^Name/), { target: { value: "My name" } })
    view.rerender(ui({ ...routine, name: "Theirs", description: "Their purpose.", definition_hash: "h2" } as RoutineDetail))
    await waitFor(() => expect(envelopeLoads()).toBe(2))
    await loaded()
    expect(screen.getByLabelText(/^Name/)).toHaveValue("My name")
    expect(screen.getByDisplayValue("Their purpose.")).toBeInTheDocument()
  })

  it("takes the new name when nothing was typed, and after a discard", async () => {
    mockServer()
    const view = render(ui(routine))
    await loaded()
    view.rerender(ui({ ...routine, name: "Second", definition_hash: "h2" } as RoutineDetail))
    await waitFor(() => expect(screen.getByLabelText(/^Name/)).toHaveValue("Second"))
    await loaded()
    fireEvent.change(screen.getByLabelText(/^Name/), { target: { value: "Mine" } })
    view.rerender(ui({ ...routine, name: "Third", definition_hash: "h3" } as RoutineDetail))
    await loaded()
    expect(screen.getByLabelText(/^Name/)).toHaveValue("Mine")
    fireEvent.click(bar().getByRole("button", { name: /discard/i }))
    await waitFor(() => expect(screen.getByLabelText(/^Name/)).toHaveValue("Third"))
  })

  it("keeps edited steps on the revision they started from", async () => {
    mockServer(true)
    let editor!: ReturnType<typeof useRoutineEditor>
    function Probe({ r }: { r: RoutineDetail }) { editor = useRoutineEditor("ws", r, vi.fn()); return null }
    const view = render(<Probe r={routine} />)
    await waitFor(() => expect(editor.loading).toBe(false))
    act(() => editor.update((next) => { next.max_cost_usd = 42 }))
    view.rerender(<Probe r={{ ...routine, definition_hash: "h2", draft: { revision: 7 } } as unknown as RoutineDetail} />)
    await act(async () => {})
    expect(editor.doc.max_cost_usd).toBe(42)
    await act(async () => { await editor.save() })
    expect(JSON.parse(String(draftPost()![1].body)).revision).toBe(2)
  })

  it.each(["after", "before"])("sends somebody else's new purpose with the second save when the refresh lands %s the answer", async (when) => {
    let answer!: () => void
    mockServer()
    const server = h.fetcher.getMockImplementation()!
    h.fetcher.mockImplementation(async (url: string, init?: RequestInit) => {
      if (url.endsWith("/pipelines/save") && !answer) await new Promise<void>((r) => { answer = r })
      return server(url, init)
    })
    let editor!: ReturnType<typeof useRoutineEditor>
    const changed = vi.fn()
    function Probe({ r }: { r: RoutineDetail }) { editor = useRoutineEditor("ws", r, changed); return null }
    const view = render(<Probe r={routine} />)
    await waitFor(() => expect(editor.loading).toBe(false))
    act(() => editor.setName("Sent"))
    let saving!: Promise<boolean>
    await act(async () => { saving = editor.save() })
    act(() => editor.setName("Later"))
    const refresh = () => act(async () => { view.rerender(<Probe r={{ ...routine, name: "Sent", description: "Theirs.", definition_hash: "h2" } as RoutineDetail} />) })
    if (when === "before") await refresh()
    await act(async () => { answer(); await saving })
    if (when === "after") await refresh()
    await waitFor(() => expect(editor.loading).toBe(false))
    expect([editor.name, editor.description, editor.definitionDirty, editor.changeCount]).toEqual(["Later", "Theirs.", false, 1])
    await act(async () => { await editor.save() })
    const posts = h.fetcher.mock.calls.filter(([url]) => String(url).endsWith("/pipelines/save"))
    expect(JSON.parse(String(posts[1][1].body))).toMatchObject({ name: "Later", description: "Theirs." })
  })

  it("keeps steps edited while the refreshed draft is still loading", async () => {
    mockServer(true)
    let editor!: ReturnType<typeof useRoutineEditor>
    function Probe({ r }: { r: RoutineDetail }) { editor = useRoutineEditor("ws", r, vi.fn()); return null }
    const view = render(<Probe r={routine} />)
    await waitFor(() => expect(editor.loading).toBe(false))
    view.rerender(<Probe r={{ ...routine, definition_hash: "h2" } as RoutineDetail} />)
    act(() => editor.update((next) => { next.max_cost_usd = 42 }))
    await waitFor(() => expect(editor.loading).toBe(false))
    expect(editor.doc.max_cost_usd).toBe(42)
  })

  it("loads somebody else's newer draft of an unpublished routine only while nothing is edited", async () => {
    mockServer(true)
    const unpublished = { ...routine, head_version: 0, draft: { revision: 2 } } as unknown as RoutineDetail
    const view = render(ui(unpublished))
    await loaded()
    view.rerender(ui({ ...unpublished, name: "Theirs", draft: { revision: 3 } } as unknown as RoutineDetail))
    await waitFor(() => expect(envelopeLoads()).toBe(2))
    await loaded()
    fireEvent.change(screen.getByLabelText(/^Name/), { target: { value: "Mine" } })
    view.rerender(ui({ ...unpublished, name: "Fourth", draft: { revision: 4 } } as unknown as RoutineDetail))
    await act(async () => {})
    expect(envelopeLoads()).toBe(2)
    expect(screen.getByLabelText(/^Name/)).toHaveValue("Mine")
  })
})

describe("the routine changed elsewhere right before the save", () => {
  // Answers like the server: the save is refused unless `expected` matches.
  function server(start: { name: string; description: string; hash: string; steps?: unknown[] }) {
    mockServer()
    const now = { ...start, steps: start.steps ?? definition.steps }
    const saves: Array<Record<string, unknown> & { definition: Record<string, unknown> }> = []
    const others = h.fetcher.getMockImplementation()!
    h.fetcher.mockImplementation(async (url: string, init?: RequestInit) => {
      if (!url.endsWith("/pipelines/save")) return others(url, init)
      const sent = JSON.parse(String(init!.body))
      saves.push(sent)
      const current: Record<string, string> = {}
      const e = sent.expected ?? {}
      if (e.name !== undefined && e.name !== now.name && sent.name !== now.name) current.name = now.name
      if (e.description !== undefined && e.description !== now.description && sent.description !== now.description) current.description = now.description
      if (e.definition_hash !== undefined && e.definition_hash !== now.hash) current.definition_hash = now.hash
      if (Object.keys(current).length) return json({ error: "changed", code: "changed_elsewhere", current }, 409)
      Object.assign(now, { name: sent.name, description: sent.description, hash: `${now.hash}+`, steps: sent.definition.steps })
      return json({ slug: "invoice-intake", definition_hash: now.hash }, 201)
    })
    const detail = () => ({ ...routine, name: now.name, description: now.description, definition_hash: now.hash, definition: { ...definition, display_name: now.name, description: now.description, steps: now.steps } }) as unknown as RoutineDetail
    return { now, saves, detail }
  }
  function Page({ detail, tab = "settings", refresh = true }: { detail: () => RoutineDetail; tab?: "settings" | "steps"; refresh?: boolean }) {
    const [r, setR] = React.useState(routine)
    return <PageSaveProvider><Editor r={r} onChanged={() => { if (refresh) setR(detail()) }} tab={tab} /></PageSaveProvider>
  }
  const typeName = (value: string) => fireEvent.change(screen.getByLabelText(/^Name/), { target: { value } })
  const press = async () => {
    await waitFor(() => expect(bar().getByRole("button", { name: "Save" })).toBeEnabled())
    fireEvent.click(bar().getByRole("button", { name: "Save" }))
  }

  it("keeps the typed name, says what it is now, and replaces it only on the next save", async () => {
    const s = server({ name: "Theirs", description: "Reads invoices.", hash: "h2" })
    render(<Page detail={s.detail} />)
    await loaded()
    typeName("Mine")
    await press()
    expect(await screen.findByText("Changed elsewhere to “Theirs”. Save to replace it.")).toBeInTheDocument()
    expect(screen.getByLabelText(/^Name/)).toHaveValue("Mine")
    expect(s.now.name).toBe("Theirs")
    await loaded()
    await press()
    await waitFor(() => expect(s.now.name).toBe("Mine"))
    expect(s.saves[1].expected).toEqual({ name: "Theirs", description: "Reads invoices.", definition_hash: "h2" })
    await waitFor(() => expect(screen.queryByText(/Changed elsewhere/)).toBeNull())
  })

  it("does not put back a purpose or steps somebody replaced", async () => {
    const steps = [{ id: "new", type: "agent_run", agent_slug: "nora", prompt: "New step" }]
    const s = server({ name: "Invoice intake", description: "Their purpose.", hash: "h2", steps })
    render(<Page detail={s.detail} />)
    await loaded()
    typeName("Mine")
    await press()
    expect(await screen.findByText("Changed elsewhere. Save to keep your changes.")).toBeInTheDocument()
    expect(screen.getByDisplayValue("Their purpose.")).toBeInTheDocument()
    await loaded()
    await press()
    await waitFor(() => expect(s.now.name).toBe("Mine"))
    expect(s.now.description).toBe("Their purpose.")
    expect(s.now.steps).toEqual(steps)
  })

  it("does not take its own save for somebody else's when the refresh is late", async () => {
    const s = server({ name: "Invoice intake", description: "Reads invoices.", hash: "h" })
    render(<Page detail={s.detail} refresh={false} />)
    await loaded()
    typeName("First")
    await press()
    await waitFor(() => expect(s.now.name).toBe("First"))
    typeName("Second")
    await press()
    await waitFor(() => expect(s.now.name).toBe("Second"))
    expect(screen.queryByText(/Changed elsewhere/)).toBeNull()
  })

  // The save landed but its answer broke off, and the page did not refresh.
  async function afterCutAnswer(detailAnswer: (s: ReturnType<typeof server>) => unknown) {
    const s = server({ name: "Invoice intake", description: "Reads invoices.", hash: "h" })
    const answers = h.fetcher.getMockImplementation()!
    let cut = true
    h.fetcher.mockImplementation(async (url: string, init?: RequestInit) => {
      if (url.endsWith("/pipelines/invoice-intake")) return detailAnswer(s)
      const res = await answers(url, init)
      if (!url.endsWith("/pipelines/save") || !cut) return res
      cut = false
      return { ...res, json: async () => { throw new TypeError("terminated") } }
    })
    render(<Page detail={s.detail} refresh={false} />)
    await loaded()
    typeName("First")
    await press()
    await waitFor(() => expect(s.now.name).toBe("First"))
    typeName("Second")
    return s
  }
  const theirSteps = [{ id: "new", type: "agent_run", agent_slug: "nora", prompt: "New step" }]

  it("after a cut answer reads the steps again and renames those", async () => {
    const s = await afterCutAnswer((s) => json(s.detail()))
    Object.assign(s.now, { steps: theirSteps, hash: "theirs" })
    await press()
    await waitFor(() => expect(s.now.name).toBe("Second"))
    expect(s.saves[1].expected).toEqual({ name: "First", description: "Reads invoices.", definition_hash: "theirs" })
    expect(s.now.steps).toEqual(theirSteps)
  })

  it("after a cut answer still notices somebody else's name", async () => {
    const s = await afterCutAnswer((s) => json(s.detail()))
    Object.assign(s.now, { name: "Theirs", hash: "theirs" })
    await press()
    expect(await screen.findByText("Changed elsewhere to “Theirs”. Save to replace it.")).toBeInTheDocument()
    expect(s.now.name).toBe("Theirs")
  })

  it.each([
    ["the read fails", () => json({ error: "unavailable" }, 503)],
    ["the read has no hash", (s: ReturnType<typeof server>) => json({ ...s.detail(), definition_hash: "" })],
  ])("saves nothing after a cut answer when %s, and keeps the text", async (_, detailAnswer) => {
    const s = await afterCutAnswer(detailAnswer)
    Object.assign(s.now, { steps: theirSteps, hash: "theirs" })
    await press()
    expect(await screen.findByText(/Could not check what is saved now, so nothing was saved/)).toBeInTheDocument()
    expect(s.saves).toHaveLength(1)
    expect(s.now.steps).toEqual(theirSteps)
    expect(screen.getByLabelText(/^Name/)).toHaveValue("Second")
  })

  it("says so on the Steps tab too", async () => {
    const s = server({ name: "Theirs", description: "Reads invoices.", hash: "h2" })
    const view = render(<Page detail={s.detail} />)
    await loaded()
    typeName("Mine")
    view.rerender(<Page detail={s.detail} tab="steps" />)
    await press()
    expect(await screen.findByText("Changed elsewhere. Save to keep your changes.")).toBeInTheDocument()
  })

  describe("and the page refreshed before the save", () => {
    // `refresh` brings what the server holds now, as a live update would.
    function open(s: ReturnType<typeof server>) {
      let refresh!: () => void
      function Live() {
        const [r, setR] = React.useState(routine)
        refresh = () => act(() => setR(s.detail()))
        return <PageSaveProvider><Editor r={r} onChanged={vi.fn()} tab="settings" /></PageSaveProvider>
      }
      render(<Live />)
      return () => refresh()
    }
    const theirs = "Changed elsewhere to “Theirs”. Save to replace it."

    it("says so under the edited field at once, and the first save replaces it", async () => {
      const s = server({ name: "Invoice intake", description: "Reads invoices.", hash: "h" })
      const refresh = open(s)
      await loaded()
      typeName("Mine")
      Object.assign(s.now, { name: "Theirs", hash: "h2" })
      refresh()
      expect(await screen.findByText(theirs)).toBeInTheDocument()
      expect(screen.getByLabelText(/^Name/)).toHaveValue("Mine")
      expect(s.saves).toHaveLength(0)
      await loaded()
      await press()
      await waitFor(() => expect(s.now.name).toBe("Mine"))
      expect(s.saves).toHaveLength(1)
      expect(s.saves[0].expected).toEqual({ name: "Theirs", description: "Reads invoices.", definition_hash: "h2" })
      await waitFor(() => expect(screen.queryByText(/Changed elsewhere/)).toBeNull())
    })

    it("takes the notice away when the other value is typed in", async () => {
      const s = server({ name: "Theirs", description: "Reads invoices.", hash: "h2" })
      const refresh = open(s)
      await loaded()
      typeName("Mine")
      refresh()
      await screen.findByText(theirs)
      typeName("Theirs")
      expect(screen.queryByText(/Changed elsewhere/)).toBeNull()
    })

    it.each([
      ["Name", /^Name/, "Invoice intake", { name: "Theirs" }],
      ["Purpose", /^Purpose/, "Reads invoices.", { description: "Theirs" }],
    ])("%s: an added space is an edit too", async (_, label, value, change) => {
      const s = server({ name: "Invoice intake", description: "Reads invoices.", hash: "h" })
      const refresh = open(s)
      await loaded()
      fireEvent.change(screen.getByLabelText(label), { target: { value: `${value} ` } })
      Object.assign(s.now, change, { hash: "h2" })
      refresh()
      expect(await screen.findByText(theirs)).toBeInTheDocument()
      expect(screen.getByLabelText(label)).toHaveValue(`${value} `)
    })

    it.each([
      ["refused", async () => json({ error: "Forbidden" }, 403), true],
      ["lost", async () => { throw new TypeError("Failed to fetch") }, false],
      ["a server error", async () => json({ error: "Failed to save pipeline" }, 500), false],
    ])("after a save that was %s, the same name coming back is told apart from its own", async (_, answer, somebodyElses) => {
      const s = server({ name: "Invoice intake", description: "Reads invoices.", hash: "h" })
      const answers = h.fetcher.getMockImplementation()!
      const tried = vi.fn(answer)
      h.fetcher.mockImplementation(async (url: string, init?: RequestInit) => (url.endsWith("/pipelines/save") ? tried() : answers(url, init)))
      const refresh = open(s)
      await loaded()
      typeName("B")
      await press()
      await waitFor(() => expect(tried).toHaveBeenCalledTimes(1))
      await waitFor(() => expect(bar().getByRole("button", { name: "Save" })).toBeEnabled())
      typeName("B and C")
      Object.assign(s.now, { name: "B", hash: "h2" })
      refresh()
      await loaded()
      expect(screen.getByLabelText(/^Name/)).toHaveValue("B and C")
      expect(screen.queryAllByText("Changed elsewhere to “B”. Save to replace it.")).toHaveLength(somebodyElses ? 1 : 0)
    })

    it("does not call its own saved name somebody else's", async () => {
      const s = server({ name: "Invoice intake", description: "Reads invoices.", hash: "h" })
      const refresh = open(s)
      await loaded()
      typeName("First ")
      await press()
      await waitFor(() => expect(s.now.name).toBe("First"))
      await waitFor(() => expect(screen.queryByRole("button", { name: "Save" })).toBeNull())
      typeName("First and more")
      refresh()
      await loaded()
      expect(screen.getByLabelText(/^Name/)).toHaveValue("First and more")
      expect(screen.queryByText(/Changed elsewhere/)).toBeNull()
    })
  })
})
