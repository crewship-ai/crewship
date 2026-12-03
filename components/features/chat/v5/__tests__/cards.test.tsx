import React from "react"
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import type { TurnPart } from "@/hooks/use-chat"

const answerHook = vi.hoisted(() => ({
  answer: vi.fn(),
  recovery: null as null | { answer: unknown; key: string },
  reviewConflict: vi.fn(),
  message: "",
}))
vi.mock("@/hooks/use-chat-decision-answer", () => ({ useChatDecisionAnswer: () => answerHook }))
const fetchMock = vi.hoisted(() => vi.fn())
vi.mock("@/lib/api-fetch", async importOriginal => ({ ...(await importOriginal<typeof import("@/lib/api-fetch")>()), apiFetch: fetchMock }))

import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { renderV5Card, V5TurnCards } from "../cards/render"
import { routineCostLine, routineCostMethodLabel, routineDraftRef } from "../cards/routine-proposal-card"
import { V5PlanCard } from "../cards/plan-card"
import { V5ApprovalCard } from "../cards/approval-card"
import { approvalModel } from "../cards/decision-model"
import { V5ResultCard } from "../cards/result-card"
import { approvalRef, askRef, cardCtx } from "./card-fixtures"

const part = (over: Partial<TurnPart>): TurnPart => ({ id: "p", type: "tool_call", content: "", timestamp: new Date(), ...over } as TurnPart)
const deferred = <T,>() => { let resolve!: (v: T) => void; const promise = new Promise<T>(r => { resolve = r }); return { promise, resolve } }

beforeEach(() => {
  answerHook.answer.mockReset(); answerHook.reviewConflict.mockReset(); answerHook.recovery = null; answerHook.message = ""
  fetchMock.mockReset()
  sessionStorage.clear()
})
afterEach(cleanup)

describe("K1 plan", () => {
  const plan = (steps: ("done" | "current" | "pending")[]) => ({ steps: steps.map((state, i) => ({ text: `Step ${i + 1}`, state })), done: steps.filter(s => s === "done").length, total: steps.length, complete: steps.every(s => s === "done") })

  it("shows progress and the steps while running", () => {
    render(<V5PlanCard plan={plan(["done", "current", "pending"])} />)
    expect(screen.getByText("1 of 3 done")).toBeTruthy()
    expect(screen.getAllByRole("listitem").map(li => li.getAttribute("data-state"))).toEqual(["done", "current", "pending"])
  })

  it("collapses a finished plan and opens on demand", () => {
    render(<V5PlanCard plan={plan(["done", "done"])} />)
    const toggle = screen.getByRole("button", { expanded: false })
    expect(screen.queryByRole("list")).toBeNull()
    fireEvent.click(toggle)
    expect(screen.getAllByRole("listitem")).toHaveLength(2)
  })

  it("collapses when it completes on screen", () => {
    const { rerender } = render(<V5PlanCard plan={plan(["done", "current"])} />)
    expect(screen.getByRole("list")).toBeTruthy()
    rerender(<V5PlanCard plan={plan(["done", "done"])} />)
    expect(screen.queryByRole("list")).toBeNull()
  })

  it("renders only the newest plan of a turn", () => {
    const todo = part({ id: "old", content: "TodoWrite", metadata: { tool_name: "TodoWrite", input: { todos: [{ content: "A", status: "pending" }] } } })
    expect(renderV5Card(todo, cardCtx(), { latestPlanId: "new" })).toBeNull()
  })
})

