"use client"

import { randomUUIDv4 } from "@/lib/random-id"
import { createContext, useCallback, useContext, useEffect, useRef } from "react"
import { cn } from "@/lib/utils"
import { Camera } from "lucide-react"
import { toast } from "@/lib/toast"

import {
  Attachments,
  AttachmentDropZone,
  AttachmentTrigger,
} from "@/components/ai-elements/attachments"
import { Button } from "@/components/ui/button"
import { useComposerStore, type ComposerAttachment } from "@/stores/composer-store"
import { useWorkspace } from "@/hooks/use-workspace"
import { useAttachmentScope } from "@/hooks/use-attachment-scope"
import { useSheetIntake } from "../artifact-context/sheet/sheet-intake"
import { AttachmentAudienceNotice, attachmentShare, useAgentCrew, useAttachmentAudience } from "./attachment-audience"
import {
  abortIfPending,
  clearAbort,
  currentScopeEpoch,
  identityConfirmed,
  queueFor,
  registerAbort,
  untilConfirmed,
} from "@/lib/chat-attachment-jobs"
import { apiFetch } from "@/lib/api-fetch"
import { emitChatEvent, mimeKind, uploadFailureReason } from "@/lib/telemetry"
import { announceChatAttachments } from "@/lib/crew-files/live-events"
import {
  PROVISIONAL_ATTACHMENT_LIMITS,
  filesFromClipboard,
  textFromClipboard,
  refusalMessage,
  uploadAnswerRefusal,
  uploadFailureLabel,
  validateAttachmentBatch,
  type RejectedFile,
  type UploadRefusal,
} from "@/lib/chat-attachment-queue"

/** Where the bytes came from. Four controls, one upload path. */
export type AttachmentSource = "picker" | "drop" | "paste" | "camera"

type UploadFailureReason =
  | "http_error"
  | "network"
  | "too_large"
  | "unsupported_type"
  | "empty"
  | "too_many"
  | "rate_limited"
  | "unknown"

/**
 * A refused upload, carrying the CLASS of refusal alongside the sentence the
 * user is shown.
 *
 * The two are deliberately different things and only one of them is recorded:
 * `message` is the server's own words and can name a path or echo a driver
 * error; it is stored for debugging and never rendered (no text, title or
 * aria-*). `reason` is a closed set: telemetry gets it, and the chip and notice
 * show its sanitized label (uploadFailureLabel).
 */
class UploadFailure extends Error {
  constructor(
    message: string,
    readonly reason: UploadFailureReason,
    readonly status?: number,
    /** What the chip says when it can be more exact than `reason`. Also a closed set. */
    readonly refusal?: UploadRefusal,
  ) {
    super(message)
    this.name = "UploadFailure"
  }
}

// Limits (the instance upload limit per file, file count per message) live in
// lib/chat-attachment-queue.ts; every entry point validates through there.

interface AttachmentZoneProps {
  agentId: string
  sessionId: string
  children: React.ReactNode
  /**
   * Draw the chip list for this session's attachments. Default true.
   *
   * There is ONE attachment list per session (the store), and more than one
   * zone can be mounted over it at a time: the composer always has one, and a
   * form's `file` / `photo` field mounts another while its sheet is open. Two
   * zones drawing the same list put the same file on screen twice, which reads
   * as "did I attach that twice?".
   *
   * So the list is never duplicated to fix that — the renderer is switched
   * off. The drop target stays live either way: dropping a file on the
   * composer while a sheet is open must still attach it, it just appears in
   * the sheet, next to the field that asked for it.
   */
  showChips?: boolean
  chipsBeforeInput?: boolean
  chipListClassName?: string
}

function isAbortError(err: unknown): boolean {
  return err instanceof DOMException && err.name === "AbortError"
}

