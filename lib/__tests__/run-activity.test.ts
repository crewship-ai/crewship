import { describe, it, expect } from "vitest"
import type { JournalEntry } from "@/lib/types/journal"
import {
  humanizeEntry,
  isRunInFlight,
  humanizeRun,
  formatBytes,
  awaitingApprovalRow,
  withAwaitingApproval,
  extractVerdict,
} from "@/lib/run-activity"
// formatDuration moved to lib/time as formatDurationPrecise (byte-identical).
import { formatDurationPrecise as formatDuration } from "@/lib/time"

/** Minimal JournalEntry factory — fills required fields, lets tests override. */
function entry(over: Partial<JournalEntry> & Pick<JournalEntry, "entry_type">): JournalEntry {
  return {
    id: over.id ?? "j_" + Math.random().toString(16).slice(2),
    workspace_id: "ws_1",
    ts: over.ts ?? "2026-06-26T10:31:00.000Z",
    severity: over.severity ?? "info",
    actor_type: over.actor_type ?? "agent",
    summary: over.summary ?? "",
    ...over,
  }
}

describe("formatBytes", () => {
  it("renders B / KB / MB", () => {
    expect(formatBytes(412)).toBe("412 B")
    expect(formatBytes(2048)).toBe("2.0 KB")
    expect(formatBytes(5 * 1024 * 1024)).toBe("5.0 MB")
  })
  it("is defensive about junk", () => {
    expect(formatBytes(undefined)).toBeNull()
    expect(formatBytes(-1)).toBeNull()
    expect(formatBytes(NaN)).toBeNull()
  })
})

describe("formatDuration", () => {
  it("renders ms / s", () => {
    expect(formatDuration(820)).toBe("820ms")
    expect(formatDuration(1200)).toBe("1.2s")
    expect(formatDuration(65000)).toBe("1m 5s")
  })
  it("is defensive", () => {
    expect(formatDuration(undefined)).toBeNull()
    expect(formatDuration(-5)).toBeNull()
  })
  it("spills rounding into the minute form — never 60.0s or 1m 60s", () => {
    expect(formatDuration(59_960)).toBe("1m 0s")
    expect(formatDuration(119_600)).toBe("2m 0s")
  })
})

describe("awaitingApprovalRow", () => {
  it("builds an amber awaiting row keyed by step", () => {
    const row = awaitingApprovalRow({ stepId: "approve", ts: "2026-06-29T13:15:10.000Z" })
    expect(row.tone).toBe("warn")
    expect(row.awaiting).toBe(true)
    expect(row.title).toContain("approve")
    expect(row.title).toContain("awaiting")
    expect(row.id).toBe("awaiting:approve")
  })

  it("falls back to a generic title + id when no step is known", () => {
    const row = awaitingApprovalRow({ ts: "2026-06-29T13:15:10.000Z" })
    expect(row.title).toBe("Awaiting your decision")
    expect(row.id).toBe("awaiting:approval")
  })
})

describe("withAwaitingApproval", () => {
  const rows = [
    { id: "a", ts: "2026-06-29T13:15:07.000Z", icon: (() => null) as never, tone: "active" as const, title: "Routine started" },
    { id: "b", ts: "2026-06-29T13:15:09.000Z", icon: (() => null) as never, tone: "default" as const, title: "Step draft" },
  ]

  it("returns rows unchanged when no pending approval", () => {
    expect(withAwaitingApproval(rows, null)).toBe(rows)
    expect(withAwaitingApproval(rows, undefined)).toBe(rows)
  })

  it("appends the awaiting row in chronological position", () => {
    const out = withAwaitingApproval(rows, { stepId: "approve", ts: "2026-06-29T13:15:10.000Z" })
    expect(out).toHaveLength(3)
    expect(out[2].awaiting).toBe(true)
    expect(out[2].id).toBe("awaiting:approve")
  })

  it("is idempotent — does not duplicate on re-render with the same waitpoint", () => {
    const once = withAwaitingApproval(rows, { stepId: "approve", ts: "2026-06-29T13:15:10.000Z" })
    const twice = withAwaitingApproval(once, { stepId: "approve", ts: "2026-06-29T13:15:10.000Z" })
    expect(twice).toHaveLength(3)
  })
})

