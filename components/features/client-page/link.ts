/*
 * The address of a client link: /c/<id>#<token>. The token opens the App for
 * whoever has it, so it is taken out of the address before anything is drawn
 * and is then only held in memory. The page never logs or stores it. A browser
 * may still keep the address that was followed in its own history.
 */

export interface ClientLink {
  /** Which recipient this is. Not a secret; null for an address that is no link. */
  id: string | null
  token: string | null
  /** The page was loaded again before the link was opened, so its token is gone. */
  unopened: boolean
}

const ADDRESS = /^\/c\/([A-Za-z0-9_-]{1,64})\/?$/
const UNOPENED = { clientLink: "unopened" }

/** Reads the link once and removes its token from the address and this history entry. */
export function takeLink(): ClientLink {
  const id = ADDRESS.exec(window.location.pathname)?.[1] ?? null
  const token = window.location.hash.slice(1) || null
  const state: unknown = window.history.state
  const unopened = !token && typeof state === "object" && state !== null && "clientLink" in state && state.clientLink === UNOPENED.clientLink
  if (token) window.history.replaceState(id ? UNOPENED : null, "", window.location.pathname)
  return { id, token, unopened }
}

/** The link was opened: from now on this device is signed in and needs no token. */
export function linkOpened(): void {
  window.history.replaceState(null, "", window.location.pathname)
}