/**
 * "Make sure this conversation exists, and tell me whether it does."
 *
 * A chat opened on an agent with no history is a DRAFT: the page mints the id
 * locally and nothing is written server-side until the conversation actually
 * starts (PRD Step 3 — arriving is not sending). The upload endpoint resolves
 * the chat row before it will take a byte (`SELECT agent_id FROM chats WHERE
 * id = ?`, internal/api/proxy_attachments.go) and answers 404 Chat not found
 * when there is none — so the first conversation with an agent accepted text
 * before it accepted a file, and "photograph the receipt, attach it, send" died
 * on the attach.
 *
 * Attaching a file IS an intent to converse, so it creates the row the same way
 * the first message does: ChatPanel's own `ensureSession`, which is already
 * handed to the composer for the send path, reaches the upload through here.
 * That keeps ONE creation path — it is idempotent per session (an in-flight map
 * collapses racing callers, and the POST is an `INSERT OR IGNORE` upsert), so
 * two files dropped at once still produce exactly one row.
 *
 * A CONTEXT rather than a prop because the zones are not all mounted by the
 * composer's own JSX: an ask form's `file` / `photo` field mounts another one
 * inside the sheet, over the same per-session list, and that upload needs the
 * row for exactly the same reason. Both live under the composer's provider.
 *
 * `null` (no provider) means "nobody can vouch for this session" and the upload
 * proceeds as it always did — that is the honest default for any future zone
 * mounted on a conversation that already exists.
 */
export type EnsureChatSession = () => Promise<boolean>

const EnsureChatSessionContext = createContext<EnsureChatSession | null>(null)

export function EnsureChatSessionProvider({
  ensureSession,
  children,
}: {
  ensureSession: EnsureChatSession
  children: React.ReactNode
}) {
  return (
    <EnsureChatSessionContext.Provider value={ensureSession}>
      {children}
    </EnsureChatSessionContext.Provider>
  )
}

/**
 * Who answers a file refused before upload (too large, empty, over the
 * count). Without a provider it is a toast, as it always was. Chat v5 shows
 * the refusal inline next to the composer instead (PRD ch. 7, one cause, one
 * manifestation), so it provides a handler here.
 */
export type AttachmentRefusalHandler = (rejected: RejectedFile[]) => void
export const AttachmentRefusalContext = createContext<AttachmentRefusalHandler | null>(null)

/**
 * Upload a single file to the session's attachment store. The endpoint
 * lives at POST /api/v1/agents/{agentId}/chats/{chatId}/attachments —
 * file lands at /output/<slug>/attachments/<chatId>/<filename> on the
 * agent side. Returns the server-assigned path so the chip can later
 * be referenced in the prompt.
 */
async function uploadOne(
  agentId: string,
  sessionId: string,
  workspaceId: string,
  file: File,
  signal?: AbortSignal,
  shareCrewId: string | null = null,
): Promise<{ path: string; agent_path: string }> {
  const form = new FormData()
  form.append("file", file)
  // Who besides the chat may use the file; the server stores it with the file.
  form.append("share", shareCrewId ? "crew" : "chat")
  // The crew the person saw. The server refuses if the agent has moved on.
  if (shareCrewId) form.append("share_crew_id", shareCrewId)
  // workspace_id is required by the wsCtx middleware — without it the
  // request 400s before reaching the handler. Same pattern as every
  // other agent-scoped endpoint on the canvas. encodeURIComponent on
  // agentId / sessionId stops a malformed identifier from drifting into
  // a different endpoint (e.g. an id with a slash in it) — CodeQL flags
  // unescaped path interpolation as js/client-side-request-forgery.
  const url = `/api/v1/agents/${encodeURIComponent(agentId)}/chats/${encodeURIComponent(sessionId)}/attachments?workspace_id=${encodeURIComponent(workspaceId)}`
  const res = await apiFetch(url, {
    method: "POST",
    body: form,
    signal,
  })
  // A sign-in page or a proxy answers with HTML, sometimes even with 200.
  const body: unknown = await res.json().catch((err: unknown) => {
    // Cancelled, or the connection dropped while the answer was read.
    if (isAbortError(err) || err instanceof TypeError) throw err
    return null
  })
  const answer = body && typeof body === "object" ? body as { error?: unknown; code?: unknown; path?: unknown; agent_path?: unknown } : null
  if (!res.ok || typeof answer?.path !== "string") {
    throw new UploadFailure(
      typeof answer?.error === "string" ? answer.error : `HTTP ${res.status}`,
      res.ok ? "unknown" : uploadFailureReason(res.status),
      res.status,
      uploadAnswerRefusal(res.status, answer !== null, answer?.code),
    )
  }
  return { path: answer.path, agent_path: typeof answer.agent_path === "string" ? answer.agent_path : "" }
}