describe("K2 question", () => {
  const mount = (ref = askRef(), over = {}) => {
    const ctx = cardCtx({ decisions: [ref], ...over })
    return render(<V5TurnCards runId="run-1" ctx={ctx} />)
  }

  it("shows numbered options, the recommendation, other and the inbox footer", () => {
    mount()
    expect(screen.getByText("Which source should I use?")).toBeTruthy()
    expect(screen.getByText("Recommended")).toBeTruthy()
    expect(screen.getByText("Fast, paywalled")).toBeTruthy()
    expect(screen.getByPlaceholderText("Something else…")).toBeTruthy()
    expect(screen.getByText(/Scout waits for your answer · it is also in your Inbox/)).toBeTruthy()
  })

  it("does not claim an Inbox item that does not exist", () => {
    mount(askRef({ in_inbox: false }))
    expect(screen.getByText(/Scout waits for your answer/).textContent).not.toMatch(/Inbox/)
  })

  it("sends one answer on a double click and delivers it to the agent once", async () => {
    const pending = deferred<string>()
    answerHook.answer.mockReturnValue(pending.promise)
    const sendMessage = vi.fn().mockResolvedValue(true)
    mount(askRef(), { sendMessage })
    const option = screen.getByRole("button", { name: /Reuters/ })
    fireEvent.click(option); fireEvent.click(option)
    fireEvent.click(screen.getByRole("button", { name: /AP/ }))
    expect(answerHook.answer).toHaveBeenCalledTimes(1)
    expect(answerHook.answer.mock.calls[0][0]).toMatchObject({ action: "answer", values: { answer: "Reuters" }, source_id: "source-1", expected_version: "v1" })
    await act(async () => { pending.resolve("saved") })
    await waitFor(() => expect(sendMessage).toHaveBeenCalledTimes(1))
    expect(sendMessage).toHaveBeenCalledWith("Which source should I use? — Reuters")
  })

  it("accepts free text when another answer is allowed", async () => {
    answerHook.answer.mockResolvedValue("saved")
    mount(askRef(), { sendMessage: vi.fn().mockResolvedValue(true) })
    const input = screen.getByPlaceholderText("Something else…")
    fireEvent.change(input, { target: { value: "Bloomberg" } })
    fireEvent.keyDown(input, { key: "Enter" })
    await waitFor(() => expect(answerHook.answer).toHaveBeenCalledTimes(1))
    expect(answerHook.answer.mock.calls[0][0].values).toEqual({ answer: "Bloomberg" })
  })

  it("hides free text when only the options are allowed", () => {
    const ref = askRef()
    const field = ref.decision.fields[0]
    if (field.type === "choice") field.allow_other = false
    mount(ref)
    expect(screen.queryByPlaceholderText("Something else…")).toBeNull()
  })

  it("shows the chosen answer once answered", () => {
    mount(askRef({ status: "answered", allowed_actions: ["view"], resolution: { answered_by: "viewer", answered_at: "2026-12-01T09:00:00Z", values: { answer: "AP" } } }))
    expect(screen.getByText("You chose")).toBeTruthy()
    expect(screen.getByText("AP")).toBeTruthy()
    expect(screen.queryByRole("button")).toBeNull()
  })

  it("names who answered elsewhere", () => {
    mount(askRef({ status: "answered", allowed_actions: ["view"], resolution: { answered_by: "u2", answered_at: "2026-12-01T09:00:00Z", values: { answer: "AP" } } }), { userName: () => "Eva" })
    expect(screen.getByText(/Eva chose/)).toBeTruthy()
  })

  it("offers delivery when the answer has not reached the agent", async () => {
    const sendMessage = vi.fn().mockResolvedValue(true)
    mount(askRef({ status: "answered", allowed_actions: ["view"], resolution: { answered_by: "viewer", answered_at: "2026-12-01T09:00:00Z", values: { answer: "AP" } } }), { sendMessage, answerDelivered: () => false })
    fireEvent.click(screen.getByRole("button", { name: "Send it to Scout" }))
    await waitFor(() => expect(sendMessage).toHaveBeenCalledTimes(1))
  })

  it("shows expired and withdrawn questions without actions", () => {
    mount(askRef({ status: "expired", allowed_actions: ["view"] }))
    expect(screen.getByText("This question expired without an answer.")).toBeTruthy()
    cleanup()
    mount(askRef({ status: "cancelled", allowed_actions: ["view"] }))
    expect(screen.getByText("This question was withdrawn.")).toBeTruthy()
    expect(screen.queryByRole("button")).toBeNull()
  })

  it("reconciles when the question was decided elsewhere", async () => {
    answerHook.answer.mockResolvedValue("conflict")
    const reconcileDecisions = vi.fn()
    mount(askRef(), { reconcileDecisions })
    fireEvent.click(screen.getByRole("button", { name: /AP/ }))
    await waitFor(() => expect(screen.getByText(/answered somewhere else/)).toBeTruthy())
    expect(reconcileDecisions).toHaveBeenCalled()
    expect(answerHook.reviewConflict).toHaveBeenCalled()
  })

  it("offers to resend the same answer after an unknown outcome", async () => {
    answerHook.answer.mockResolvedValueOnce("unknown").mockResolvedValueOnce("saved")
    mount(askRef(), { sendMessage: vi.fn().mockResolvedValue(true) })
    fireEvent.click(screen.getByRole("button", { name: /AP/ }))
    fireEvent.click(await screen.findByRole("button", { name: "Send the same answer again" }))
    await waitFor(() => expect(answerHook.answer).toHaveBeenCalledTimes(2))
    expect(answerHook.answer.mock.calls[1][1]).toBe(answerHook.answer.mock.calls[0][1])
  })

  it("says who can answer when the viewer cannot", () => {
    mount(askRef({ allowed_actions: ["view"] }))
    expect(screen.getByText("Only a workspace manager can answer this.")).toBeTruthy()
  })

  it("consumes the ask_person tool call", () => {
    expect(renderV5Card(part({ metadata: { tool_name: "mcp__crewship-notify__ask_person" } }), cardCtx())).toBeNull()
  })
})

