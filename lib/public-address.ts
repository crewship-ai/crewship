import { getServerOrigin } from "@/lib/server-base"

let configured = ""

/** The server's own public address (CREWSHIP_PUBLIC_URL), kept while that session is the accepted one. Empty when none is set. */
export function setPublicOrigin(url: string | null | undefined): void {
  configured = url ?? ""
}

/**
 * The whole address of something on this server, for a link that somebody else opens.
 * The public address comes first: whoever copies the link can be signed in over an internal one.
 * An address that is already whole stays as it is, on purpose: the server that wrote it
 * already chose its public address, and this must not send the link elsewhere.
 */
export function fullLink(path: string): string {
  const origin = configured || getServerOrigin() || (typeof window === "undefined" ? "" : window.location.origin)
  return origin ? new URL(path, origin).href : path
}