describe("humanizeEntry", () => {
  it("shows server assignment refusal as a warning without closing its source run", () => {
    const row = humanizeEntry(entry({
      entry_type: "assignment.refused",
      severity: "warn",
      summary: "assignment refused: crews are not connected",
      payload: { task_sha256: "private-task-digest", reason: "crews_not_connected", http_status: 403 },
    }))
    expect(row).toMatchObject({ tone: "warn", title: "Assignment refused", detail: "assignment refused: crews are not connected" })
    expect(JSON.stringify(row)).not.toContain("private-task-digest")
    expect(isRunInFlight(["run.started", "assignment.refused"])).toBe(true)
  })

  it("run.started → active opener with actor", () => {
    const row = humanizeEntry(entry({ entry_type: "run.started", actor_id: "Riley", payload: { trigger_type: "issue" } }))
    expect(row).not.toBeNull()
    expect(row!.title).toBe("Run started")
    expect(row!.tone).toBe("active")
  })

  it("run.completed → success with cost + steps", () => {
    const row = humanizeEntry(entry({ entry_type: "run.completed", payload: { cost_usd: 0.0021, steps: 4, duration_ms: 7000 } }))
    expect(row!.title).toBe("Completed")
    expect(row!.tone).toBe("success")
    expect(row!.meta).toContain("$0.0021")
    expect(row!.meta).toContain("4 steps")
  })

  it("run.failed → error tone, error message as detail", () => {
    const row = humanizeEntry(entry({ entry_type: "run.failed", severity: "error", payload: { error: "boom" } }))
    expect(row!.tone).toBe("error")
    expect(row!.detail).toBe("boom")
  })

  it("network.egress → host title + status meta", () => {
    const row = humanizeEntry(entry({ entry_type: "network.egress", payload: { host: "news.ycombinator.com", method: "GET", status_code: 200 } }))
    expect(row!.title).toContain("news.ycombinator.com")
    expect(row!.meta).toContain("200")
  })

  it("exec.command → command as detail, exit/duration meta, error tone on nonzero exit", () => {
    const ok = humanizeEntry(entry({ entry_type: "exec.command", payload: { command: "curl -s x | grep y", exit_code: 0, duration_ms: 1200 } }))
    expect(ok!.detail).toContain("curl")
    expect(ok!.meta).toContain("1.2s")
    expect(ok!.tone).toBe("default")
    const bad = humanizeEntry(entry({ entry_type: "exec.command", payload: { command: "false", exit_code: 1 } }))
    expect(bad!.tone).toBe("error")
    expect(bad!.meta).toContain("exit 1")
  })

  it("exec.command accepts cmd alias for command", () => {
    const row = humanizeEntry(entry({ entry_type: "exec.command", payload: { cmd: "ls -la", exit_code: 0 } }))
    expect(row!.detail).toContain("ls -la")
  })

  // The orchestrator writes payload.cmd as the argv ARRAY, not a joined
  // string (internal/orchestrator/journal_exec_command.go): the payload
  // travels to the UI as a list so a redaction applied to a join would never
  // reach what is rendered. Read as a string it came back undefined, so every
  // agent exec.command row in the rail had no detail line at all.
  it("exec.command renders an argv array, the shape the orchestrator emits", () => {
    const row = humanizeEntry(entry({
      entry_type: "exec.command",
      payload: {
        cmd: ["claude", "--print", "--system-prompt", "[PROMPT:system-prompt omitted, 13561 chars]"],
        exit_code: 0,
      },
    }))
    expect(row!.detail).toBe("claude --print --system-prompt [PROMPT:system-prompt omitted, 13561 chars]")
  })

  it("exec.command ignores a non-string argv element rather than printing [object Object]", () => {
    const row = humanizeEntry(entry({
      entry_type: "exec.command",
      payload: { cmd: ["ls", 7, null, "-la"], exit_code: 0 },
    }))
    expect(row!.detail).toBe("ls -la")
  })

  it("file.written → path detail + size meta, delete uses op", () => {
    const wrote = humanizeEntry(entry({ entry_type: "file.written", payload: { path: "/tmp/x.txt", size: 412, op: "created" } }))
    expect(wrote!.title).toBe("Wrote file")
    expect(wrote!.detail).toBe("/tmp/x.txt")
    expect(wrote!.meta).toBe("412 B")
    const del = humanizeEntry(entry({ entry_type: "file.written", payload: { path: "/tmp/x.txt", op: "deleted" } }))
    expect(del!.title).toBe("Deleted file")
  })

  it("noise types are dropped (null)", () => {
    for (const t of [
      "exec.output_chunk",
      "container.metrics",
      "container.snapshot",
      "llm.cache_hit",
      "agent.status_change",
      "pipeline.step.started",
      "pipeline.step.container_ready",
    ]) {
      expect(humanizeEntry(entry({ entry_type: t }))).toBeNull()
    }
  })

  it("unknown-but-not-noise type falls back to summary text", () => {
    const row = humanizeEntry(entry({ entry_type: "memory.updated", summary: "Saved a fact about the user" }))
    expect(row).not.toBeNull()
    expect(row!.title).toBe("Saved a fact about the user")
  })

  it("unknown type with no summary is dropped", () => {
    expect(humanizeEntry(entry({ entry_type: "totally.unknown", summary: "" }))).toBeNull()
  })
})

