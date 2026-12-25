import { randomUUIDv4 } from "@/lib/random-id"

type Attempt = { key: string; accepted?: string }
const memory = new Map<string, Attempt>()
const prefix = (user: string) => "crewship:routine-attempt:" + encodeURIComponent(user) + ":"

export function guestReceiptKey(user: string, workspace: string, scope: string) {
  return prefix(user) + JSON.stringify([workspace, scope])
}

export function forgetRoutineAttempts(user: string) {
  const match = prefix(user)
  for (const name of memory.keys()) if (name.startsWith(match)) memory.delete(name)
  try {
    for (let i = sessionStorage.length - 1; i >= 0; i--) {
      const name = sessionStorage.key(i)
      if (name?.startsWith(match)) sessionStorage.removeItem(name)
    }
  } catch { /* Storage may be disabled. */ }
}

export async function beginRoutineAttempt(user: string | undefined, url: string, source: string, body: string, past = false) {
  if (!user) throw new Error("Wait for your account to load before starting a routine.")
  const input = JSON.stringify([url, source, body])
  // Plain HTTP on a LAN has no SubtleCrypto. Never persist the raw request.
  const hash = crypto.subtle?.digest && await crypto.subtle.digest("SHA-256", new TextEncoder().encode(input))
  const name = prefix(user) + (hash ? Array.from(new Uint8Array(hash), n => n.toString(16).padStart(2, "0")).join("") : input)
  let data = memory.get(name)
  if (hash && !data) {
    try {
      const saved = JSON.parse(sessionStorage.getItem(name) ?? "null")
      if (typeof saved?.key === "string") data = saved
    } catch { /* Retry in memory. */ }
  }
  if (!data && past) throw new Error("Choose a time in the future.")
  const attempt = data ?? { key: randomUUIDv4() }
  function save() {
    memory.set(name, attempt)
    if (hash) try { sessionStorage.setItem(name, JSON.stringify(attempt)) } catch { /* Retry in memory. */ }
  }
  save()
  return {
    ...attempt,
    remember(id: string) {
      if (memory.get(name) === attempt) { attempt.accepted = id; save() }
    },
    finish() {
      if (memory.get(name) !== attempt) return
      memory.delete(name)
      if (hash) try { sessionStorage.removeItem(name) } catch { /* Storage may be disabled. */ }
    },
  }
}
