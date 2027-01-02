"use client"

import { create } from "zustand"
import { persist } from "zustand/middleware"

import type { Attachment } from "@/components/ai-elements/attachments"
import type { AttachmentOwner } from "@/lib/attachment-message"
import { createComposerPersistence, storedDraftId } from "@/stores/composer-persistence"

export type { AttachmentOwner }

/**
 * A composer attachment: the presentational `Attachment` (what the chip
 * renders) plus the server-assigned path (what the MESSAGE has to name).
 *
 * The upload response carries two paths — `agent_path`, the absolute
 * `/output/<slug>/attachments/<chatId>/<file>`, kept in `url`; and `path`,
 * the `attachments/<chatId>/<file>` form relative to the agent's working
 * directory, kept here. The message names the relative one
 * (lib/attachment-message.ts). Both are kept because they answer different
 * questions and deriving either from the other means parsing a filename.
 */
export type ComposerAttachment = Attachment & {
  /** `attachments/<chatId>/<filename>` — set once the upload succeeds. */
  path?: string
  /**
   * The source File, kept only while the upload has not succeeded.
   *
   * It is what makes Retry possible on a failed chip: the bytes are still in
   * the page, so a refused upload does not cost the user a second trip through
   * the file picker (three screens on a phone, and the camera roll on the way
   * back). Dropped the moment the upload lands, so a finished attachment is
   * not holding 25 MB alive, and never persisted — `partialize` below writes
   * only `modelId` and `drafts`, so nothing here is ever serialised.
   */
  file?: File
  /** Not uploaded because the server refused to share it with the agent's crew. */
  shareRefused?: boolean
  /** Open as a Sheet was requested. Keep the choice on this chip until resolved. */
  sheetPending?: boolean
  /**
   * Which ask-form field this upload answers, if any.
   *
   * The list is keyed by SESSION and that is deliberately unchanged: one
   * session, one place a file can be, so the abort registry, the retry path
   * and the "did the user delete this chip mid-upload" check keep working on
   * one list. What was missing is which question a file answers — every
   * `file` / `photo` field of an open form read the whole list, so one upload
   * satisfied every required upload field and the message named it under each
   * of them.
   *
   * Ownership therefore rides on the ATTACHMENT rather than becoming a second
   * keying of the store. Absent is the plain composer's case — the file
   * belongs to the message, not to a question — and every path that predates
   * ask forms keeps working by writing nothing here.
   */
  owner?: AttachmentOwner
}

export function sameOwner(a: AttachmentOwner | undefined, b: AttachmentOwner): boolean {
  return !!a && a.formId === b.formId && a.field === b.field
}

/** The uploads that answer one form field. */
export function attachmentsForOwner(
  list: ComposerAttachment[],
  owner: AttachmentOwner,
): ComposerAttachment[] {
  return list.filter((a) => sameOwner(a.owner, owner))
}

/** The uploads that answer no question: the message's own attachments, which
 *  is everything the composer's paperclip, camera and drop zone produce. */
export function messageOwnAttachments(list: ComposerAttachment[]): ComposerAttachment[] {
  return list.filter((a) => !a.owner)
}

/** The artifact an unsent question is about, in the version the person had open. */
export interface DraftPageContext { slug: string; version?: number }

/** One person's unsent message in one chat; the key `drafts` and `pageContexts` share. */
export const composerDraftKey = (userId: string, sessionId: string) => JSON.stringify(["user", userId, sessionId])

