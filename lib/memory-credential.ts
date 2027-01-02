/**
 * What memory never keeps: a credential stated in words ("my password is
 * hunter2", "API key: sk-…", "pin=1234") or a key in a known format. The
 * phrase rule is the server's `memory.StatesCredential`
 * (internal/memory/credential_phrase.go); the formats are a subset of the
 * server scrubber's. Keep the phrase rule in step with the server.
 */

const CREDENTIAL_PHRASE = /\b(pass(?:word|code|phrase)|passwd|pin(?:\s+code)?|secret|api[\s_-]?key|access[\s_-]?key|(?:access|auth|bearer|api)?[\s_-]?token)\s*(?:is\b|was\b|:|=)\s*["'“]?([^\s"'”,;.]+)/gi
const CREDENTIAL_VALUE_WORDS = new Set(["a", "an", "the", "not", "valid", "invalid", "expired", "required", "missing", "set", "stored", "saved", "kept", "in", "on", "rotated", "changed", "empty", "needed", "wrong", "correct", "to", "that"])

/** Key formats the scrubber knows, kept short: a match is refused by the server either way. */
const KEY_FORMAT = /\b(?:sk|pk|rk)[-_](?:live|test|proj|ant)?[-_]?[A-Za-z0-9]{8,}|\bgh[pousr]_[A-Za-z0-9]{20,}|\bxox[abprs]-[A-Za-z0-9-]{8,}|\bAKIA[0-9A-Z]{16}\b|-----BEGIN [A-Z ]*PRIVATE KEY-----|\beyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{6,}/g

export function statesCredential(text: string): boolean {
  for (const match of text.matchAll(CREDENTIAL_PHRASE)) {
    if (!CREDENTIAL_VALUE_WORDS.has(match[2].toLowerCase())) return true
  }
  return false
}

/**
 * A line as the secret guards read it, the server's `memory.GuardForm`:
 * without invisible format characters (zero-width, soft hyphen, bidi
 * controls) and with full-width and other compatibility forms folded.
 */
export function guardForm(text: string): string {
  return text.replace(/\p{Cf}/gu, "").normalize("NFKC")
}

function hasSecret(text: string): boolean {
  KEY_FORMAT.lastIndex = 0
  return statesCredential(text) || KEY_FORMAT.test(text)
}

/** A line memory refuses: a stated credential or a key format, in the line or in its guard form. */
export function looksLikeSecret(text: string): boolean {
  return hasSecret(text) || hasSecret(guardForm(text))
}

const MASK = "••••••••"

/**
 * The line with each credential value and key replaced by dots, for showing a
 * refused line. It masks the guard form, so a value hidden with invisible or
 * full-width characters is masked too.
 */
export function maskSecret(text: string): string {
  return guardForm(text)
    .replace(CREDENTIAL_PHRASE, (whole, _word: string, value: string) => CREDENTIAL_VALUE_WORDS.has(value.toLowerCase()) ? whole : whole.slice(0, whole.lastIndexOf(value)) + MASK)
    .replace(KEY_FORMAT, MASK)
}
