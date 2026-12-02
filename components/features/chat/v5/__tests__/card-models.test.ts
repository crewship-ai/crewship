import { describe, expect, it } from "vitest"
import type { TurnPart } from "@/hooks/use-chat"
import { approvalModel, expiresIn, questionModel, ruleLabel, sessionAttention, SESSION_APPROVAL, SESSION_ASKS } from "../cards/decision-model"
import { latestPlanPartId, planFromPart } from "../cards/plan-model"
import { parseSkillDocument, routineProposalFromPart, skillProposalFromPart } from "../cards/proposal-model"
import { approvalRef, askRef } from "./card-fixtures"

const part = (over: Partial<TurnPart>): TurnPart => ({ id: "p", type: "tool_call", content: "", timestamp: new Date(), ...over } as TurnPart)

describe("plan model", () => {
  const todo = (statuses: string[]) => part({ content: "TodoWrite", metadata: { tool_name: "TodoWrite", input: { todos: statuses.map((status, i) => ({ content: `Step ${i + 1}`, status, activeForm: "" })) } } })

  it("counts progress from TodoWrite", () => {
    const plan = planFromPart(todo(["completed", "in_progress", "pending"]))!
    expect(plan.steps.map(s => s.state)).toEqual(["done", "current", "pending"])
    expect([plan.done, plan.total, plan.complete]).toEqual([1, 3, false])
  })

  it("marks the current step as waiting while a decision is pending", () => {
    expect(planFromPart(todo(["completed", "in_progress"]), { waitingForYou: true })!.steps[1].state).toBe("waiting")
  })

  it("is complete when every step is done", () => {
    expect(planFromPart(todo(["completed", "completed"]))!.complete).toBe(true)
  })

  it("reads typed activity parameters encoded as JSON", () => {
    const p = part({ type: "activity", activity: { kind: "tool", name: "TodoWrite", state: "succeeded", parameters: { todos: JSON.stringify([{ content: "A", status: "completed" }]) } } } as Partial<TurnPart>)
    expect(planFromPart(p)!.done).toBe(1)
  })

  it("reads a Codex todo_list and only names a current step while streaming", () => {
    const p = part({ type: "system", metadata: { subtype: "todo_list", items: [{ text: "A", completed: true }, { text: "B", completed: false }] } } as unknown as Partial<TurnPart>)
    expect(planFromPart(p, { streaming: true })!.steps.map(s => s.state)).toEqual(["done", "current"])
    expect(planFromPart(p)!.steps.map(s => s.state)).toEqual(["done", "pending"])
  })

  it("keeps only the newest plan of a turn live", () => {
    expect(latestPlanPartId([todo(["pending"]), { ...todo(["completed"]), id: "newer" }, part({ id: "x", content: "Read" })])).toBe("newer")
  })
})

describe("decision models", () => {
  it("maps options, recommendation, other and inbox", () => {
    const m = questionModel(askRef())
    expect(m.options[0]).toEqual({ value: "Reuters", label: "Reuters", description: "Fast, paywalled", recommended: true })
    expect([m.allowOther, m.inInbox, m.canAnswer]).toEqual([true, true, true])
  })

  it("cannot answer without the answer action", () => {
    expect(questionModel(askRef({ allowed_actions: ["view"] })).canAnswer).toBe(false)
  })

  it("reads the answer from the resolution", () => {
    const m = questionModel(askRef({ status: "answered", allowed_actions: ["view"], resolution: { answered_by: "viewer", answered_at: "2026-12-01T09:00:00Z", values: { answer: "AP" } } }))
    expect(m.answer).toBe("AP")
  })

  it("humanizes technical approval reasons", () => {
    expect(ruleLabel("crew-whole-run-approval: RequireWhen predicate matched")).toBe("Runs in this crew need approval")
    expect(ruleLabel("Posting outside the crew")).toBe("Posting outside the crew")
    expect(approvalModel(approvalRef()).canApprove).toBe(true)
    expect(approvalModel(approvalRef({ allowed_actions: ["view"] })).canApprove).toBe(false)
  })

  it("formats expiry", () => {
    const now = Date.parse("2026-12-01T00:00:00Z")
    expect(expiresIn("2026-12-01T23:00:00Z", now)).toBe("in 23 h")
    expect(expiresIn("2026-12-01T00:12:00Z", now)).toBe("in 12 min")
    expect(expiresIn("2026-11-30T00:00:00Z", now)).toBeNull()
  })
})

