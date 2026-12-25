"use client"

import { useCallback, useEffect, useRef, useState } from "react"
import { type CommentCopies, artifactDraftRevision, clearArtifactDraft, openArtifactDraft, writeArtifactDraft } from "@/lib/artifact-drafts"

/**
 * reading: locked, nothing said. failed: locked, the person chooses. ready:
 * every change is stored. unsaved: writing without this browser's storage.
 * revoked: the server took the read of the Page away and the drafts are gone.
 */
export type CommentDraftStatus = "reading" | "conflict" | "ready" | "failed" | "unsaved" | "revoked"
/** One opening of one draft. Coming back to a key is another opening, so nothing of the earlier one counts. */
interface Opening { key: string | null; status: CommentDraftStatus; text: string; copies?: CommentCopies; id: object }
export interface SubmittedDraft { id: object; key: string; text: string; revision: number; stored: boolean }
export interface CommentDraft {
  text: string
  status: CommentDraftStatus
  copies?: CommentCopies
  choose: (which: keyof CommentCopies) => void
  /** The field takes text and a comment may be sent. */
  ready: boolean
  /** Rejects when the browser did not store the text; the text stays in the field. */
  change: (text: string) => Promise<void>
  submitted: () => SubmittedDraft | null
  /** The comment was accepted: its draft goes, newer text stays. */
  settle: (submitted: SubmittedDraft) => { emptied: boolean; stored: Promise<void> }
  retry: () => void
  writeWithoutSaving: () => void
}

const opened = (key: string | null): Opening => ({ key, status: "reading", text: "", id: {} })

/** An unsent comment kept in this browser. `enabled` is the right to comment; without it nothing is read. */
export function useCommentDraft(key: string | null, enabled: boolean): CommentDraft {
  const [state, setState] = useState(() => opened(key))
  let now = state
  // No key is a pause (the session or the Page is being read again), not another draft.
  if (key !== null && state.key !== key) { now = opened(key); setState(now) }
  const latest = useRef({ key, now })
  latest.current = { key, now }
  const mine = key !== null && now.key === key
  const writable = mine && enabled && (now.status === "ready" || now.status === "unsaved")

  const { id, status } = now
  const reading = mine && enabled && status === "reading"
  useEffect(() => {
    if (!reading || key === null) return
    const move = (next: Partial<Opening>) => setState(previous => previous.id === id && previous.status === "reading" ? { ...previous, ...next } : previous)
    return openArtifactDraft(key, {
      read: text => move({ status: "ready", text }),
      conflict: copies => move({ status: "conflict", copies }),
      recover: text => move({ status: "unsaved", text }),
      failed: revoked => move({ status: revoked ? "revoked" : "failed" }),
    })
  }, [reading, key, id])

  const change = useCallback(async (text: string) => {
    const { key: at, now: open } = latest.current
    if (at === null || open.key !== at || open.id !== id || (open.status !== "ready" && open.status !== "unsaved")) return
    setState(previous => previous.id === id ? { ...previous, text } : previous)
    if (open.status === "ready") await writeArtifactDraft(at, text)
  }, [id])
  const submitted = () => writable && key !== null ? { id, key, text: now.text, revision: artifactDraftRevision(key), stored: status === "ready" } : null
  const settle = useCallback((sent: SubmittedDraft) => {
    const { key: at, now: open } = latest.current
    const same = at === sent.key && open.key === sent.key && open.text === sent.text && (open.id === sent.id || (sent.stored && open.status === "ready"))
    const unchanged = !sent.stored || artifactDraftRevision(sent.key) === sent.revision
    // Text written without storage never touches the stored draft.
    const stored = sent.stored && unchanged ? clearArtifactDraft(sent.key, sent.text, sent.revision) : Promise.resolve()
    if (same && unchanged) setState(previous => previous.id === open.id && previous.text === sent.text ? { ...previous, text: "" } : previous)
    return { emptied: same && unchanged, stored }
  }, [])
  const after = (next: CommentDraftStatus) => () => setState(previous => previous.id === id && previous.status === "failed" ? { ...previous, status: next } : previous)

  return {
    copies: mine && enabled ? now.copies : undefined,
    choose: which => {
      if (!mine || !enabled) return
      setState(previous => previous.id === id && previous.copies
        ? { ...previous, text: previous.copies[which], copies: undefined, status: "unsaved" }
        : previous)
    },
    text: mine && enabled && (status === "ready" || status === "unsaved") ? now.text : "",
    status: mine ? status : "reading", ready: writable,
    change, submitted, settle, retry: after("reading"), writeWithoutSaving: after("unsaved"),
  }
}