function errorMessage(err: unknown): string {
  const raw = err instanceof Error ? err.message : String(err)
  return raw.trim() || "the upload failed"
}

/**
 * The one upload path for chat attachments.
 *
 * Drop, paperclip and camera all land here. This used to be two verbatim
 * copies of the same ~50 lines (one in AttachmentZone, one inlined in
 * AttachmentButton's onSelect); adding a third entry point for the camera is
 * exactly the moment to stop copying it, because the copies are what let the
 * abort registry, the size guard and the "user deleted the chip mid-upload"
 * check drift apart per entry point. Retry is a fourth entry point, and it
 * runs the same `runUpload` below rather than a fifth copy.
 *
 * Returns both halves: `upload` for new files, `retry` for a chip whose upload
 * was refused.
 */
export function useAttachmentUpload(agentId: string, sessionId: string) {
  const addAttachments = useComposerStore((s) => s.addAttachments)
  const updateAttachment = useComposerStore((s) => s.updateAttachment)
  const { workspaceId } = useWorkspace()
  const ensureChatSession = useContext(EnsureChatSessionContext)
  const { key: storeKey, ready } = useAttachmentScope(sessionId)
  const sheetIntake = useSheetIntake()
  const onRefused = useContext(AttachmentRefusalContext)
  // Read when the person attaches or retries: the audience they saw then.
  const crew = useAgentCrew()
  const crewRef = useRef(crew)
  useEffect(() => { crewRef.current = crew }, [crew])

  /** The crew a file attached now would be shared with, as the line above the attachments says. */
  const seenCrew = useCallback(
    () => attachmentShare(agentId, crewRef.current) === "crew" ? crewRef.current?.crewId ?? null : null,
    [agentId],
  )

  /** One file, start to finish. The chip already exists in the store and is
   *  patched IN PLACE — never removed and re-added, which would move it to the
   *  end of the list and reorder both the chips and the paths the message
   *  names. */
  const runUpload = useCallback(
    async (att: ComposerAttachment, file: File, wsId: string, epoch: number, seen: string | null, source?: AttachmentSource) => {
      // Cancelled while it waited in the queue: stay cancelled.
      // The scope this job was queued under is gone (other human, other
      // workspace, signed out - even if the same person is back since).
      const stale = () => currentScopeEpoch() !== epoch
      // Identity unknown (session unread): keep the file, send nothing, wait
      // for the same identity to be confirmed. A different one ends the wait.
      if (!(await untilConfirmed(epoch))) return
      const current = (useComposerStore.getState().attachments[storeKey] ?? []).find((a) => a.id === att.id)
      if (!current || current.status === "cancelled" || stale()) return
      updateAttachment(storeKey, att.id, { status: "uploading", error: undefined, failureLabel: undefined })
      const ac = new AbortController()
      registerAbort(storeKey, att.id, ac)
      const startedAt = Date.now()
      // User removal is authoritative — if the chip was deleted while the
      // upload was in flight, neither outcome may put it back. `updateAttachment`
      // is a no-op for an id that is gone, so this holds for both branches.
      try {
        // The row before the bytes. On a draft session this is the POST that
        // creates the conversation; on one that already exists it is a cached
        // `true` and costs nothing. Failing here throws into the same handler
        // a refused upload uses, so a conversation that could not be started
        // produces an error chip and the inline notice rather than a chip that
        // reads as an attached file — and the endpoint is never called with a
        // chat id it would 404 on.
        if (ensureChatSession && !(await ensureChatSession())) {
          throw new UploadFailure("the conversation could not be started", "unknown")
        }
        // The identity can change, or become unknown, while the row is created.
        for (;;) {
          if (!(await untilConfirmed(epoch))) return
          if (identityConfirmed()) break // re-read synchronously right before sending
        }
        if (stale() || ac.signal.aborted || !(useComposerStore.getState().attachments[storeKey] ?? []).some((a) => a.id === att.id)) return
        // Never wider than what the person saw when they attached it, and
        // narrower if sharing was switched off or refused since, or if the
        // agent is in another crew by now.
        const share = seen !== null && seenCrew() === seen ? seen : null
        const { path, agent_path } = await uploadOne(agentId, sessionId, wsId, file, ac.signal, share)
        // `path` (relative to the agent's working directory) is what the
        // outgoing message names — without it the file lands in the
        // container and nothing ever tells the agent it is there.
        updateAttachment(storeKey, att.id, {
          status: "ready",
          url: agent_path,
          path,
          error: undefined,
          // The bytes are no longer needed: nothing left to retry, and a
          // finished attachment must not pin a large File in memory.
          file: undefined,
        })
        announceChatAttachments(sessionId)
        emitChatEvent("attachment_uploaded", {
          session_id: sessionId,
          mime_kind: mimeKind(file.type),
          size_bytes: file.size,
          source,
          duration_ms: Date.now() - startedAt,
        })
      } catch (err) {
        if (isAbortError(err)) return
        const reason = errorMessage(err)
        const refusal = err instanceof UploadFailure ? err.refusal : undefined
        if (refusal === "crew_members_only") useAttachmentAudience.getState().refuseShare(agentId)
        // The classification, never `reason` — that string is the server's and
        // it is the thing this component works to keep off the screen.
        emitChatEvent("attachment_upload_failed", {
          session_id: sessionId,
          mime_kind: mimeKind(file.type),
          size_bytes: file.size,
          source,
          reason: err instanceof UploadFailure ? err.reason : "network",
          status: err instanceof UploadFailure ? err.status : undefined,
        })
        // No path and no url: a failed upload has no file behind it, so there
        // is nothing for `sendableAttachments` to name even by accident. The
        // File is KEPT — it is what Retry re-sends.
        updateAttachment(storeKey, att.id, {
          status: "error",
          path: undefined,
          url: undefined,
          error: reason,
          failureLabel: uploadFailureLabel(refusal ?? (err instanceof UploadFailure ? err.reason : "network"), file.name),
          shareRefused: refusal === "crew_members_only",
          file,
        })
        // No toast: a toast sits over the chip row and can cover the very
        // Retry/Remove the person needs next. The chip says "Upload failed",
        // and the composer's inline notice says why Send is off and what to do.
      } finally {
        clearAbort(storeKey, att.id)
      }
    },
    [agentId, sessionId, storeKey, updateAttachment, ensureChatSession, seenCrew],
  )

  const upload = useCallback(
    async (added: File[], source?: AttachmentSource) => {
      if (!workspaceId || !ready) {
        toast.error("Still signing in — try again in a moment")
        return
      }
      // A workbook is also offered as a Sheet; one too large to attach is only offered.
      // Share the offer ID with its chip while we still have the original File.
      // An upload drops the File on success. Never match chips by name or size.
      const offerIds = new Map<File, string[]>()
      const files = sheetIntake ? sheetIntake(added, (file, id) => {
        offerIds.set(file, [...(offerIds.get(file) ?? []), id])
      }) : added
      if (files.length === 0) return
      const epoch = currentScopeEpoch()
      const seen = seenCrew()
      // Optimistically add chips with status: uploading; flip to ready
      // (with the server-side path) on success or to error on fail.
      // Pair each chip with its source File so a skipped (oversized)
      // file can't shift indices and mismatch chip ↔ file.
      const queued: Array<{ att: ComposerAttachment; file: File }> = []
      const counted = (useComposerStore.getState().attachments[storeKey] ?? []).filter(
        (a) => a.status !== "cancelled" && a.status !== "error",
      ).length
      const { accepted, rejected } = validateAttachmentBatch(counted, files)
      if (rejected.length > 0) onRefused?.(rejected)
      for (const { file: f, reason } of rejected) {
        if (!onRefused) toast.error(refusalMessage(f.name, reason, PROVISIONAL_ATTACHMENT_LIMITS))
        // A refusal that never reached the network is still a failed
        // attachment to the person holding the phone, and it is the one the
        // server-side logs can never show.
        emitChatEvent("attachment_upload_failed", {
          session_id: sessionId,
          mime_kind: mimeKind(f.type),
          size_bytes: f.size,
          source,
          reason,
        })
      }
      for (const f of accepted) {
        queued.push({
          file: f,
          att: {
            id: offerIds.get(f)?.shift() ?? randomUUIDv4(),
            name: f.name,
            size: f.size,
            type: f.type || "application/octet-stream",
            status: "validating",
            file: f,
          },
        })
      }
      if (queued.length === 0) return
      addAttachments(storeKey, queued.map(({ att }) => att))
      await Promise.all(
        queued.map(({ att, file }) => queueFor(storeKey).enqueue(att.id, () => runUpload(att, file, workspaceId, epoch, seen, source))),
      )
    },
    [sessionId, storeKey, workspaceId, ready, seenCrew, addAttachments, runUpload, sheetIntake, onRefused],
  )

  /** Re-send a chip whose upload was refused, keeping its id and its place in
   *  the list. Same guards, same endpoint, same failure handling — a retry
   *  that fails is a failure again, not a silent no-op. */
  const retry = useCallback(
    async (id: string) => {
      if (!workspaceId || !ready) {
        toast.error("Still signing in — try again in a moment")
        return
      }
      const epoch = currentScopeEpoch()
      const att = (useComposerStore.getState().attachments[storeKey] ?? []).find(
        (a) => a.id === id,
      )
      // Already running — the Retry control is only rendered on an error chip,
      // but two calls for one chip would mean two POSTs of the same file and
      // two abort controllers under one key.
      if (!att || att.status === "uploading" || att.status === "validating") return
      // No File means the page was reloaded out from under the chip. Say so
      // rather than spinning: the user has to pick the file again.
      if (!att.file) {
        toast.error("Attach the file again — the browser no longer has it to retry.")
        return
      }
      const others = (useComposerStore.getState().attachments[storeKey] ?? []).filter(
        (a) => a.id !== id && a.status !== "cancelled" && a.status !== "error",
      ).length
      if (others >= PROVISIONAL_ATTACHMENT_LIMITS.maxCount) {
        if (onRefused && att.file) onRefused([{ file: att.file, reason: "too_many" }])
        else toast.error(refusalMessage(att.name, "too_many", PROVISIONAL_ATTACHMENT_LIMITS))
        return
      }
      const seen = seenCrew()
      updateAttachment(storeKey, id, { status: "validating", error: undefined, failureLabel: undefined, shareRefused: undefined })
      await queueFor(storeKey).enqueue(id, () => runUpload(att, att.file as File, workspaceId, epoch, seen))
    },
    [storeKey, workspaceId, ready, seenCrew, updateAttachment, runUpload, onRefused],
  )

  /** Stop a queued or running upload but keep the chip (as cancelled) so the
   *  file can be retried. Removing the chip is a separate action. */
  const cancel = useCallback(
    (id: string) => {
      queueFor(storeKey).cancel(id)
      updateAttachment(storeKey, id, { status: "cancelled", error: undefined })
      abortIfPending(storeKey, id)
    },
    [storeKey, updateAttachment],
  )

  return { upload, retry, cancel }
}

