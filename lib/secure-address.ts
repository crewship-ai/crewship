/**
 * A server opened over plain http, except on localhost. The browser then leaves out encryption
 * (`crypto.subtle`) and more, and nothing can stand in for it: drafts would lie unprotected in the
 * browser. What needs it says so, and says what helps.
 */
export function secureAddressMissing(): boolean {
  return typeof window !== "undefined" && typeof globalThis.crypto?.subtle === "undefined"
}

export const SECURE_ADDRESS_HELP = "Ask your administrator to turn on https for this server."

/** One sentence for something that opens only over https: "Word documents". */
export function needsSecureAddress(what: string): string {
  return `${what} ${what.endsWith("s") ? "need" : "needs"} a secure address (https). ${SECURE_ADDRESS_HELP}`
}