describe("humanizeEntry — pipeline (routine) runs", () => {
  it("pipeline.run.started → active opener with step count", () => {
    const row = humanizeEntry(entry({ entry_type: "pipeline.run.started", payload: { step_count: 2, run_id: "r1" } }))
    expect(row!.title).toBe("Routine started")
    expect(row!.tone).toBe("active")
    expect(row!.meta).toContain("2 steps")
  })

  it("pipeline.run.completed → success with total cost + duration", () => {
    const row = humanizeEntry(entry({ entry_type: "pipeline.run.completed", payload: { total_cost_usd: 0.0001, total_duration_ms: 820 } }))
    expect(row!.title).toBe("Completed")
    expect(row!.tone).toBe("success")
    expect(row!.meta).toContain("$0.0001")
    expect(row!.meta).toContain("820ms")
  })

  it("pipeline.run.failed → error tone with error + failed step", () => {
    const row = humanizeEntry(entry({ entry_type: "pipeline.run.failed", severity: "error", payload: { error_message: "404 page not found", failed_at_step: "convert" } }))
    expect(row!.tone).toBe("error")
    expect(row!.detail).toBe("404 page not found")
    expect(row!.meta).toContain("convert")
  })

  it("pipeline.step.completed → step id title, output preview detail, cost/duration meta", () => {
    const row = humanizeEntry(entry({ entry_type: "pipeline.step.completed", payload: { step_id: "convert", output_preview: "[{...}]", duration_ms: 1200, cost_usd: 0.0001 } }))
    expect(row!.title).toContain("convert")
    expect(row!.detail).toBe("[{...}]")
    expect(row!.meta).toContain("1.2s")
  })

  it("pipeline.step.failed → error tone with class + message", () => {
    const row = humanizeEntry(entry({ entry_type: "pipeline.step.failed", severity: "error", payload: { step_id: "convert", error_class: "http", error_message_preview: "boom" } }))
    expect(row!.tone).toBe("error")
    expect(row!.title).toContain("convert")
    expect(row!.detail).toBe("boom")
  })

  it("pipeline.step.skipped → default tone, 'skipped' title, condition detail", () => {
    const row = humanizeEntry(entry({ entry_type: "pipeline.step.skipped", payload: { step_id: "notify", condition: "{{ inputs.dry }}" } }))
    expect(row!.tone).toBe("default")
    expect(row!.title).toContain("notify")
    expect(row!.title.toLowerCase()).toContain("skipped")
    expect(row!.detail).toBe("{{ inputs.dry }}")
  })

  it("pipeline.step.retrying → warn tone, 'retrying' title, attempt meta", () => {
    const row = humanizeEntry(entry({ entry_type: "pipeline.step.retrying", severity: "warn", payload: { step_id: "fetch", attempt: 2, max: 3, error_message_preview: "rate limit" } }))
    expect(row!.tone).toBe("warn")
    expect(row!.title.toLowerCase()).toContain("retrying")
    expect(row!.detail).toBe("rate limit")
    expect(row!.meta).toContain("2/3")
  })

  it("legacy completed+kind=skipped renders as skipped (back-compat)", () => {
    const row = humanizeEntry(entry({ entry_type: "pipeline.step.completed", payload: { step_id: "notify", kind: "skipped", condition: "false" } }))
    expect(row!.title.toLowerCase()).toContain("skipped")
    expect(row!.tone).toBe("default")
  })

  it("legacy failed+kind=retry renders as retrying, not error (back-compat)", () => {
    const row = humanizeEntry(entry({ entry_type: "pipeline.step.failed", severity: "warn", payload: { step_id: "fetch", kind: "retry", attempt: 1, max: 3, error_message_preview: "429" } }))
    expect(row!.tone).toBe("warn")
    expect(row!.title.toLowerCase()).toContain("retrying")
  })

  it("pipeline.step.started and pipeline.dry_run are dropped as noise", () => {
    expect(humanizeEntry(entry({ entry_type: "pipeline.step.started", payload: { step_id: "x" } }))).toBeNull()
    expect(humanizeEntry(entry({ entry_type: "pipeline.dry_run" }))).toBeNull()
  })
})