describe("K3 approval", () => {
  it("asks a human question with rule, preview and two actions", () => {
    render(<V5TurnCards triggerMessageId="trigger-1" ctx={cardCtx({ decisions: [approvalRef({ expires_at: new Date(Date.now() + 23 * 3600e3).toISOString() })], messageText: () => "Post the digest to #lending" })} />)
    expect(screen.getByText("Allow Scout to run this?")).toBeTruthy()
    expect(screen.getByText(/Rule “Runs in this crew need approval” · expires in 23 h/)).toBeTruthy()
    expect(screen.getByLabelText("What will run").textContent).toBe("Post the digest to #lending")
    expect(screen.getByRole("button", { name: "Allow once" })).toBeTruthy()
    expect(screen.getByRole("button", { name: "Deny" })).toBeTruthy()
    expect(screen.queryByRole("button", { name: /Always allow/ })).toBeNull()
    expect(screen.queryByText(/crew-whole-run-approval/)).toBeNull()
  })

  it("shows Always allow only when the source offers it", () => {
    render(<V5ApprovalCard model={approvalModel(approvalRef())} agentName="Scout" alwaysAllowPlace="#lending" />)
    expect(screen.getByRole("button", { name: "Always allow in #lending" })).toBeTruthy()
  })

  const waitpoint = (over: Parameters<typeof approvalRef>[0] = {}) => approvalRef({
    source: { type: "waitpoint", id: "wp-1", version: "v1" }, decision_type: "workflow", title: "Publish the digest?",
    ...over,
  }, "wp-1")
  const offer = { kind: "routine_gate" as const, scope_label: "Weekly digest", pipeline_slug: "weekly-digest", step_id: "publish", definition_hash: "h1", prior_approvals: 3 }

  it("records Always allow from the source's offer, then approves this one", async () => {
    fetchMock.mockResolvedValue(new Response(JSON.stringify({ id: "grant-1" }), { status: 201 }))
    answerHook.answer.mockResolvedValue("saved")
    render(<V5TurnCards runId="run-1" ctx={cardCtx({ decisions: [waitpoint({ can_always_allow: true, always_allow: offer })] })} />)
    fireEvent.click(screen.getByRole("button", { name: "Always allow in Weekly digest" }))
    await waitFor(() => expect(answerHook.answer).toHaveBeenCalledTimes(1))
    expect(fetchMock).toHaveBeenCalledTimes(1)
    const [url, init] = fetchMock.mock.calls[0]
    expect(url).toBe("/api/v1/workspaces/ws/pipelines/weekly-digest/trust")
    expect(JSON.parse(init.body)).toMatchObject({ step_id: "publish", definition_hash: "h1", prior_approvals: 3 })
    expect(answerHook.answer.mock.calls[0][0]).toMatchObject({ action: "approve" })
  })

  it("does not approve when the standing rule cannot be recorded", async () => {
    fetchMock.mockResolvedValue(new Response(JSON.stringify({ error: "routine changed since this was shown" }), { status: 409 }))
    render(<V5TurnCards runId="run-1" ctx={cardCtx({ decisions: [waitpoint({ can_always_allow: true, always_allow: offer })] })} />)
    fireEvent.click(screen.getByRole("button", { name: "Always allow in Weekly digest" }))
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1))
    await act(async () => {})
    expect(answerHook.answer).not.toHaveBeenCalled()
  })

  it("hides Always allow on a waitpoint without can_always_allow", () => {
    render(<V5TurnCards runId="run-1" ctx={cardCtx({ decisions: [waitpoint({ always_allow: offer })] })} />)
    expect(screen.getByRole("button", { name: /Allow/ })).toBeTruthy()
    expect(screen.queryByRole("button", { name: /Always allow/ })).toBeNull()
  })

  it("hides Always allow when the viewer cannot approve", () => {
    render(<V5ApprovalCard model={approvalModel(approvalRef({ allowed_actions: ["view"] }))} agentName="Scout" alwaysAllowPlace="#lending" />)
    expect(screen.queryByRole("button")).toBeNull()
    expect(screen.getByText("Waiting for an owner or admin to decide.")).toBeTruthy()
  })

  it("sends one decision on a double click", async () => {
    const pending = deferred<string>()
    answerHook.answer.mockReturnValue(pending.promise)
    render(<V5TurnCards runId="run-1" ctx={cardCtx({ decisions: [approvalRef()] })} />)
    const allow = screen.getByRole("button", { name: "Allow once" })
    fireEvent.click(allow); fireEvent.click(allow)
    fireEvent.click(screen.getByRole("button", { name: "Deny" }))
    expect(answerHook.answer).toHaveBeenCalledTimes(1)
    expect(answerHook.answer.mock.calls[0][0]).toMatchObject({ action: "approve", values: {} })
    await act(async () => { pending.resolve("saved") })
  })

  it.each([
    [{ status: "approved" as const, resolution: { answered_by: "viewer", answered_at: "2026-12-01T09:00:00Z", values: {} } }, "You allowed this"],
    [{ status: "rejected" as const, resolution: { answered_by: "viewer", answered_at: "2026-12-01T09:00:00Z", values: {} } }, "You denied this"],
    [{ status: "approved" as const, resolution: { answered_by: "u2", answered_at: "2026-12-01T09:00:00Z", values: {} } }, "Allowed by Eva"],
    [{ status: "expired" as const }, "This approval expired"],
    [{ status: "cancelled" as const }, "This approval was withdrawn"],
  ])("renders a receipt without actions (%#)", (over, title) => {
    render(<V5TurnCards runId="run-1" ctx={cardCtx({ decisions: [approvalRef({ allowed_actions: ["view"], ...over })], userName: () => "Eva" })} />)
    expect(screen.getByText(title)).toBeTruthy()
    expect(screen.queryByRole("button")).toBeNull()
  })
})

