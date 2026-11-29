import { useCallback, useState } from "react"

/** Said when the Word document changed under a choice already made, so the person has to choose again. */
export const WORD_CONSENT_STALE_NOTICE = "The Word document changed. Turn Allow agent edits on again to send this message with it."

/** The server's reason when the document changed after the person allowed the agent to change it. */
export const WORD_CONSENT_STALE_REASON = "word_consent_stale"

/** One submission id per new message: a retry of the same message carries it again, so the server runs it once. */
export function newWordSubmissionId(): string {
  const bytes = new Uint8Array(16)
  crypto.getRandomValues(bytes)
  return "wsub_" + Array.from(bytes, b => b.toString(16).padStart(2, "0")).join("")
}

export type WordMessageMetadata = {
  artifact_refs: ({ page_id: string } | { page_id: string; word_write_version: string })[]
  word_write_submission_id?: string
}

/**
 * What a message carries for the Word document beside the chat. Without the
 * person's choice the agent may only read it ({page_id}). With it, the version
 * the person saw names the consent (word_write_version) and the submission id
 * makes a retry of the same message one run, not two. The server decides again
 * on every message.
 */
export function wordMessageMetadata(args: { pageId: string | null; version?: string; allowed: boolean; submissionId: string }): WordMessageMetadata | undefined {
  const { pageId, version, allowed, submissionId } = args
  if (!pageId) return undefined
  if (allowed && version && /^[1-9][0-9]{0,18}$/.test(version)) {
    return { artifact_refs: [{ page_id: pageId, word_write_version: version }], word_write_submission_id: submissionId }
  }
  return { artifact_refs: [{ page_id: pageId }] }
}

type Choice = { key: string; allowed: boolean; version?: string; stale: boolean }

/**
 * The person's choice to let the agent change one Word document, for one
 * message. It is bound to the conversation, the document and the version shown
 * when it was made, and is never remembered: another document, another
 * conversation or a sent message starts over. A version the person saved
 * themselves moves the choice along; any other change turns it off and asks again.
 */
export function useWordMessage({ scope, pageId, blocked, version, ownSave }: {
  /** Identity of the person, workspace and conversation. */
  scope: string
  pageId: string | null
  /** Why the document cannot go with the next message, in words; null when it can. */
  blocked: string | null
  /** The version the editor shows now, once known. */
  version?: string
  /** The version this editor itself saved last, if any. */
  ownSave?: string
}) {
  const key = JSON.stringify([scope, pageId])
  const [choice, setChoice] = useState<Choice>({ key, allowed: false, stale: false })
  const [submissionId, setSubmissionId] = useState(newWordSubmissionId)
  // Reset during render: an earlier choice must not come back with its document.
  if (choice.key !== key) setChoice({ key, allowed: false, stale: false })
  else if (choice.allowed && version && choice.version !== version) {
    setChoice(version === ownSave ? { ...choice, version } : { key, allowed: false, stale: true })
  }
  const current = choice.key === key ? choice : null
  const allowed = Boolean(current?.allowed) && pageId !== null && Boolean(current?.version) && current?.version === version
  const stale = Boolean(current?.stale)
  const setAllowed = useCallback((value: boolean) => {
    setChoice({ key, allowed: value && Boolean(version), version: value ? version : undefined, stale: false })
  }, [key, version])
  const requireConsent = useCallback(() => {
    if (!pageId) return
    setChoice(c => c.key === key ? { key, allowed: false, stale: true } : c)
  }, [key, pageId])
  // A sent message spends its submission id and its choice; the next message starts over.
  const sent = useCallback(() => {
    setChoice({ key, allowed: false, stale: false })
    setSubmissionId(newWordSubmissionId())
  }, [key])
  const metadata = useCallback((): WordMessageMetadata | undefined =>
    blocked || stale ? undefined : wordMessageMetadata({ pageId, version, allowed, submissionId }), [blocked, stale, pageId, version, allowed, submissionId])
  return { allowed, setAllowed, requireConsent, sent, metadata, stale }
}
