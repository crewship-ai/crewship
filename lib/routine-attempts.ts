// Only the fingerprint, random request key and expiry survive a lost response.
// Never store a user's routine inputs or an action's request body here.
const prefix = "crewship:routine-attempt:"
const lifetime = 24 * 60 * 60 * 1000
interface RecordData { key: string; expires: number; accepted?: string }
const memory = new Map<string, RecordData>()
const userPrefix = (user: string) => prefix + encodeURIComponent(user) + ":"

export function guestReceiptKey(user: string, workspace: string, scope: string) {
  return userPrefix(user) + JSON.stringify([workspace, scope])
}

function read(name: string): RecordData | undefined {
  try {
    const raw = localStorage.getItem(name)
    if (!raw) return memory.get(name)
    const data = JSON.parse(raw)
    if (typeof data.key === "string" && data.expires > Date.now()) return data
    localStorage.removeItem(name)
  } catch { return memory.get(name) }
}

function save(name: string, value?: RecordData) {
  memory.delete(name)
  try {
    if (value) localStorage.setItem(name, JSON.stringify(value))
    else localStorage.removeItem(name)
  } catch { if (value) memory.set(name, value) }
}

export function forgetRoutineAttempts(user: string) {
  const match = userPrefix(user)
  for (const name of memory.keys()) if (name.startsWith(match)) memory.delete(name)
  try {
    for (let i = localStorage.length - 1; i >= 0; i--) {
      const name = localStorage.key(i)
      if (name?.startsWith(match)) localStorage.removeItem(name)
    }
  } catch { /* Storage may be disabled. */ }
}

export async function beginRoutineAttempt(user: string | undefined, url: string, source: string, body: string, past = false) {
  const input = new TextEncoder().encode(JSON.stringify([url, source, body]))
  const digest = new Uint8Array(await crypto.subtle.digest("SHA-256", input))
  const name = userPrefix(user ?? "") + Array.from(digest, n => n.toString(16).padStart(2, "0")).join("")
  const reserve = () => {
    const found = read(name)
    if (found && found.expires > Date.now()) return found
    if (past) throw new Error("Choose a time in the future.")
    const data: RecordData = { key: crypto.randomUUID(), expires: Date.now() + lifetime }
    save(name, data)
    return data
  }
  // Serialize the read and write across tabs, without holding the lock for HTTP.
  const data = navigator.locks?.request ? await navigator.locks.request(name, reserve) : reserve()
  return {
    key: data.key,
    accepted: data.accepted,
    remember(id: string) {
      if (read(name)?.key === data.key) save(name, { ...data, accepted: id })
    },
    finish() {
      if (read(name)?.key === data.key) save(name)
    },
  }
}
