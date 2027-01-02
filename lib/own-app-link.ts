import { isKnownAppPath } from "@/lib/app-routes"

/** Pages that sign a person in or out, or act on a token or an invitation: never opened without asking. */
const ASK_FIRST = new Set(["login", "signup", "join", "bootstrap", "onboarding", "forgot-password", "reset-password", "p", "shared-chat"])
/** A query can act by itself (start a message, open an editor), so only what addresses an artifact passes. */
const ARTIFACT_QUERY = new Set(["workspace_id", "item", "version"])
const PLAIN_PATH = /^\/(?:[A-Za-z0-9_@-]+(?:\/[A-Za-z0-9_@-]+)*\/?)?$/

/**
 * The path of a link written by an agent when it surely stays on a page of this
 * app, or null, which means: ask as for any external link. The text of the link
 * plays no part. An allow list on the raw address: a second slash, a backslash,
 * a dot segment, an escape, a scheme, another host or port, an API path and an
 * unknown page are all null.
 */
export function ownAppPath(href: string | undefined, origin: string): string | null {
  if (!href) return null
  const local = href.startsWith(`${origin}/`) ? href.slice(origin.length) : href
  const [, path, query] = /^([^?#]*)(?:\?([^#]*))?$/.exec(local) ?? []
  if (path === undefined || !PLAIN_PATH.test(path) || !isKnownAppPath(path)) return null
  const first = path.split("/")[1]
  if (ASK_FIRST.has(first)) return null
  if (query && (first !== "artifacts" || /[^\w=&.@%-]/.test(query) || [...new URLSearchParams(query).keys()].some(key => !ARTIFACT_QUERY.has(key)))) return null
  return local
}