interface ComposerState {
  modelId: string | null
  drafts: Record<string, string>
  /**
   * Kept beside the draft and as long as it: a question typed about an
   * artifact must not come back after a reload as an ordinary message, which
   * would also drop the read-only mode.
   */
  pageContexts: Record<string, DraftPageContext>
  attachments: Record<string, ComposerAttachment[]>
  setModel: (id: string | null) => void
  setDraft: (sessionId: string, text: string) => void
  clearDraft: (sessionId: string) => void
  setPageContext: (key: string, context: DraftPageContext) => void
  clearPageContext: (key: string) => void
  addAttachments: (sessionId: string, items: ComposerAttachment[]) => void
  /** Patch one attachment in place — an upload finishing, failing, or being
   *  retried. In place because remove+add moves the chip to the end of the
   *  list: the message names paths in composer order, so a retried file would
   *  quietly reorder what the user sees and what the agent is told. */
  updateAttachment: (
    sessionId: string,
    id: string,
    patch: Partial<ComposerAttachment>,
  ) => void
  removeAttachment: (sessionId: string, id: string) => void
  /**
   * Assign `owner` to the attachments that were created for `files` and do not
   * belong to a field yet.
   *
   * Matched on File IDENTITY (the `file` each pending chip holds for Retry),
   * not on position or on "everything new", so a file dropped on the composer
   * at the same moment cannot be swept into a form field by accident.
   *
   * It is a separate step because the record is minted inside
   * `useAttachmentUpload` (composer/attachment-zone.tsx), which does not take
   * an owner yet — see the seam noted there. Until it does, the field's own
   * upload handler claims what it just started, synchronously, before the
   * first request is awaited. If that ordering ever changed the file would
   * stay unowned, which is the safe direction: an unowned upload satisfies no
   * required field and is named by the message block instead of vanishing.
   */
  claimAttachmentsForFiles: (
    sessionId: string,
    owner: AttachmentOwner,
    files: File[],
  ) => void
  /**
   * Drop the message's own attachments — what a send consumes. If supplied,
   * the IDs limit cleanup to the attachments that were in that send.
   *
   * Field-owned uploads are deliberately kept: they are an open form's
   * answers, and an unrelated message going out from the same composer is not
   * a reason to silently discard the receipt somebody just photographed into a
   * question above it. The sheet clears its own when it closes.
   */
  clearAttachments: (sessionId: string, sentIds?: readonly string[]) => void
  /** Drop every list whose key starts with `prefix` (a human+workspace scope
   *  that is no longer current). An empty prefix never matches. */
  dropAttachmentsByPrefix: (prefix: string) => void
  /** Drop every upload that answers a field of `formId` — the sheet closing,
   *  sent or abandoned. Its answers do not outlive it. */
  clearFormAttachments: (sessionId: string, formId: string) => void
}

/** Write a session's list back, dropping the key when nothing is left so an
 *  empty session is indistinguishable from one that never had attachments. */
function withList(
  attachments: Record<string, ComposerAttachment[]>,
  sessionId: string,
  list: ComposerAttachment[],
): Record<string, ComposerAttachment[]> {
  const next = { ...attachments }
  if (list.length === 0) delete next[sessionId]
  else next[sessionId] = list
  return next
}

const PERSIST_KEY = "crewship-composer"
const persistence = createComposerPersistence()

