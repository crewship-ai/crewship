type Listener = (agentId: string, runId: string) => void
const listeners = new Set<Listener>()

export function onChatRunCompleted(listener: Listener) {
  listeners.add(listener)
  return () => { listeners.delete(listener) }
}

export function chatRunCompleted(agentId: string, runId: string) {
  for (const listener of listeners) listener(agentId, runId)
}
