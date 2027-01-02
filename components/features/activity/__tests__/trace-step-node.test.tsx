import { describe, it, expect, vi, beforeEach } from "vitest"
import { render, screen, fireEvent, waitFor } from "@testing-library/react"
import { toast } from "sonner"
import { waitpointDecide } from "@/lib/api/waitpoints"
import { TraceStepNode } from "../trace-step-node"
import type { NodeProps } from "@xyflow/react"
import type { StepStatus } from "@/lib/trace/types"

// Stale Approve/Deny bugfix (feedback 2026-07-02): a waitpoint that
// was approved elsewhere left the trace-canvas wait node with armed
// Approve/Deny buttons — clicking produced the red "waitpoint:
// already decided or expired" toast forever. The node must (a) derive
// a resolved label from the step status when the decision landed
// elsewhere, (b) swap its own buttons for the label after a
// successful decide, and (c) recover gracefully into the resolved
// state when the API answers "already decided".

// React Flow's Handle needs a zustand store provider; the node under
// test only needs the visual shell.
vi.mock("@xyflow/react", () => ({
  Handle: () => null,
  Position: { Left: "left", Right: "right" },
}))

// HoverCard chrome is irrelevant here — pass children through.
vi.mock("../step-hover-card", () => ({
  StepHoverCard: ({ children }: { children?: React.ReactNode }) => <>{children}</>,
}))

vi.mock("sonner", () => ({
  toast: { success: vi.fn(), error: vi.fn(), info: vi.fn() },
}))

// Partial: isAlreadyDecidedError moved into this module so the inbox could
// share it, and these tests want the real predicate — it is the rule under
// test when a 409 has to read as a resolution rather than a failure.
vi.mock("@/lib/api/waitpoints", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/lib/api/waitpoints")>()),
  waitpointDecide: vi.fn(),
}))

function renderWaitNode(
  status: StepStatus,
  waitpoint: { token: string; workspaceId: string } | undefined = {
    token: "tok-1",
    workspaceId: "ws-1",
  },
) {
  const data = {
    step: { id: "gate", type: "wait", wait: { kind: "approval" } },
    status,
    selected: false,
    waitpoint,
  }
  return render(<TraceStepNode {...({ data } as unknown as NodeProps)} />)
}

const approveBtn = () => screen.queryByRole("button", { name: /approve waitpoint/i })
const denyBtn = () => screen.queryByRole("button", { name: /deny waitpoint/i })

describe("<TraceStepNode> waitpoint actions", () => {
  it("N5 directs a typed decision to Inbox instead of sending an empty answer", () => {
    const data = {
      step: {
        id: "gate",
        type: "wait",
        wait: {
          kind: "approval",
          decision_form: {
            fields: [],
            actions: [
              { id: "go", label: "Go", approved: true },
              { id: "stop", label: "Stop", approved: false },
            ],
          },
        },
      },
      status: "waiting",
      selected: false,
      waitpoint: { token: "tok-1", workspaceId: "ws-1" },
    }
    render(<TraceStepNode {...({ data } as unknown as NodeProps)} />)
    expect(screen.getByRole("link", { name: "Answer in Inbox" })).toHaveAttribute("href", "/inbox")
    expect(approveBtn()).not.toBeInTheDocument()
    expect(denyBtn()).not.toBeInTheDocument()
  })
  beforeEach(() => {
    vi.mocked(waitpointDecide).mockResolvedValue({ ok: true })
  })

  it("renders active Approve/Deny while the waitpoint is pending", () => {
    renderWaitNode("waiting")
    expect(approveBtn()).toBeInTheDocument()
    expect(denyBtn()).toBeInTheDocument()
  })

  it("renders a resolved label instead of buttons when the step already succeeded", () => {
    // Approved elsewhere: run resumed, step status advanced to
    // success, but the stale token is still passed down.
    renderWaitNode("success")
    expect(approveBtn()).not.toBeInTheDocument()
    expect(denyBtn()).not.toBeInTheDocument()
    expect(screen.getByRole("status")).toHaveTextContent(/approved/i)
  })

  it("renders the denied label when the step failed", () => {
    renderWaitNode("failed")
    expect(approveBtn()).not.toBeInTheDocument()
    expect(screen.getByRole("status")).toHaveTextContent(/denied/i)
  })

  it("swaps buttons for the approved label after a successful approve", async () => {
    renderWaitNode("waiting")
    fireEvent.click(approveBtn()!)
    await waitFor(() => {
      expect(screen.getByRole("status")).toHaveTextContent(/approved/i)
    })
    expect(approveBtn()).not.toBeInTheDocument()
    expect(denyBtn()).not.toBeInTheDocument()
    expect(toast.success).toHaveBeenCalled()
  })

  it("recovers into the resolved state on an already-decided error", async () => {
    vi.mocked(waitpointDecide).mockResolvedValue({
      ok: false,
      error: "waitpoint: already decided or expired",
      status: 409,
    })
    renderWaitNode("waiting")
    fireEvent.click(approveBtn()!)
    await waitFor(() => {
      expect(screen.getByRole("status")).toHaveTextContent(/already decided/i)
    })
    // Buttons must NOT come back — that's the reported bug.
    expect(approveBtn()).not.toBeInTheDocument()
    expect(denyBtn()).not.toBeInTheDocument()
    // No red error toast for the graceful path.
    expect(toast.error).not.toHaveBeenCalled()
  })

  it("recognises already-decided from the error string without a status code", async () => {
    vi.mocked(waitpointDecide).mockResolvedValue({
      ok: false,
      error: "waitpoint: already decided or expired",
    })
    renderWaitNode("waiting")
    fireEvent.click(denyBtn()!)
    await waitFor(() => {
      expect(screen.getByRole("status")).toHaveTextContent(/already decided/i)
    })
  })

  it("keeps the buttons armed on an unrelated decide error", async () => {
    vi.mocked(waitpointDecide).mockResolvedValue({
      ok: false,
      error: "internal error",
      status: 500,
    })
    renderWaitNode("waiting")
    fireEvent.click(approveBtn()!)
    await waitFor(() => {
      expect(toast.error).toHaveBeenCalledWith("internal error", { duration: Infinity })
    })
    expect(approveBtn()).toBeInTheDocument()
    expect(denyBtn()).toBeInTheDocument()
  })
})