describe("K4 skill proposal", () => {
  const md = "---\nname: Weekly digest\n---\n1. Collect links\n2. Write summary\n"
  const call = part({ id: "skill", metadata: { tool_name: "Bash", input: { command: `curl -X POST localhost:9119/skills/author -d '${JSON.stringify({ content: md })}'` } } })
  const result = part({ type: "tool_result", content: JSON.stringify({ file_name: "weekly.md", slug: "weekly-digest", pending_review: true }) })

  it("saves through the review route once", async () => {
    fetchMock.mockImplementation((url: string) => Promise.resolve(url.includes("/approve") ? new Response("{}", { status: 200 }) : new Response(JSON.stringify([{ file_name: "weekly.md" }]), { status: 200 })))
    render(<>{renderV5Card(call, cardCtx({ viewerRole: "ADMIN", crewId: "crew-1", crewName: "Research crew" }), { result })}</>)
    expect(screen.getByText("Save as a skill: Weekly digest")).toBeTruthy()
    const save = screen.getByRole("button", { name: "Save skill" })
    fireEvent.click(save); fireEvent.click(save)
    await screen.findByText("Saved to Skills · Research crew can use it")
    const approves = fetchMock.mock.calls.filter(([url]) => String(url).includes("/approve"))
    expect(approves).toHaveLength(1)
    expect(JSON.parse(approves[0][1].body)).toEqual({ crew_id: "crew-1", file_name: "weekly.md" })
  })

  it("Edit first hands the written SKILL.md to the skill editor", async () => {
    fetchMock.mockResolvedValue(new Response(JSON.stringify([{ file_name: "weekly.md" }]), { status: 200 }))
    const onEditSkill = vi.fn()
    render(<>{renderV5Card(call, cardCtx({ viewerRole: "ADMIN", crewId: "crew-1", onEditSkill }), { result })}</>)
    fireEvent.click(screen.getByRole("button", { name: "Edit first" }))
    expect(onEditSkill).toHaveBeenCalledWith({ crewId: "crew-1", fileName: "weekly.md", slug: "weekly-digest", name: "Weekly digest", description: "", body: "1. Collect links\n2. Write summary" })
    const { skillDraftHref, takeSkillDraft } = await import("@/components/features/skills/skill-draft-handoff")
    const href = skillDraftHref({ name: "Weekly digest", description: "", body: "1. Collect links" }, "ws")
    const key = new URL(href, "http://x").searchParams.get("draft")!
    expect(href).toMatch(/^\/skills\?draft=.+&workspace_id=ws$/)
    expect(href).not.toContain("Collect")
    expect(takeSkillDraft(key)).toMatchObject({ name: "Weekly digest", body: "1. Collect links" })
    expect(takeSkillDraft(key)).toBeNull()
  })

  it("leaves the proposal in the Inbox on Not now", () => {
    fetchMock.mockResolvedValue(new Response(JSON.stringify([{ file_name: "weekly.md" }]), { status: 200 }))
    render(<>{renderV5Card(call, cardCtx({ viewerRole: "OWNER", crewId: "crew-1" }), { result })}</>)
    fireEvent.click(screen.getByRole("button", { name: "Not now" }))
    expect(screen.getByText(/stays in the Inbox/)).toBeTruthy()
    expect(fetchMock.mock.calls.some(([url]) => String(url).includes("/reject"))).toBe(false)
  })

  it("offers no actions to a member", () => {
    render(<>{renderV5Card(call, cardCtx({ viewerRole: "MEMBER", crewId: "crew-1" }), { result })}</>)
    expect(screen.queryByRole("button")).toBeNull()
    expect(screen.getByText(/reviews it in the Inbox/)).toBeTruthy()
  })

  it("shows drafting while the call runs", () => {
    render(<>{renderV5Card(call, cardCtx({ turnStreaming: true }))}</>)
    expect(screen.getByText("Drafting a skill…")).toBeTruthy()
  })
})

