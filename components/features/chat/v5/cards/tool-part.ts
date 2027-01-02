import type { TurnPart } from "@/hooks/use-chat"

/**
 * Reading a tool call out of a turn part, the same way for both shapes the
 * stream produces: a legacy `tool_call` part with `metadata.input` and a
 * separate `tool_result` part, or a typed `activity` part that carries its own
 * parameters (string values, JSON-encoded where the tool took an object) and
 * outcome.
 */

export type ToolOutcome = { content: string; isError: boolean } | null

const record = (value: unknown): value is Record<string, unknown> =>
  Boolean(value) && typeof value === "object" && !Array.isArray(value)

function parseJSON(value: string): unknown {
  try { return JSON.parse(value) } catch { return undefined }
}

export function toolNameOf(part: TurnPart): string {
  const fromMeta = typeof part.metadata?.tool_name === "string" ? part.metadata.tool_name : ""
  return part.activity?.name || fromMeta || (part.type === "tool_call" ? part.content : "")
}

/** The base name of an MCP tool: `mcp__server__name`, `server.name` and
 *  `server_name` style prefixes all reduce to `name`. */
export function baseToolName(name: string): string {
  const mcp = /^mcp__.+?__(.+)$/.exec(name)
  if (mcp) return mcp[1]
  const dotted = name.lastIndexOf(".")
  return dotted >= 0 ? name.slice(dotted + 1) : name
}

/** True when `name` is the tool `base`, bare or behind any MCP server prefix. */
export function isTool(name: string, base: string): boolean {
  return name === base || baseToolName(name) === base || name.endsWith(`_${base}`) && /crewship/.test(name)
}

export function toolInputOf(part: TurnPart): Record<string, unknown> {
  const raw: unknown = part.activity?.parameters ?? part.metadata?.input
  const value = typeof raw === "string" ? parseJSON(raw) : raw
  if (!record(value)) return {}
  // Typed activity parameters are strings; decode the ones that hold JSON.
  const out: Record<string, unknown> = {}
  for (const [key, item] of Object.entries(value)) {
    if (typeof item === "string" && /^\s*[[{]/.test(item)) {
      const decoded = parseJSON(item)
      out[key] = decoded === undefined ? item : decoded
    } else out[key] = item
  }
  return out
}

export function toolOutcomeOf(call: TurnPart, result?: TurnPart): ToolOutcome {
  if (result) return { content: result.content ?? "", isError: result.metadata?.is_error === true }
  const activity = call.activity
  if (activity && (activity.state === "succeeded" || activity.state === "failed") && activity.output !== undefined) {
    return { content: activity.output, isError: activity.state === "failed" }
  }
  return null
}

/** The JSON object a tool returned, unwrapping MCP `[{type:"text",text}]` and
 *  `{content:[…]}` envelopes. Undefined for anything that is not an object. */
export function toolResultJSON(outcome: ToolOutcome): Record<string, unknown> | undefined {
  if (!outcome) return undefined
  let current: unknown = parseJSON(outcome.content) ?? outcome.content
  for (let depth = 0; depth < 4; depth++) {
    if (Array.isArray(current) && record(current[0]) && typeof current[0].text === "string") { current = parseJSON(current[0].text); continue }
    if (record(current) && Array.isArray(current.content)) { current = current.content; continue }
    if (typeof current === "string") { current = parseJSON(current); continue }
    break
  }
  return record(current) ? current : undefined
}

/** For decisions, require one JSON object or a single MCP text block.
 * Picking the first of several blocks could discard a conflicting result. */
export function singleToolErrorJSON(outcome: ToolOutcome): Record<string, unknown> | undefined {
  if (!outcome) return undefined
  let body = parseJSON(outcome.content)
  if (record(body)) {
    if (body.isError === false || body.is_error === false) return undefined
    if (Array.isArray(body.content)) body = body.content
  }
  if (Array.isArray(body)) {
    const [block] = body
    if (body.length !== 1 || !record(block) || block.type !== "text" || typeof block.text !== "string") return undefined
    body = parseJSON(block.text)
  }
  return record(body) ? body : undefined
}
