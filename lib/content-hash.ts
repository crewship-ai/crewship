import { sha256Hex } from "./slides/sha256"

/**
 * SHA-256 of the bytes, as hex. The browser computes it off the main thread; over plain http it has
 * no `crypto.subtle`, so there it is computed here. It compares content; it protects nothing.
 */
export async function contentHash(bytes: Uint8Array): Promise<string> {
  if (typeof globalThis.crypto?.subtle === "undefined") return sha256Hex(bytes)
  const digest = await crypto.subtle.digest("SHA-256", bytes as BufferSource)
  return Array.from(new Uint8Array(digest), byte => byte.toString(16).padStart(2, "0")).join("")
}
