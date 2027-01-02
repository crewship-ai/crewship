// The server's limits on a secret's tags (internal/api/credential_audit.go).
// More than that is refused, so the form says it before a save.

export const MAX_TAGS = 8
export const MAX_TAG_LENGTH = 32

/** The list with the tag still in the field, which counts as typed. Never drops anything. */
export function withTypedTag(tags: string[], typed: string): string[] {
  const tag = typed.trim().toLowerCase()
  return tag && !tags.includes(tag) ? [...tags, tag] : tags
}

export const tagTooLong = (tag: string) => [...tag.trim()].length > MAX_TAG_LENGTH

/** Why this list cannot be saved and what to do, or null. */
export function tagsProblem(tags: string[]): string | null {
  const long = tags.find(tagTooLong)
  if (long) return `“${[...long].slice(0, MAX_TAG_LENGTH).join("")}…” is too long. A tag can have up to ${MAX_TAG_LENGTH} characters.`
  const over = tags.length - MAX_TAGS
  return over > 0 ? `Remove ${over} ${over === 1 ? "tag" : "tags"} to save. A secret can have up to ${MAX_TAGS}.` : null
}