describe("K5 routine proposal", () => {
  const call = part({ metadata: { tool_name: "save_routine_draft", input: { slug: "ai-digest", draft: { document: { name: "Monday AI digest", trigger: { kind: "schedule", cron: "0 8 * * 1" } } } } } })
  const result = part({ type: "tool_result", content: JSON.stringify({ editor_url: "/routines?draft=ai-digest&draft_id=1&workspace=ws", published: false }) })
  const json = (body: unknown, status = 200) => ({ ok: status < 300, status, json: async () => body })
  const show = (ctx = cardCtx()) => render(<QueryClientProvider client={new QueryClient()}>{renderV5Card(call, ctx, { result })}</QueryClientProvider>)

  it("opens the draft editor from both actions", () => {
    fetchMock.mockReturnValue(new Promise(() => {}))
    const onOpenRoutineDraft = vi.fn()
    show(cardCtx({ onOpenRoutineDraft }))
    expect(screen.getByText("Monday AI digest")).toBeTruthy()
    fireEvent.click(screen.getByRole("button", { name: "Create routine" }))
    fireEvent.click(screen.getByRole("button", { name: "Change time" }))
    expect(onOpenRoutineDraft).toHaveBeenCalledTimes(2)
    expect(onOpenRoutineDraft).toHaveBeenCalledWith("/routines?draft=ai-digest&draft_id=1&workspace=ws")
  })

  it("loading: reads the draft's estimate and shows no cost line yet", () => {
    fetchMock.mockReturnValue(new Promise(() => {}))
    show()
    expect(fetchMock).toHaveBeenCalledWith("/api/v1/workspaces/ws/pipelines/ai-digest/cost-estimate")
    expect(screen.queryByTestId("v5-routine-cost")).toBeNull()
  })

  it("an estimate: ≈ $X per run with how it was worked out", async () => {
    fetchMock.mockResolvedValue(json({ estimate_usd: 0.4249, method: "recent_runs", sample_runs: 5, basis: "Average of the last 5 runs." }))
    show()
    const line = await screen.findByTestId("v5-routine-cost")
    expect(line).toHaveTextContent("≈ $0.42 per run")
    expect(line).toHaveAttribute("title", "Average of the last 5 runs.")
    expect(screen.getByTestId("v5-routine-cost-method")).toHaveTextContent("based on the last 5 runs")
  })

  it("routine cost wording reads naturally for one run or one agent step", async () => {
    expect(routineCostMethodLabel("recent_runs", 1)).toBe("based on the last run")
    expect(routineCostMethodLabel("recent_runs", 3)).toBe("based on the last 3 runs")
    expect(routineCostMethodLabel("agent_history", 4)).toBe("based on recent agent runs")
    const basis = "The usual cost of the routine's agent step, from that agent's recent runs."
    fetchMock.mockResolvedValue(json({ estimate_usd: 0.05, method: "agent_history", sample_runs: 4, basis }))
    show()
    const line = await screen.findByTestId("v5-routine-cost")
    expect(line).toHaveAttribute("title", basis)
    expect(line).toHaveTextContent("≈ $0.05 per run · based on recent agent runs")
    expect(line.textContent).not.toMatch(/Sum over|1 agent steps|agents’/)
  })

  it("a member who may not see costs: no estimate read, no cost line", () => {
    show(cardCtx({ viewerRole: "MEMBER" }))
    expect(fetchMock).not.toHaveBeenCalledWith("/api/v1/workspaces/ws/pipelines/ai-digest/cost-estimate")
    expect(screen.queryByTestId("v5-routine-cost")).toBeNull()
  })

  it("method unknown: Cost per run not known yet", async () => {
    fetchMock.mockResolvedValue(json({ estimate_usd: null, method: "unknown", sample_runs: 0, basis: "Step summarise has no recorded run.", unknown_steps: ["summarise"] }))
    show()
    expect(await screen.findByTestId("v5-routine-cost")).toHaveTextContent("Cost per run not known yet")
  })

  it("no cost visibility (the field is absent): nothing, never 'free'", async () => {
    fetchMock.mockResolvedValue(json({ method: "recent_runs", sample_runs: 5, basis: "Average of the last 5 runs." }))
    show()
    await waitFor(() => expect(fetchMock).toHaveBeenCalled())
    await act(async () => {})
    expect(screen.queryByTestId("v5-routine-cost")).toBeNull()
    expect(screen.queryByText(/\$0|free/i)).toBeNull()
  })

  it("the estimate can't be read: the card stands without a cost line", async () => {
    fetchMock.mockResolvedValue(json({ error: "forbidden" }, 403))
    show()
    await waitFor(() => expect(fetchMock).toHaveBeenCalled())
    await act(async () => {})
    expect(screen.queryByTestId("v5-routine-cost")).toBeNull()
    expect(screen.getByText("Monday AI digest")).toBeTruthy()
  })
})

