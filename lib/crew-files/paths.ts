/**
 * The two path contracts of the crew file routes, in one place.
 *
 * A listing (`GET /api/v1/crews/{id}/files`, `GET /api/v1/agents/{id}/files`)
 * answers with STORAGE KEYS: `<crewId>/<slug>/…` for the output tree that is
 * mounted at `/output`, and `crews/<crewId>/shared/…` for the crew's shared
 * tree mounted at `/crew/shared`.
 *
 * The routes take two different shapes back (internal/server/routes_files.go):
 *
 *  - content routes (`files/save`, `files/download`, `files/delete`) take
 *    `<crewId>/…` or `shared/…`; anything else is 400 "invalid path";
 *  - the listing's `subdir` is RELATIVE to the root of that listing: the
 *    crew's output root for the crew route (plus `shared/…` for the shared
 *    tree), the agent's home for the agent route. A crew id in `subdir` is
 *    joined a second time and lists a folder that does not exist.
 *
 * So "always add the id" and "always strip the id" are both wrong for one of
 * the two. Every caller turns a storage key into a request path through
 * {@link crewContentPath} or {@link crewListSubdir} / {@link agentListSubdir}.
 */

/** The storage key of the crew's shared tree root. */
export function crewSharedKey(crewId: string): string {
  return `crews/${crewId}/shared`
}

function trimSlashes(path: string): string {
  return path.replace(/^\/+|\/+$/g, "")
}

/** Strips `prefix` + "/" (or an exact `prefix`) from `path`; null when it does not start with it. */
function under(path: string, prefix: string): string | null {
  if (path === prefix) return ""
  return path.startsWith(`${prefix}/`) ? path.slice(prefix.length + 1) : null
}

/**
 * A storage key as the content routes take it: `<crewId>/…` or `shared/…`.
 * Null for a key that belongs to no tree of this crew.
 */
export function crewContentPath(crewId: string, key: string): string | null {
  const path = trimSlashes(key)
  const shared = under(path, crewSharedKey(crewId))
  if (shared !== null) return shared ? `shared/${shared}` : "shared"
  if (under(path, crewId) !== null) return path
  return null
}

/**
 * A storage key as the crew listing's `subdir`: relative to the crew's output
 * root, or `shared/…` for the shared tree. Empty string is the crew root.
 */
export function crewListSubdir(crewId: string, key: string): string | null {
  const path = trimSlashes(key)
  const shared = under(path, crewSharedKey(crewId))
  if (shared !== null) return shared ? `shared/${shared}` : "shared"
  return under(path, crewId)
}

/**
 * A storage key as the agent listing's `subdir`: relative to the agent's home
 * (`<crewId>/<slug>`). Empty string is the home itself.
 */
export function agentListSubdir(crewId: string, slug: string, key: string): string | null {
  return under(trimSlashes(key), `${crewId}/${slug}`)
}

/** A file name joined onto a content path, never producing `//` or a leading `/`. */
export function joinContentPath(folder: string, name: string): string {
  return [trimSlashes(folder), name].filter(Boolean).join("/")
}

/**
 * The generated agent files holding resolved credentials, relative to an
 * agent's home. Mirrors `protectedAgentConfigRelPaths` in
 * internal/api/proxy_files.go; the server refuses them regardless.
 */
export const PROTECTED_AGENT_CONFIG_PATHS: readonly string[] = [
  ".codex/auth.json",
  ".codex/config.toml",
  ".cursor/mcp.json",
  ".factory/mcp.json",
  ".gemini/oauth_creds.json",
  ".gemini/settings.json",
  ".mcp.json",
  "opencode.json",
]

/** Where a storage key sits, in the words the UI uses. */
export type CrewFilePlace =
  | { kind: "agent-home"; slug: string; rest: string }
  | { kind: "attachments"; slug: string }
  | { kind: "runs"; slug: string }
  | { kind: "protected"; slug: string }
  | { kind: "crew-shared"; rest: string }
  | { kind: "crew-root" }
  | { kind: "outside" }

const ATTACHMENTS = "attachments"
const RUNS = "runs"

/** Classifies a storage key (a folder or a file) of this crew. */
export function crewFilePlace(crewId: string, key: string): CrewFilePlace {
  const path = trimSlashes(key)
  const shared = under(path, crewSharedKey(crewId))
  if (shared !== null) return { kind: "crew-shared", rest: shared }
  const rest = under(path, crewId)
  if (rest === null) return { kind: "outside" }
  if (rest === "") return { kind: "crew-root" }
  const [slug, ...inner] = rest.split("/")
  const relative = inner.join("/")
  const first = (inner[0] ?? "").toLowerCase()
  if (first === ATTACHMENTS) return { kind: "attachments", slug }
  if (first === RUNS) return { kind: "runs", slug }
  if (PROTECTED_AGENT_CONFIG_PATHS.includes(relative)) return { kind: "protected", slug }
  return { kind: "agent-home", slug, rest: relative }
}

/** Why a folder takes no drop, said to the person holding the files. */
export type DropRefusal = "attachments" | "runs" | "protected" | "crew-root" | "outside"

export const DROP_REFUSAL_TEXT: Record<DropRefusal, string> = {
  attachments: "Chat attachments belong to their chat. Drop into the agent’s home or Crew shared instead.",
  runs: "Run records are written by the runtime only.",
  protected: "This is the agent’s generated configuration.",
  "crew-root": "Drop into an agent’s home or into Crew shared.",
  outside: "This folder is not part of the crew.",
}

/**
 * Whether a folder (storage key) is a known working target for a drop: an
 * agent's home outside `attachments/` and `runs/`, or the crew's shared tree.
 */
export function dropTarget(crewId: string, folderKey: string): { ok: true; place: "agent-home" | "crew-shared" } | { ok: false; reason: DropRefusal } {
  const place = crewFilePlace(crewId, folderKey)
  switch (place.kind) {
    case "agent-home":
      // A dot-folder holding generated configuration (.codex, .gemini …) is
      // not refused as a whole; the protected files inside it are, per file.
      return { ok: true, place: "agent-home" }
    case "crew-shared":
      return { ok: true, place: "crew-shared" }
    default:
      return { ok: false, reason: place.kind }
  }
}

/** Whether a single file dropped into `folderKey` would land on a protected or read-only path. */
export function fileDropRefusal(crewId: string, folderKey: string, name: string): DropRefusal | null {
  const place = crewFilePlace(crewId, joinContentPath(folderKey, name))
  if (place.kind === "agent-home" || place.kind === "crew-shared") return null
  return place.kind === "crew-root" ? "crew-root" : place.kind
}
