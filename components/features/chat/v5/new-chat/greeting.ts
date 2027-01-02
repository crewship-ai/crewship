/** "Good evening, Pavel" by the person's local hour (PRD N1). */
export function greetingFor(hour: number, fullName?: string | null): string {
  const part = hour < 5 ? "Working late" : hour < 12 ? "Good morning" : hour < 18 ? "Good afternoon" : "Good evening"
  const first = firstName(fullName)
  return first ? `${part}, ${first}` : part
}

/** The first word of a display name; an e-mail address gives nothing personal. */
export function firstName(fullName?: string | null): string {
  const name = (fullName ?? "").trim()
  if (!name || name.includes("@")) return ""
  return name.split(/\s+/)[0] ?? ""
}

/** "How can Atlas help?" — or a neutral line when no agent is chosen. */
export function helpLine(agentName?: string | null): string {
  const name = (agentName ?? "").trim()
  return name ? `How can ${name} help?` : "Who do you want to talk to?"
}
