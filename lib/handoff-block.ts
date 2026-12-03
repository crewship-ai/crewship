/**
 * The HANDOFF block is the host's assignment result contract
 * (internal/orchestrator/assignment_contract.go). The server strips it from
 * channel replies (orchestrator.StripHandoff); this mirror keeps rows saved
 * before that fix from showing raw protocol to people.
 */
const START = "---HANDOFF---"
const END = "---END HANDOFF---"

export function stripHandoffBlock(text: string): string {
  if (!text.includes(START)) return text
  let out = ""
  let rest = text
  for (;;) {
    const start = rest.indexOf(START)
    if (start < 0) {
      out += rest
      break
    }
    out += rest.slice(0, start)
    const after = rest.slice(start + START.length)
    const end = after.indexOf(END)
    // An unterminated block runs to the end of the text; none of it is prose.
    if (end < 0) break
    rest = after.slice(end + END.length)
  }
  out = out.trim()
  for (const rule of ["---", "***", "___"]) {
    if (out === rule || out.endsWith(`\n${rule}`)) out = out.slice(0, -rule.length).trim()
  }
  return out
}