describe("humanizeRun", () => {
  it("filters noise, keeps order ascending by ts", () => {
    const rows = humanizeRun([
      entry({ entry_type: "run.completed", ts: "2026-06-26T10:31:09Z", payload: { cost_usd: 0.002 } }),
      entry({ entry_type: "container.metrics", ts: "2026-06-26T10:31:05Z" }),
      entry({ entry_type: "run.started", ts: "2026-06-26T10:31:02Z" }),
      entry({ entry_type: "file.written", ts: "2026-06-26T10:31:08Z", payload: { path: "/a" } }),
    ])
    expect(rows.map((r) => r.title)).toEqual(["Run started", "Wrote file", "Completed"])
  })

  it("orders by parsed time across mixed RFC3339 precision", () => {
    const rows = humanizeRun([
      entry({ entry_type: "run.completed", ts: "2026-06-26T10:31:09.500Z", payload: { cost_usd: 0.002 } }),
      entry({ entry_type: "exec.command", ts: "2026-06-26T10:31:09Z", payload: { command: "x" } }),
    ])
    // 09Z precedes 09.5Z, even though a raw string sort would flip them.
    expect(rows.map((r) => r.title)).toEqual(["Ran command", "Completed"])
  })
})

describe("summary.generated humanize case (#1403)", () => {
  it("renders the verdict as the title, success tone for goal_met", () => {
    const row = humanizeEntry(
      entry({
        entry_type: "summary.generated",
        summary: "Tests pass and the fix landed.",
        payload: {
          outcome: "goal_met",
          verdict: "Tests pass and the fix landed.",
          summary: "The agent fixed the failing test and confirmed green.",
        },
      }),
    )
    expect(row).not.toBeNull()
    expect(row!.tone).toBe("success")
    expect(row!.title).toBe("Tests pass and the fix landed.")
    expect(row!.detail).toBe("The agent fixed the failing test and confirmed green.")
  })

  it.each([
    ["goal_met", "success"],
    ["partial", "warn"],
    ["needs_human", "warn"],
    ["failed", "error"],
  ] as const)("outcome %s maps to tone %s", (outcome, tone) => {
    const row = humanizeEntry(entry({ entry_type: "summary.generated", payload: { outcome, verdict: "x" } }))
    expect(row!.tone).toBe(tone)
  })
})