export function AttachmentZone({
  agentId,
  sessionId,
  children,
  showChips = true,
  chipsBeforeInput = false,
  chipListClassName,
}: AttachmentZoneProps) {
  // Subscribe only to THIS session's attachment list — the whole-store
  // subscription re-rendered every mounted zone on any session's draft or
  // attachment write.
  const { key: storeKey } = useAttachmentScope(sessionId)
  const sessionAttachmentsRaw = useComposerStore((s) => s.attachments[storeKey])
  const removeAttachment = useComposerStore((s) => s.removeAttachment)
  const sessionAttachments = sessionAttachmentsRaw ?? []

  const { upload, retry, cancel } = useAttachmentUpload(agentId, sessionId)
  const crew = useAgentCrew()

  const handleFiles = useCallback((files: File[]) => void upload(files, "drop"), [upload])
  const handleRetry = useCallback((id: string) => void retry(id), [retry])
  // Pasted files take the same queue as the picker. Capture phase so the
  // textarea's own paste handler (which keeps files in a channel nothing
  // reads) never sees them; a text-only paste is left alone.
  const handlePasteCapture = useCallback(
    (e: React.ClipboardEvent) => {
      const files = filesFromClipboard(e.clipboardData)
      if (files.length === 0) return
      e.preventDefault()
      e.stopPropagation()
      // A clipboard can carry text next to the file (spreadsheet cells, rich
      // content). Attach the file and still insert the text.
      const text = textFromClipboard(e.clipboardData)
      const target = e.target
      if (text && target instanceof HTMLTextAreaElement) {
        // The native setter bypasses React's value tracker, so the input
        // event below is seen as a real change by the controlled textarea.
        const { selectionStart: from, selectionEnd: to, value } = target
        const setValue = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, "value")?.set
        setValue?.call(target, value.slice(0, from) + text + value.slice(to))
        target.setSelectionRange(from + text.length, from + text.length)
        target.dispatchEvent(new Event("input", { bubbles: true }))
      }
      void upload(files, "paste")
    },
    [upload],
  )

  // Wrap user removal so an in-flight upload is aborted before the
  // chip disappears from the store. Without this, a deleted file can
  // still finish uploading server-side.
  const handleRemove = useCallback(
    (id: string) => {
      abortIfPending(storeKey, id)
      removeAttachment(storeKey, id)
    },
    [storeKey, removeAttachment],
  )

  const shareRefused = sessionAttachments.filter((a) => a.status === "error" && a.shareRefused)
  const chips = showChips && sessionAttachments.length > 0 ? (
    <Attachments attachments={sessionAttachments} onRemove={handleRemove} onRetry={handleRetry}
      onCancel={cancel} className={cn("px-2", chipListClassName)} />
  ) : null

  return (
    <div className="flex flex-col gap-2">
      <AttachmentAudienceNotice agentId={agentId} crew={crew} refusedFiles={shareRefused.length}
        onKeepRefused={() => { for (const a of shareRefused) void retry(a.id) }} />
      {chipsBeforeInput && chips}
      <AttachmentDropZone onFiles={handleFiles} onPasteCapture={handlePasteCapture} className="rounded-xl">
        {children}
      </AttachmentDropZone>
      {!chipsBeforeInput && chips}
    </div>
  )
}

