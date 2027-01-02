/**
 * Hands a skill draft from another page (a chat's skill proposal, "Edit
 * first") to the Skills page's editor. The draft rides in sessionStorage
 * under a one-time key and the URL carries only that key (`/skills?draft=`),
 * so a SKILL.md never lands in the address bar or history.
 */

export interface SkillDraftHandoff {
  name: string
  description: string
  /** The SKILL.md body without its front matter. */
  body: string
  /** Where the proposal is staged, so the editor can say what it came from. */
  source?: { crewId: string; fileName: string }
}

const PREFIX = "crewship.skillDraft."
export const SKILL_DRAFT_PARAM = "draft"

/** Stores the draft and returns the Skills URL that opens it in the editor. */
export function skillDraftHref(draft: SkillDraftHandoff, workspaceId?: string | null): string {
  const key = Math.random().toString(36).slice(2, 10) + Date.now().toString(36)
  try { sessionStorage.setItem(PREFIX + key, JSON.stringify(draft)) } catch { /* the editor opens empty */ }
  const params = new URLSearchParams({ [SKILL_DRAFT_PARAM]: key })
  if (workspaceId) params.set("workspace_id", workspaceId)
  return `/skills?${params}`
}

/** Reads and forgets the draft under `key`; null when it is gone or malformed. */
export function takeSkillDraft(key: string): SkillDraftHandoff | null {
  try {
    const raw = sessionStorage.getItem(PREFIX + key)
    sessionStorage.removeItem(PREFIX + key)
    if (!raw) return null
    const value = JSON.parse(raw) as Partial<SkillDraftHandoff>
    if (typeof value.name !== "string" || typeof value.body !== "string") return null
    return { name: value.name, description: typeof value.description === "string" ? value.description : "", body: value.body, source: value.source }
  } catch {
    return null
  }
}

/** The body of a SKILL.md: everything after its front matter, trimmed. */
export function skillBodyOf(markdown: string): string {
  const front = /^---\s*\n[\s\S]*?\n---\s*\n?/.exec(markdown)
  return (front ? markdown.slice(front[0].length) : markdown).trim()
}
