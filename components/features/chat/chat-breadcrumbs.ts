/**
 * The Chat sub-bar's one line: "9 agents · 10 sessions".
 *
 * Sessions are the agent chats the list holds (every kind: direct, routine,
 * delegated). The line used to add "N conversations", the channels and direct
 * messages with people loaded so far. That number is a page of a paged list,
 * not a total, and next to "sessions" it read as a second count of the same
 * thing, so the line leaves it out; Channels and People carry their own counts.
 */
export function chatSubbarDescription(agents: number, sessions: number): string {
  const count = (n: number, one: string, many: string) => `${n} ${n === 1 ? one : many}`
  return `${count(agents, "agent", "agents")} · ${count(sessions, "session", "sessions")}`
}
