import { act, renderHook } from "@testing-library/react"
import { expect, it, vi } from "vitest"
import type { TurnPart } from "@/hooks/use-chat"
import { subscribeAgentVersions } from "@/lib/mooring/native-agent-version"
import { CRAFT_AGENT_BETWEEN_MS, CRAFT_AGENT_LINGER_MS, useCraftAgentActivity, useCraftAgentLabel } from "@/lib/craft-agent-activity"
import { craftAgentVersionsOfTools, useCraftAgentVersions, useRunningCraftCall } from "../use-craft-agent-versions"

const editor = { type: "craft.agent_version", app: "wordcraft", page_id: "pg1", version: "3", base_version: "2", mode: "lease_handoff", tool: "rewrite_paragraph", changes: [], agent_id: "riley", run_id: "run" }
const call = (name: string) => ({ kind: "tool", content: name, activity: { name } }) as unknown as TurnPart
const result = (body: unknown) => ({ kind: "tool_result", content: JSON.stringify({ content: [{ type: "text", text: JSON.stringify(body) }] }) }) as unknown as TurnPart

it("a saved craft_call result reaches the open editor once, with the tool's event", () => {
  const seen = vi.fn()
  const off = subscribeAgentVersions("pg1", seen)
  const tools = [{ call: call("mcp__crewship__craft_call"), result: result({ status: "saved", editor }) }, { call: call("Bash"), result: result({ status: "saved", editor }) }]
  const { rerender } = renderHook(({ t }) => useCraftAgentVersions(t), { initialProps: { t: tools } })
  rerender({ t: [...tools] })
  off()
  expect(seen).toHaveBeenCalledTimes(1)
  expect(seen.mock.calls[0][0]).toMatchObject({ pageId: "pg1", version: "3", craft: { app: "wordcraft", mode: "lease_handoff" } })
})

it("refused, read or malformed results publish nothing", () => {
  expect(craftAgentVersionsOfTools([
    { call: call("craft_call"), result: result({ status: "refused", refusal: { reason: "holder_human" } }) },
    { call: call("craft_call"), result: result({ status: "read" }) },
    { call: call("craft_call"), result: result({ status: "saved", editor: { ...editor, version: "x" } }) },
    { call: call("craft_call") },
  ])).toEqual([])
})

it("one label stays from the first step to the end of the turn; only its words change", () => {
  vi.useFakeTimers()
  try {
    const step = (id: string, doc = "pg1", tool = "insert_paragraph", name = "mcp__crewship__craft_call") => ({ id, type: "tool_call", content: name, metadata: { tool_name: name, input: { doc, tool, params: {} } } }) as unknown as TurnPart
    const text = { id: "t1", type: "text", content: "Next, the table." } as unknown as TurnPart
    const saved = result({ status: "saved" })
    type Props = { tools: { call: TurnPart; result?: TurnPart }[]; live: boolean; opening?: string }
    const { result: shown, rerender } = renderHook(({ tools, live, opening }: Props) => {
      useRunningCraftCall(tools, live, "Alex")
      return useCraftAgentLabel("pg1", "wordcraft", opening)
    }, { initialProps: { tools: [{ call: step("c1") }], live: true } as Props })
    const first = { call: step("c1"), result: saved }
    expect(shown.current).toBe("Alex is adding a paragraph…")
    rerender({ tools: [first], live: true, opening: "Alex added a paragraph. Opening the new version…" })
    expect(shown.current).toBe("Alex added a paragraph. Opening the new version…")
    rerender({ tools: [first], live: true })
    expect(shown.current).toBe("Alex added a paragraph and is still working…")
    rerender({ tools: [first, { call: text }], live: true })
    act(() => { vi.advanceTimersByTime(10_000) })
    expect(shown.current).toBe("Alex added a paragraph and is still working…")
    rerender({ tools: [first, { call: text }, { call: step("c2", "pg1", "insert_table") }], live: true })
    expect(shown.current).toBe("Alex is adding a table…")
    // The turn ends: nothing is claimed any more.
    rerender({ tools: [first, { call: step("c2", "pg1", "insert_table"), result: saved }], live: false })
    expect(shown.current).toBeUndefined()
    // A step elsewhere ends it too, and so does a long silence.
    rerender({ tools: [first], live: true })
    expect(shown.current).toBe("Alex added a paragraph and is still working…")
    rerender({ tools: [first, { call: step("b1", "", "", "Bash") }], live: true })
    expect(shown.current).toBeUndefined()
    rerender({ tools: [first], live: true })
    act(() => { vi.advanceTimersByTime(CRAFT_AGENT_BETWEEN_MS) })
    expect(shown.current).toBeUndefined()
    rerender({ tools: [{ call: step("failed"), result: { ...saved, metadata: { is_error: true } } as TurnPart }], live: true })
    expect(shown.current).toBeUndefined()
    // Without the chat only versions are known: the last one is said until the next.
    rerender({ tools: [], live: false, opening: "The agent added a table. Opening the new version…" })
    rerender({ tools: [], live: false })
    expect(shown.current).toBe("The agent added a table.")
    act(() => { vi.advanceTimersByTime(CRAFT_AGENT_LINGER_MS) })
    expect(shown.current).toBeUndefined()
  } finally { vi.useRealTimers() }
})

