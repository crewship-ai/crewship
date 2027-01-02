const STORAGE_KEY = "crewship.serverBase"

/** getServerBase returns the configured server base URL without a trailing
 *  slash, or "" for the same-origin default. Invalid values (non-http(s),
 *  unparseable) are ignored fail-safe — a corrupt localStorage entry must
 *  not brick the app into fetching a garbage origin. */
export function getServerBase(): string {
  if (typeof window === "undefined") return ""
  const injected = window.__CREWSHIP_SERVER_BASE__
  const stored = ((): string | null => {
    try {
      return window.localStorage.getItem(STORAGE_KEY)
    } catch {
      return null
    }
  })()
  const raw = (injected ?? stored ?? "").trim()
  if (raw === "") return ""
  try {
    const u = new URL(raw)
    if (u.protocol !== "http:" && u.protocol !== "https:") return ""
    // origin only — a base with a path would silently break the /api/*
    // concatenation contract.
    return u.origin
  } catch {
    return ""
  }
}

/** getServerOrigin returns the origin of the configured base, or null when
 *  running same-origin. Used by the browser request guard. */
export function getServerOrigin(): string | null {
  const base = getServerBase()
  return base === "" ? null : base
}

/** Validate the actual browser destination before handing it to fetch. The
 * desktop shell may select one additional Crewship server. During SSR there
 * is no page origin or browser session. Keep Request bodies and signals intact. */
export function serverRequestTarget(input: RequestInfo | URL): RequestInfo | URL {
  if (typeof window === "undefined") return input
  const raw = typeof input === "string" ? input : input instanceof URL ? input.href : input.url
  let url: URL
  try {
    url = new URL(raw, typeof document === "undefined" ? window.location.href : document.baseURI)
  } catch {
    throw new Error("Invalid or cross-origin server request")
  }
  const page = window.location.origin
  const allowed = url.origin === page ? page : getServerOrigin()
  if (!allowed || url.origin !== allowed || (url.protocol !== "https:" && url.protocol !== "http:") ||
      url.username || url.password) {
    throw new Error("Refusing cross-origin request outside the page and configured server")
  }
  // Request URLs are immutable. Retain the original body, headers and signal.
  if (input instanceof Request) return input
  // Build the destination from the selected origin and parsed path. A path
  // starting with two slashes is only safe behind an explicit origin.
  const path = url.pathname + url.search + url.hash
  if (allowed === page && typeof input === "string" && input.startsWith("/") && !path.startsWith("//")) {
    return path
  }
  return allowed + path
}
