/** Hide a Codex CLI progress line persisted by older chat streams. */
export function visibleAgentText(content: string): string {
  return content.replace(/^Reading additional input from stdin\.\.\.(?:\r?\n|$)/, "")
}

/** Parts that are a step of the agent between two paragraphs of its reply. */
const STEPS = new Set(["thinking", "activity", "output", "tool_call", "tool_result", "image"])

/**
 * The text of a reply as a person reads it, for Copy. Text the agent wrote before a step (a tool, thinking) and after
 * it are two paragraphs; text parts with no step between them are one text that arrived in pieces and stay joined.
 * A subagent's own steps and status lines end no paragraph of the reply.
 */
export function joinReplyText(parts: readonly { type: string; content: string; parent_tool_call_id?: string }[]): string {
  let text = "", stepped = false
  for (const part of parts) {
    if (part.type !== "text") {
      if (STEPS.has(part.type) && !part.parent_tool_call_id) stepped = true
      continue
    }
    const content = visibleAgentText(part.content)
    if (!content) continue
    if (stepped && text.trim()) {
      const next = content.trimStart()
      if (!next) continue
      text = `${text.trimEnd()}\n\n${next}`
    } else text += content
    stepped = false
  }
  return text.trim()
}