it("a craft_call is said while it runs, in the document it names, and only from its tool", () => {
  const step = (input: Record<string, unknown>, id = "c1") => ({ id, type: "tool_call", content: "mcp__crewship__craft_call", metadata: { tool_name: "mcp__crewship__craft_call", input } }) as unknown as TurnPart
  const comment = { doc: "pg1", tool: "comment_add", params: { page: 3, text: "secret" } }
  type Props = { tools: { call: TurnPart; result?: TurnPart }[]; live: boolean }
  const { result: shown, rerender } = renderHook(({ tools, live }: Props) => {
    useRunningCraftCall(tools, live, "Alex")
    return [useCraftAgentActivity("pg1", "pdfcraft"), useCraftAgentActivity("pg2", "pdfcraft")]
  }, { initialProps: { tools: [{ call: step(comment) }], live: true } as Props })
  expect(shown.current).toEqual(["Alex is adding a comment on page 3…", undefined])
  rerender({ tools: [{ call: step(comment), result: result({ status: "refused" }) }], live: true })
  expect(shown.current[0]).toBeUndefined()
  for (const input of [{ ...comment, doc: undefined }, { ...comment, copy_as: "Copy" }, { ...comment, tool: "toString" }, { ...comment, tool: "text_find" }]) {
    rerender({ tools: [{ call: step(input, "c2") }], live: true })
    expect(shown.current[0]).toBeUndefined()
  }
  rerender({ tools: [{ call: step(comment, "c3") }], live: true })
  expect(shown.current[0]).toBeDefined()
  rerender({ tools: [{ call: step(comment, "c3") }], live: false })
  expect(shown.current[0]).toBeUndefined()
})

it("tracks simultaneous calls per workspace and document and clears each finished step", () => {
  const step = (id: string, doc: string) => ({ id, type: "tool_call", content: "craft_call", metadata: { input: { doc, tool: "rewrite_paragraph", params: { paragraph: 0 } } } }) as unknown as TurnPart
  const a = { call: step("a", "first") }, b = { call: step("b", "second") }
  const running = "Alex is rewriting block 1…"
  const { result: shown, rerender } = renderHook(({ tools, live }) => {
    useRunningCraftCall(tools, live, "Alex", "work")
    return [useCraftAgentActivity("first", "wordcraft", "work"), useCraftAgentActivity("second", "wordcraft", "work"), useCraftAgentActivity("first", "wordcraft", "other")]
  }, { initialProps: { tools: [a, b], live: true } })
  expect(shown.current).toEqual([running, running, undefined])
  rerender({ tools: [b], live: true })
  expect(shown.current).toEqual([undefined, running, undefined])
  rerender({ tools: [b], live: false })
  expect(shown.current).toEqual([undefined, undefined, undefined])
})