// `query` and `foreach` were missing from StepKind, so both fell
// through KIND_VISUAL's agent_run fallback and rendered as agent
// turns — a loop drawn as a single agent step reads as truthful,
// which is worse than an unknown-kind node. These pin the subtitle
// against the field names the Go DSL actually puts on the wire
// (QueryStep.Source, ForeachStep.Items — internal/pipeline/types.go),
// because a name we invent here renders a blank label on every real
// run of that kind.
function renderStep(step: Record<string, unknown>) {
  const data = { step, status: "pending" as StepStatus, selected: false }
  return render(<TraceStepNode {...({ data } as unknown as NodeProps)} />)
}

describe("<TraceStepNode> query subtitle", () => {
  it("names the source the query reads", () => {
    renderStep({ id: "digest", type: "query", query: { source: "pipeline_runs" } })
    expect(screen.getByText("pipeline_runs")).toBeInTheDocument()
    expect(screen.getByText("query")).toBeInTheDocument()
  })

  it("falls back to a generic label when the source is absent", () => {
    renderStep({ id: "digest", type: "query" })
    expect(screen.getByText("datastore")).toBeInTheDocument()
  })
})

describe("<TraceStepNode> foreach subtitle", () => {
  it("shows what the loop iterates over", () => {
    renderStep({
      id: "sbirat",
      type: "foreach",
      foreach: { items: "{{ steps.worklist.output }}", as: "polozka" },
    })
    expect(screen.getByText("over {{ steps.worklist.output }}")).toBeInTheDocument()
    expect(screen.getByText("foreach")).toBeInTheDocument()
  })

  it("falls back to a generic label when items is absent", () => {
    renderStep({ id: "sbirat", type: "foreach" })
    expect(screen.getByText("loop")).toBeInTheDocument()
  })
})

describe("what the activity view says after a decision", () => {
  it.each([
    [true, true, "Approved. Waiting for an administrator to resume the queue."], [true, false, "Approved"], [true, undefined, "Approved"], [false, true, "Denied"],
  ])("approved %s, paused %s: %s", async (approved, queuePaused, text) => {
    vi.mocked(toast.success).mockClear()
    vi.mocked(waitpointDecide).mockResolvedValue({ ok: true, queuePaused })
    renderWaitNode("waiting")
    fireEvent.click((approved ? approveBtn() : denyBtn())!)
    await waitFor(() => expect(vi.mocked(toast.success).mock.calls[0]?.[0]).toBe(text))
  })
})