export const useComposerStore = create<ComposerState>()(
  persist(
    (set) => ({
      modelId: null,
      drafts: {},
      pageContexts: {},
      attachments: {},
      setModel: (modelId) => set({ modelId }),
      setDraft: (sessionId, text) =>
        set((s) => ({ drafts: { ...s.drafts, [sessionId]: text } })),
      clearDraft: (sessionId) =>
        set((s) => {
          const next = { ...s.drafts }
          delete next[sessionId]
          return { drafts: next }
        }),
      setPageContext: (key, context) =>
        set((s) => ({ pageContexts: { ...s.pageContexts, [key]: context } })),
      clearPageContext: (key) =>
        set((s) => {
          if (!s.pageContexts[key]) return s
          const next = { ...s.pageContexts }
          delete next[key]
          return { pageContexts: next }
        }),
      addAttachments: (sessionId, items) =>
        set((s) => ({
          attachments: {
            ...s.attachments,
            [sessionId]: [...(s.attachments[sessionId] ?? []), ...items],
          },
        })),
      updateAttachment: (sessionId, id, patch) =>
        set((s) => {
          const list = s.attachments[sessionId]
          if (!list?.some((a) => a.id === id)) return s
          return {
            attachments: {
              ...s.attachments,
              [sessionId]: list.map((a) => (a.id === id ? { ...a, ...patch } : a)),
            },
          }
        }),
      removeAttachment: (sessionId, id) =>
        set((s) => ({
          attachments: {
            ...s.attachments,
            [sessionId]: (s.attachments[sessionId] ?? []).filter((a) => a.id !== id),
          },
        })),
      claimAttachmentsForFiles: (sessionId, owner, files) =>
        set((s) => {
          const list = s.attachments[sessionId]
          if (!list) return s
          let claimed = false
          const next = list.map((a) => {
            if (a.owner || !a.file || !files.includes(a.file)) return a
            claimed = true
            return { ...a, owner }
          })
          return claimed ? { attachments: { ...s.attachments, [sessionId]: next } } : s
        }),
      clearAttachments: (sessionId, sentIds) =>
        set((s) => {
          const list = s.attachments[sessionId]
          if (!list) return s
          const sent = sentIds && new Set(sentIds)
          return { attachments: withList(s.attachments, sessionId, list.filter(a => a.owner || (sent && !sent.has(a.id)))) }
        }),
      dropAttachmentsByPrefix: (prefix) =>
        set((s) => {
          if (!prefix) return s
          const keys = Object.keys(s.attachments).filter((k) => k.startsWith(prefix))
          if (keys.length === 0) return s
          const next = { ...s.attachments }
          for (const k of keys) delete next[k]
          return { attachments: next }
        }),
      clearFormAttachments: (sessionId, formId) =>
        set((s) => {
          const list = s.attachments[sessionId]
          if (!list) return s
          const kept = list.filter((a) => a.owner?.formId !== formId)
          if (kept.length === list.length) return s
          return { attachments: withList(s.attachments, sessionId, kept) }
        }),
    }),
    {
      name: PERSIST_KEY,
      storage: persistence.storage,
      partialize: (s) => ({ modelId: s.modelId, drafts: s.drafts, pageContexts: s.pageContexts }),
    },
  ),
)

persistence.watchOtherTabs(PERSIST_KEY, useComposerStore.getState, useComposerStore.setState)

/** Whether the unsent message of this chat would survive closing the tab. */
export const isDraftSaved = (key: string): boolean => persistence.isDraftSaved(PERSIST_KEY, key, useComposerStore.getState().drafts[key])

export function draftSendId(userId: string | undefined, chatId: string, text: string) {
  if (!userId) return
  const draft = storedDraftId(PERSIST_KEY, composerDraftKey(userId, chatId), text)
  if (draft !== null) return draft
  // An older draft or one that barely fit has no id to protect a second send.
  if (!window.confirm("This browser could not verify whether this draft was already sent. Send it anyway?")) return false
}

// Use map entries for external IDs. Persist ordinary records for existing tabs.
function withDraftEntry<T>(entries: Record<string, T>, key: string, value: T): Record<string, T> {
  const next = new Map(Object.entries(entries))
  next.set(key, value)
  return Object.fromEntries(next)
}

/** A question and its artifact belong to one user and chat, in a single write. */
export function setAskedDraft(userId: string, sessionId: string, context: DraftPageContext, text?: string): void {
  const key = composerDraftKey(userId, sessionId)
  useComposerStore.setState((s) => ({
    pageContexts: withDraftEntry(s.pageContexts, key, context),
    ...(text && !s.drafts[key]?.trim() ? { drafts: withDraftEntry(s.drafts, key, text) } : {}),
  }))
}

/** Keeps the stored copy of a sent message, which leaves its box on screen, until `releaseDraft`. */
export function holdDraft(id: string, key: string, text: string): void {
  persistence.hold(id, key, text)
  // While it is still in the box, it is stored as it is.
  if (!useComposerStore.getState().drafts[key]) useComposerStore.setState({})
}

/** The message is stored elsewhere, back in its box, or the server has it. */
export function releaseDraft(id: string): void {
  if (persistence.release(id)) useComposerStore.setState({})
}