describe("session attention", () => {
  it("prefers an approval the viewer can decide", () => {
    expect(sessionAttention([askRef(), approvalRef()])).toBe(SESSION_APPROVAL)
  })
  it("names a question the viewer can answer", () => {
    expect(sessionAttention([askRef(), approvalRef({ allowed_actions: ["view"] })])).toBe(SESSION_ASKS)
  })
  it("is empty when nothing is pending for the viewer", () => {
    expect(sessionAttention([askRef({ allowed_actions: ["view"] }), approvalRef({ status: "expired", allowed_actions: ["view"] })])).toBeNull()
    expect(sessionAttention(undefined)).toBeNull()
  })
})

describe("decision card contract", () => {
  it("accepts option hints, allow_other and in_inbox", () => {
    expect(askRef().decision.in_inbox).toBe(true)
  })
  it("rejects two recommended options", () => {
    expect(() => askRef({ fields: [{ id: "answer", type: "choice", label: "Answer", required: true, options: [{ value: "a", label: "A", recommended: true }, { value: "b", label: "B", recommended: true }] }] })).toThrow()
  })
  it("accepts a free-text answer only when the choice allows another answer", () => {
    const resolution = { answered_by: "viewer", answered_at: "2026-12-01T09:00:00Z", values: { answer: "Bloomberg" } }
    expect(askRef({ status: "answered", allowed_actions: ["view"], resolution }).decision.resolution?.values.answer).toBe("Bloomberg")
    const strict = { id: "answer", type: "choice" as const, label: "Answer", required: true, options: [{ value: "a", label: "A" }, { value: "b", label: "B" }] }
    expect(() => askRef({ fields: [strict], status: "answered", allowed_actions: ["view"], resolution })).toThrow()
  })
})

describe("proposal models", () => {
  const skillMd = "---\nname: Weekly digest\ndescription: Summarize the week\n---\n# Weekly digest\n1. Collect links\n2. Write summary\n"
  const skillCall = part({ id: "s", metadata: { tool_name: "Bash", input: { command: `curl -s -X POST localhost:9119/skills/author -d '${JSON.stringify({ content: skillMd })}'` } } })

  it("parses SKILL.md front matter and steps", () => {
    expect(parseSkillDocument(skillMd)).toEqual({ name: "Weekly digest", description: "Summarize the week", steps: ["Collect links", "Write summary"] })
  })

  it("offers a skill only with the server's staged file", () => {
    expect(skillProposalFromPart(skillCall, undefined, true)!.state).toBe("drafting")
    expect(skillProposalFromPart(skillCall)).toBeNull()
    const ok = part({ type: "tool_result", content: JSON.stringify({ file_name: "weekly.md", slug: "weekly-digest", pending_review: true }) })
    expect(skillProposalFromPart(skillCall, ok)).toMatchObject({ state: "proposed", name: "Weekly digest", fileName: "weekly.md", body: "# Weekly digest\n1. Collect links\n2. Write summary" })
    const refused = part({ type: "tool_result", content: "{\"error\":\"blocked\"}" })
    expect(skillProposalFromPart(skillCall, refused)!.state).toBe("failed")
  })

  it("offers a routine only with a same-origin editor link", () => {
    const call = part({ metadata: { tool_name: "mcp__crewship-routines__save_routine_draft", input: { slug: "ai-digest", draft: { document: { name: "Monday AI digest", trigger: { kind: "schedule", cron: "0 8 * * 1" } } } } } })
    const ok = part({ type: "tool_result", content: JSON.stringify([{ type: "text", text: JSON.stringify({ editor_url: "/routines?draft=ai-digest&draft_id=1&workspace=ws" }) }]) })
    const r = routineProposalFromPart(call, ok)!
    expect(r.state).toBe("proposed")
    expect(r.name).toBe("Monday AI digest")
    expect(r.when).toMatch(/Monday/)
    const evil = part({ type: "tool_result", content: JSON.stringify({ editor_url: "https://evil.example/routines?x" }) })
    expect(routineProposalFromPart(call, evil)!.state).toBe("failed")
  })
})