it("finishing Y does not promote an older call on X over another agent", () => {
  const step = (id: string, doc: string) => ({ call: { id, type: "tool_call", content: "craft_call", metadata: { input: { doc, tool: "rewrite_paragraph", params: { paragraph: 0 } } } } as unknown as TurnPart })
  const x = step("x", "X"), y = step("y", "Y"), other = step("x", "X")
  const first = renderHook(({ tools }) => useRunningCraftCall(tools, true, "Alex", "w"), { initialProps: { tools: [x, y] } })
  const second = renderHook(() => useRunningCraftCall([other], true, "Bea", "w"))
  const { result: label } = renderHook(() => useCraftAgentActivity("X", "wordcraft", "w"))
  expect(label.current).toMatch(/^Bea /)
  first.rerender({ tools: [x] })
  expect(label.current).toMatch(/^Bea /)
  second.unmount()
  expect(label.current).toMatch(/^Alex /)
  first.unmount()
  expect(label.current).toBeUndefined()
})

it("the cells of a call are said while it runs and until the agent's next step, never its values", () => {
  const step = { id: "c1", type: "tool_call", content: "craft_call", metadata: { input: { doc: "pg1", tool: "write_range", params: { range: "'Q1 plan'!B2:C3", values: [["secret"]], text: "secret" } } } } as unknown as TurnPart
  type Props = { tools: { call: TurnPart; result?: TurnPart }[] }
  const { result: shown, rerender } = renderHook(({ tools }: Props) => {
    useRunningCraftCall(tools, true, "Alex")
    return useCraftAgentLabel("pg1", "gridcraft", undefined)
  }, { initialProps: { tools: [{ call: step }] } as Props })
  expect(shown.current).toBe("Alex is writing cells Q1 plan!B2:C3…")
  // The server saved other cells than the call asked for: what it says counts, and without it no place is claimed.
  const sheet = (change: object) => ({ ...editor, app: "gridcraft", tool: "write_range", changes: [{ kind: "cells", ...change }] })
  rerender({ tools: [{ call: step, result: result({ status: "saved", editor: sheet({ target: "'Q1 plan'!B2:C9", count: 16 }) }) }] })
  expect(shown.current).toBe("Alex wrote cells in Q1 plan!B2:C9 and is still working…")
  rerender({ tools: [{ call: step, result: result({ status: "saved" }) }] })
  expect(shown.current).toBe("Alex wrote cells and is still working…")
  // A version of another document says nothing about this one.
  rerender({ tools: [{ call: step, result: result({ status: "saved", editor: { ...sheet({ target: "A1" }), page_id: "pg2" } }) }] })
  expect(shown.current).toBeUndefined()
})

const body = { status: "saved", editor }
const text = JSON.stringify(body)
it.each([
  ["the runtime marks the step", { ...result(body), metadata: { is_error: true } }, undefined],
  ["the envelope is marked", { ...result(body), content: JSON.stringify({ isError: true, content: [{ type: "text", text }] }) }, undefined],
  ["the envelope is marked the other way", { ...result(body), content: JSON.stringify({ is_error: true, content: [{ type: "text", text }] }) }, undefined],
  ["the result itself is marked", { ...result(body), content: JSON.stringify({ ...body, isError: true }) }, undefined],
  ["the step failed though it has an output", undefined, { name: "craft_call", state: "failed", output: text }],
  ["the step still runs though it has an output", undefined, { name: "craft_call", state: "running", output: text }],
])("a step is not said to be done, and publishes nothing, when %s", (_, failed, activity) => {
  const step = { id: "e1", type: "tool_call", content: "craft_call", metadata: { input: { doc: "pg1", tool: "rewrite_paragraph", params: { paragraph: 0 } } }, ...(activity && { activity }) } as unknown as TurnPart
  const tools = [{ call: step, ...(failed && { result: failed as unknown as TurnPart }) }]
  expect(craftAgentVersionsOfTools(tools)).toEqual([])
  const { result: shown } = renderHook(() => { useRunningCraftCall(tools, true, "Alex"); return useCraftAgentLabel("pg1", "wordcraft", undefined) })
  expect(shown.current ?? "").not.toMatch(/rewrote|still working/)
})

it("takes the same result as saved in each shape without an error", () => {
  const step = { id: "s1", type: "tool_call", content: "craft_call" } as unknown as TurnPart
  for (const content of [text, JSON.stringify({ isError: false, content: [{ type: "text", text }] }), JSON.stringify([{ type: "text", text }])]) {
    expect(craftAgentVersionsOfTools([{ call: step, result: { ...result(body), content } as TurnPart }])).toMatchObject([{ version: "3" }])
  }
})
