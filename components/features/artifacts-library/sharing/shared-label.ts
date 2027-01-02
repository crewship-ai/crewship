/**
 * What to call the version marked as shared. The mark outlives a return to
 * private, so while the artifact is private it reads "Was shared". Both facts
 * come from the same answer of the server.
 */
export const sharedName = (isPrivate: boolean | undefined) => isPrivate === true ? "Was shared" : "Shared"

/** The tone and words of a `StatusPill` for that version. */
export const sharedStatus = (isPrivate: boolean | undefined, version?: number) => ({
  tone: isPrivate === true ? "muted" as const : "success" as const,
  label: `${sharedName(isPrivate)}${version === undefined ? "" : ` v${version}`}`,
})
