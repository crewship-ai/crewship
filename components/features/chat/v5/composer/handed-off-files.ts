/**
 * Files picked on the New chat page that the one-step start could not carry
 * (a restricted member's 403, PRD N5a). The page hands them here, the host
 * opens today's draft session for the agent, and that chat's composer tools
 * take them once and put them through the chat's one upload path, so the
 * person sees them as chips in the box next to the kept text.
 *
 * In memory only: a reload loses them, as it loses any unsent pick.
 */
const pending = new Map<string, File[]>()

export function handOffFiles(agentId: string, files: File[]): void {
  if (files.length === 0) pending.delete(agentId)
  else pending.set(agentId, [...files])
}

/** Returns and forgets the files handed off for this agent (empty when none). */
export function takeHandedOffFiles(agentId: string): File[] {
  const files = pending.get(agentId) ?? []
  pending.delete(agentId)
  return files
}
