import { describe, expect, it } from "vitest"
import {
  routineResultLabel,
  routineRunPresentation,
  routineStoppingPointLabel,
  routineRunExplanation,
} from "../routine-run-presentation"
import { slashFieldsFromRoutineInputs, routineInputsFromValues } from "../routine-inputs"

describe("routine result and execution identity", () => {
  it("keeps a completed engine run with failed review visibly unsuccessful", () => {
    expect(routineRunPresentation({ status: "completed", outcome: "FAILED" }).tone).toBe(
      "destructive",
    )
    expect(routineRunPresentation({ status: "completed", outcome: "NEEDS_HUMAN" }).tone).toBe(
      "warn",
    )
  })
  it("does not invent a business interpretation for false", () => {
    expect(routineResultLabel("false", { outputs: [{ name: "spike" }] })).toBeNull()
    expect(routineRunPresentation({ status: "completed" }).label).toBe("Completed")
  })
  it("uses only declared labels from the executed recipe, including object outputs", () => {
    const definition = {
      outputs: [
        { name: "spike", value_labels: { false: "Limit not exceeded", true: "Limit exceeded" } },
      ],
    }
    expect(routineResultLabel("false", definition)).toBe("Limit not exceeded")
    expect(routineResultLabel('{"spike":true}', definition)).toBe("Limit exceeded")
    expect(routineResultLabel('{"unrelated":false}', definition)).toBeNull()
    expect(routineResultLabel("toString", definition)).toBeNull()
  })
  it("shows a human label without changing the programmatic key or type", () => {
    const fields = slashFieldsFromRoutineInputs([
      { name: "threshold_usd", label: "Cost limit (USD)", type: "number", default: 5 },
    ])
    expect(fields[0].label).toBe("Cost limit (USD)")
    expect(routineInputsFromValues(fields, { threshold_usd: "7" })).toEqual({ threshold_usd: 7 })
  })
})

describe("client run explanations", () => {
  it.each([
    ["PARTIAL", "Partially completed", "warn"],
    ["NO_CHANGE", "No change needed", "success"],
    ["WORK_CREATED", "Follow-up work created", "blue"],
    ["CANCELLED", "Stopped", "default"],
  ])("preserves %s business outcome", (outcome, label, tone) => {
    expect(routineRunPresentation({ status: "completed", outcome })).toEqual({ label, tone })
  })
  it("does not mistake every wait for a human decision", () => {
    expect(routineRunPresentation({ status: "waiting" }).label).toBe("Waiting")
    expect(routineRunExplanation({ status: "queued" }, "event").title).toBe("Waiting to start")
    expect(routineRunExplanation({ status: "waiting" }, "event").title).toBe("Waiting for an event")
    expect(routineRunExplanation({ status: "running" }, "datetime").title).toBe(
      "Waiting until a scheduled time",
    )
    expect(routineRunExplanation({ status: "waiting" }, "approval").title).toBe(
      "A review is needed",
    )
    expect(routineRunExplanation({ status: "waiting" }).detail).toContain(
      "No human decision has been confirmed",
    )
  })
  it("keeps recorded work separate from missing completion and arbitrary errors", () => {
    expect(
      routineRunExplanation({
        status: "completed",
        outcome: "FAILED",
        error_message: "no outcome reported",
        output: "report",
      }).title,
    ).toContain("result was recorded")
    expect(routineRunExplanation({ status: "failed", error_message: "fetch failed" }).title).toBe(
      "This run could not finish",
    )
    expect(
      routineRunExplanation({ status: "completed", outcome: "SUCCEEDED", output: "false" }).title,
    ).toBe("Completed")
  })
  it.each([
    ["script cancelled or timed out; process termination could not be confirmed, so the script may still finish, with its effects: x", true],
    ["agent exec detached and still running; the step has no confirmed result", true],
    ["script cancelled or timed out; process group stopped", false],
    [undefined, false],
  ])("says on a stopped run whether its step may still finish: %s", (error_message, stays) => {
    const { title, detail } = routineRunExplanation({ status: "cancelled", error_message })
    expect(title).toBe("Run stopped")
    expect(detail.includes("may still finish")).toBe(stays)
  })
  it("does not report stale waits as active after stop", () => {
    expect(routineRunExplanation({ status: "cancelled" }, "approval").title).toBe("Run stopped")
  })
})

describe("one priority for runtime state and recorded outcome", () => {
  it.each([
    ["cancelled", "PARTIAL", "Stopped", "Run stopped"],
    ["canceled", "NO_CHANGE", "Stopped", "Run stopped"],
    ["cancelled", "FAILED", "Stopped", "Run stopped"],
    ["failed", "NEEDS_HUMAN", "Failed", "This run could not finish"],
    ["interrupted", "FAILED", "Interrupted", "Run interrupted"],
    ["running", "NEEDS_HUMAN", "Running", "Work is in progress"],
  ])("%s with %s does not produce contradictory headings", (status, outcome, label, title) => {
    const run = { status, outcome }
    expect(routineRunPresentation(run).label).toBe(label)
    expect(routineRunExplanation(run).title).toBe(title)
  })
})

describe("the stopping-point lead-in agrees with the verdict beside it", () => {
  it.each([
    ["cancelled", undefined, "Stopped at step"],
    ["canceled", undefined, "Stopped at step"],
    ["running", "CANCELLED", "Stopped at step"],
    ["interrupted", undefined, "Interrupted at step"],
    ["failed", "FAILED", "Failed step"],
    ["completed", "SUCCEEDED", "Failed step"],
  ])("%s / %s reads %s", (status, outcome, want) => {
    expect(routineStoppingPointLabel({ status, outcome })).toBe(want)
  })

  it("never calls a step failed on a run the rest of the screen calls stopped", () => {
    // The three strings a reader sees together on the run detail: the pill,
    // the heading and the lead-in above the recorded reason.
    const run = { status: "cancelled", outcome: "CANCELLED" }
    expect(routineRunPresentation(run).label).toBe("Stopped")
    expect(routineRunExplanation(run).title).toBe("Run stopped")
    expect(routineStoppingPointLabel(run)).not.toContain("Failed")
  })
})