describe("K5 cost line", () => {
  it("rounds tiny amounts and says a model-free routine costs nothing per run", () => {
    expect(routineCostLine({ estimate_usd: 0.004, method: "agent_history", sample_runs: 3, basis: "b" })?.text).toBe("< $0.01 per run")
    expect(routineCostLine({ estimate_usd: 0, method: "no_model_steps", sample_runs: 0, basis: "b" })?.text).toBe("≈ $0.00 per run")
    expect(routineCostLine(undefined)).toBeNull()
    expect(routineDraftRef("/routines?draft=a&workspace=w")).toEqual({ workspaceId: "w", slug: "a" })
    expect(routineDraftRef("/routines?draft=a")).toBeNull()
  })
})

describe("K6 result", () => {
  it("shows drafting while doc_create runs and nothing after", () => {
    const running = part({ type: "activity", activity: { kind: "tool", name: "doc_create", state: "running", parameters: { title: "Q3 memo" } } } as Partial<TurnPart>)
    render(<>{renderV5Card(running, cardCtx({ turnStreaming: true }))}</>)
    expect(screen.getByText("Drafting…")).toBeTruthy()
    expect(screen.getByText("Q3 memo")).toBeTruthy()
    const done = part({ type: "activity", activity: { kind: "tool", name: "doc_create", state: "succeeded", output: "{}" } } as Partial<TurnPart>)
    expect(renderV5Card(done, cardCtx())).toBeNull()
  })

  it("opens a saved document from the server list", () => {
    const onOpenDocument = vi.fn()
    const documents = [{ page_id: "page-1", type: "document" as const, page_slug: "q3", title: "Q3 memo", revision: 2, created_at: "2026-12-01T09:00:00Z", agent_id: "a", agent_name: "Scout", run_id: "run-1", on_behalf_of_user_id: "viewer" }]
    render(<V5TurnCards runId="run-1" ctx={cardCtx({ documents, onOpenDocument })} />)
    expect(screen.getByText("Document · Version 2 · made by Scout")).toBeTruthy()
    fireEvent.click(screen.getByRole("button", { name: "Open Q3 memo" }))
    expect(onOpenDocument).toHaveBeenCalledWith({ workspaceId: "ws", pageId: "page-1", type: "document", mode: "latest" }, expect.any(HTMLElement))
  })

  it("is not clickable while drafting", () => {
    render(<V5ResultCard title="Memo" drafting onOpen={vi.fn()} />)
    expect(screen.queryByRole("button")).toBeNull()
  })
})