export function AttachmentButton({ agentId, sessionId }: { agentId: string; sessionId: string }) {
  const { upload } = useAttachmentUpload(agentId, sessionId)
  return (
    <AttachmentTrigger
      // No `accept` filter — chat attachments can be any file type
      // the agent might want to inspect (logs, screenshots, configs,
      // CSVs, archives). Server enforces size; type is informational.
      onSelect={(files: File[]) => upload(files, "picker")}
    />
  )
}

/**
 * Camera control. Mobile composer only.
 *
 * `capture="environment"` next to `accept="image/*"` is what makes a phone
 * open the rear camera instead of the document picker — without it the
 * composer's only route to a photo is camera app → gallery → file browser,
 * which is three screens for the most obvious thing anyone does from a phone.
 * The attribute is inert on a desktop browser (it falls back to a plain image
 * picker), but the control is still rendered only in the mobile composer:
 * a camera button on a desktop chat is noise, and the mobile composer is the
 * one rendered below the 768px breakpoint.
 *
 * Deliberately not built on AttachmentTrigger: that component
 * (components/ai-elements/attachments.tsx) forwards `accept` and `multiple`
 * but not `capture`, and the whole point of this control is `capture`. The
 * upload itself is NOT duplicated — it is the same useAttachmentUpload the
 * paperclip and the drop zone use, so a photo lands in the same per-session
 * attachment list, with the same size guard and the same abort-on-remove.
 */
export function CameraButton({ agentId, sessionId }: { agentId: string; sessionId: string }) {
  const { upload } = useAttachmentUpload(agentId, sessionId)
  const inputRef = useRef<HTMLInputElement | null>(null)
  return (
    <>
      <input
        ref={inputRef}
        type="file"
        accept="image/*"
        capture="environment"
        multiple
        className="hidden"
        data-testid="camera-input"
        onChange={(e) => {
          const files = Array.from(e.target.files ?? [])
          if (files.length) void upload(files, "camera")
          // Reset so photographing the same thing twice still fires change.
          e.target.value = ""
        }}
      />
      <Button
        type="button"
        variant="ghost"
        size="icon-sm"
        className="h-7 w-7"
        onClick={() => inputRef.current?.click()}
      >
        <Camera className="h-3.5 w-3.5" />
        <span className="sr-only">Take a photo</span>
      </Button>
    </>
  )
}
