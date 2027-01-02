import { getServerBase, serverFetch } from "@/lib/server-base"

// Every tab of a browser shares its cookies, so two sign-ins sent at the same time
// could both set them and the later answer would decide who the browser is. The
// browser therefore keeps one random secret (the slot) and a number per server
// address, and names both with every sign-in. The server lets the number move once
// (internal/api/browser_sign_in.go), so one of the two opens no session.
//
// The record is written before the request leaves: a closed tab or a lost answer then
// leaves a number the server corrects, never a sign-in nobody can name.
const DATABASE = "crewship-sign-in", STORE = "slots", OPEN_TIMEOUT_MS = 2_000, WITHDRAW_TIMEOUT_MS = 15_000

/** What one sign-in started from. `revision` changes with every change of the record:
 * a number can come back when the server's database is put back, a revision cannot. */
interface SignInRecord { address: string; slot: string; n: number; revision: string }
/** `attempt` is a secret of this one sign-in. Withdrawing names it, because a number can come back. */
export interface SignInAttempt extends SignInRecord { attempt: string }

// The server counts to 2 ** 52. A slot that got this far is replaced by a new one.
const MAX_N = 2 ** 51

export const SITE_DATA_BLOCKED = "This browser does not let Crewship keep data for this site. Allow it and try again."

/** The browser keeps no data for this site, or did not answer in time. */
export class SignInStorageError extends Error {
  constructor(readonly refused: boolean) {
    super(refused
      ? SITE_DATA_BLOCKED
      : "This browser's storage did not answer. Try again.")
  }
}

// Opening answers InvalidStateError where a browser keeps nothing at all; later it only means a lost connection.
const REFUSED = ["SecurityError", "NotAllowedError"]
const storageError = (error: unknown, opening = false) => {
  const name = (error as { name?: string } | null)?.name ?? ""
  return new SignInStorageError(REFUSED.includes(name) || (opening && (name === "InvalidStateError" || siteDataBlocked())))
}

/** Whether the browser is set to keep no data for this site. Chromium answers a blocked database with
 * UnknownError, as it does a broken one; local storage tells them apart. */
export function siteDataBlocked(): boolean {
  try { void window.localStorage.length; return false } catch { return true }
}

function random(bytes: number): string {
  let raw = ""
  for (const byte of crypto.getRandomValues(new Uint8Array(bytes))) raw += String.fromCharCode(byte)
  return btoa(raw).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "")
}

const readable = (value: unknown): value is SignInRecord => {
  const record = value as Partial<SignInRecord> | undefined
  return typeof record?.slot === "string" && /^[\w-]{43}$/.test(record.slot)
    && Number.isSafeInteger(record.n) && record.n! >= 0 && record.n! < MAX_N && typeof record.revision === "string"
}

/** Runs `action` in one transaction and resolves with what it returned, once that is stored. */
function change<T>(address: string, action: (record: SignInRecord | null, put: (next: SignInRecord) => void) => T): Promise<T> {
  return new Promise<T>((resolve, reject) => {
    let settled = false, database: IDBDatabase | undefined, result: T
    const finish = (error?: SignInStorageError) => {
      if (settled) return
      settled = true; clearTimeout(timer); database?.close()
      if (error) reject(error); else resolve(result)
    }
    const timer = setTimeout(() => finish(new SignInStorageError(false)), OPEN_TIMEOUT_MS)
    try {
      if (typeof indexedDB === "undefined" || !indexedDB) return finish(new SignInStorageError(true))
      const request = indexedDB.open(DATABASE, 1)
      request.onupgradeneeded = () => request.result.createObjectStore(STORE, { keyPath: "address" })
      request.onerror = () => finish(storageError(request.error, true))
      request.onblocked = () => finish(new SignInStorageError(false))
      request.onsuccess = () => {
        database = request.result
        if (settled) { database.close(); return }
        try {
          const tx = database.transaction(STORE, "readwrite", { durability: "strict" })
          tx.oncomplete = () => finish()
          tx.onabort = tx.onerror = () => finish(storageError(tx.error))
          const store = tx.objectStore(STORE), stored = store.get(address)
          stored.onsuccess = () => { result = action(readable(stored.result) ? stored.result : null, next => { store.put(next) }) }
        } catch (error) { finish(storageError(error)) }
      }
    } catch (error) { finish(storageError(error, true)) }
  })
}

/** Reads the browser's slot for this server, or makes one. Rejects with SignInStorageError. */
export async function beginSignIn(): Promise<SignInAttempt> {
  const address = getServerBase()
  const record = await change<SignInRecord>(address, (stored, put) => {
    if (stored) return stored
    const made = { address, slot: random(32), n: 0, revision: random(16) }
    put(made)
    return made
  })
  return { ...record, attempt: random(32) }
}

/** What a sign-in request names. */
export const signInField = ({ slot, n, attempt }: SignInAttempt) => ({ slot, n, attempt })

/** Takes over the number the server answered, unless the record changed since the attempt
 * started: a late answer moves nothing. False when the slot itself is gone or another one. */
export function settleSignIn(attempt: SignInAttempt, n: number): Promise<boolean> {
  return change(attempt.address, (record, put) => {
    if (record?.slot !== attempt.slot) return false
    if (record.n === attempt.n && record.revision === attempt.revision) put({ ...record, n, revision: random(16) })
    return true
  })
}

/** Records a sign-in the server accepted. When the browser did not keep it, asks the server
 * to end exactly that sign-in. "unconfirmed": the server did not say it did, so the browser may
 * hold cookies of a live session nobody was told about. */
export async function keepSignIn(attempt: SignInAttempt): Promise<"kept" | "withdrawn" | "unconfirmed"> {
  if (await settleSignIn(attempt, attempt.n + 1).catch(() => false)) return "kept"
  return await withdrawSignIn(attempt) ? "withdrawn" : "unconfirmed"
}

/** Ends the session this attempt opened and no other, whoever is signed in by now. Resolves true
 * once the server confirmed it, also when that session had ended already. Can be repeated. */
export async function withdrawSignIn(attempt: SignInAttempt): Promise<boolean> {
  try {
    const res = await serverFetch("/api/auth/signin/withdraw", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ slot: attempt.slot, n: attempt.n + 1, attempt: attempt.attempt }),
      redirect: "error",
      signal: AbortSignal.timeout(WITHDRAW_TIMEOUT_MS),
    })
    // Only the server's own answer counts. A proxy in between can answer 200 with a page of its own.
    return res.status === 200 && (await res.json() as { ok?: unknown } | null)?.ok === true
  } catch { return false }
}

export const SIGN_IN_CHANGED = "The sign-in in this browser has changed. Check who is signed in, or sign in again."
export const SIGN_IN_NOT_KEPT = "This browser did not keep your sign-in. Sign in again."