describe("extractVerdict", () => {
  it("pulls the verdict out of a raw entry list", () => {
    const entries = [
      entry({ entry_type: "run.started", ts: "2026-06-26T10:31:00Z" }),
      entry({ entry_type: "exec.command", ts: "2026-06-26T10:31:05Z", payload: { command: "go test" } }),
      entry({
        entry_type: "summary.generated",
        ts: "2026-06-26T10:31:10Z",
        summary: "Tests pass.",
        payload: { outcome: "goal_met", verdict: "Tests pass.", summary: "Ran the suite, all green." },
      }),
      entry({ entry_type: "run.completed", ts: "2026-06-26T10:31:09Z" }),
    ]
    const v = extractVerdict(entries)
    expect(v).not.toBeNull()
    expect(v!.outcome).toBe("goal_met")
    expect(v!.verdict).toBe("Tests pass.")
    expect(v!.summary).toBe("Ran the suite, all green.")
  })

  it("returns null when no summary.generated entry exists", () => {
    expect(extractVerdict([entry({ entry_type: "run.completed" })])).toBeNull()
  })

  it("returns null when the outcome is missing or unrecognized (defensive against a stale/partial backend)", () => {
    expect(
      extractVerdict([entry({ entry_type: "summary.generated", payload: { verdict: "x" } })]),
    ).toBeNull()
    expect(
      extractVerdict([
        entry({ entry_type: "summary.generated", payload: { outcome: "vibes_immaculate", verdict: "x" } }),
      ]),
    ).toBeNull()
  })

  it("falls back to the entry's summary field when payload.verdict is absent", () => {
    const v = extractVerdict([
      entry({
        entry_type: "summary.generated",
        summary: "fallback verdict text",
        payload: { outcome: "failed" },
      }),
    ])
    expect(v).not.toBeNull()
    expect(v!.verdict).toBe("fallback verdict text")
  })
})

it("collapses duplicate lifecycle starts only within the same trace", () => {
  const rows = humanizeRun([
    entry({id:"a",entry_type:"assignment.running",trace_id:"run-1"}),
    entry({id:"b",entry_type:"run.started",trace_id:"run-1"}),
    entry({id:"c",entry_type:"assignment.running",trace_id:"run-2"}),
  ])
  expect(rows.map((row) => row.id).sort()).toEqual(["b","c"])
})


describe("recovered stop audit", () => {
  it("explains the missing start without inventing a normal run outcome", () => {
    const audit = entry({ entry_type: "run.recovered_stop", summary: "legacy wording", payload: { start_recorded: false } })
    const row = humanizeEntry(audit)
    expect(row?.title).toBe("Stopped during recovery. The start was not recorded.")
    expect(row?.tone).toBe("warn")
    expect(row?.meta).toBeUndefined()
    expect(extractVerdict([audit])).toBeNull()
  })
  it("never shows an audited identity as running after a delayed start", () => {
    expect(isRunInFlight(["run.recovered_stop"])).toBe(false)
    expect(isRunInFlight(["run.recovered_stop", "run.started"])).toBe(false)
    expect(isRunInFlight(["run.started", "run.recovered_stop"])).toBe(false)
  })
})

it.each([
  ["read", "Read Craft document", "default"],
  ["saved", "Saved Craft document", "success"],
  ["unchanged", "Craft document unchanged", "default"],
  ["proposed", "Proposed Craft changes", "default"],
  ["needs_confirmation", "Requested confirmation for Craft changes", "warn"],
  ["refused", "Craft tool call refused", "warn"],
  ["unknown", "Craft tool call", "default"],
])("shows a %s Craft outcome without exposing document data", (status, title, tone) => {
  const row = humanizeEntry(entry({
    entry_type: "craft.agent_tool",
    payload: { status, tool: "edit", app: "wordcraft", changes: ["private content"] },
  }))
  expect(row).toMatchObject({ title, tone, detail: "edit", meta: "wordcraft" })
  expect(JSON.stringify(row)).not.toContain("private content")
})
