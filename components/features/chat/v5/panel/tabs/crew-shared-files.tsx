"use client"

import { useCallback, useEffect, useState } from "react"
import { Download, ExternalLink, Users } from "lucide-react"
import { apiFetch } from "@/lib/api-fetch"
import { useFilesLive } from "@/hooks/use-files-live"
import { Spinner } from "@/components/ui/spinner"
import { artifactsItemHref } from "@/components/features/chat/artifact-context/artifacts-href"
import { formatFileSize } from "./format"

/**
 * Files people shared with the crew from their chats (owner decision
 * 2026-12-08). Named by attachment id only: nothing here says which chat a
 * file came from. A file a Craft application reads opens as the
 * crew's document in it: the person who shared it opens it first, after which every crew member opens the same
 * document (workspace viewers read it).
 */
export interface CrewSharedFile {
  id: string
  filename: string
  content_type: string
  size_bytes: number
  created_at: string
  uploaded_by?: string
  document?: { page_id: string; slug: string; application: string; state: "preparing" | "ready" }
  /** False until the person who shared the file opens it: the others can only download it. */
  can_open?: boolean
}

const OPEN_REFUSAL: Record<string, string> = {
  not_opened: "The person who shared this file has not opened it yet. You can download it meanwhile.",
  preparing: "This document is still being prepared. Try again in a moment.",
  artifact_storage_busy: "Several documents are opening. Try again in a moment.",
  source_changed: "The stored file no longer matches what was shared.",
  unsupported: "This file can't be opened here yet. You can download it.",
  app_off: "The application for this file isn't turned on. You can download it.",
  conversion_failed: "Word couldn't read this file. You can download it.",
}

/** The Craft application a shared file opens in (internal/craftapps/chat_file.go). */
const DOCUMENT_APPS: Record<string, string> = { xlsx: "Sheet", xlsm: "Sheet", docx: "Word", doc: "Word", pdf: "PDF", dxf: "CAD", figcraft: "FigCraft", pptx: "Presentation" }
const documentAppLabel = (name: string) => {
  const extension = name.slice(name.lastIndexOf(".") + 1).toLowerCase()
  return Object.hasOwn(DOCUMENT_APPS, extension) ? DOCUMENT_APPS[extension] : undefined
}
export const opensAsDocument = (name: string) => name.includes(".") && documentAppLabel(name) !== undefined

/** Opens (making it first when needed) the crew's document for a shared file. */
export async function openCrewSharedDocument(workspaceId: string, crewId: string, fileId: string): Promise<{ pageId: string } | { error: string }> {
  const res = await apiFetch(`/api/v1/crews/${encodeURIComponent(crewId)}/shared-files/${encodeURIComponent(fileId)}/document?workspace_id=${encodeURIComponent(workspaceId)}`, { method: "POST" })
  const body: { page_id?: string; code?: string; error?: string; detail?: string } = await res.json().catch(() => ({}))
  if (res.ok && body.page_id) return { pageId: body.page_id }
  return { error: (body.code && OPEN_REFUSAL[body.code]) || (res.status === 403 ? "Only members of this crew can open its files." : "The document could not be opened.") }
}

async function downloadSharedFile(workspaceId: string, crewId: string, file: CrewSharedFile): Promise<void> {
  const res = await apiFetch(`/api/v1/crews/${encodeURIComponent(crewId)}/shared-files/${encodeURIComponent(file.id)}?workspace_id=${encodeURIComponent(workspaceId)}`)
  if (!res.ok) throw new Error("The file could not be downloaded.")
  const url = URL.createObjectURL(await res.blob())
  const a = document.createElement("a")
  a.href = url
  a.download = file.filename
  a.click()
  setTimeout(() => URL.revokeObjectURL(url), 0)
}

export function CrewSharedFiles({ workspaceId, crewId, crewName, navigate, exclude }: {
  workspaceId: string
  crewId: string
  crewName?: string | null
  /**
   * Attachments already listed below under This chat › Attachments (each fact
   * once). Matched by attachment id, so the strip still never says which chat
   * the other files came from.
   */
  exclude?: ReadonlySet<string>
  /** Where an opened document goes; the page by default. */
  navigate?: (href: string) => void
}) {
  const [files, setFiles] = useState<CrewSharedFile[] | null>(null)
  const [busy, setBusy] = useState<string | null>(null)
  const [message, setMessage] = useState<string | null>(null)

  const load = useCallback(async (signal?: AbortSignal) => {
    const res = await apiFetch(`/api/v1/crews/${encodeURIComponent(crewId)}/shared-files?workspace_id=${encodeURIComponent(workspaceId)}`, { signal })
    if (!res.ok) { setFiles([]); return }
    const body: { files?: CrewSharedFile[] } = await res.json()
    setFiles(body.files ?? [])
  }, [crewId, workspaceId])

  // A file attached and shared from any chat shows here without a reload.
  const [nonce, setNonce] = useState(0)
  useFilesLive({ crewId, onChange: useCallback(() => setNonce((n) => n + 1), []) })
  useEffect(() => {
    const controller = new AbortController()
    load(controller.signal).catch(() => { if (!controller.signal.aborted) setFiles((f) => f ?? []) })
    return () => controller.abort()
  }, [load, nonce])

  const shown = exclude?.size ? (files ?? []).filter((f) => !exclude.has(f.id)) : files
  if (!shown || shown.length === 0) return null

  const open = async (file: CrewSharedFile) => {
    setBusy(file.id)
    setMessage(null)
    try {
      const result = file.document?.state === "ready" ? { pageId: file.document.page_id } : await openCrewSharedDocument(workspaceId, crewId, file.id)
      if ("error" in result) { setMessage(result.error); return }
      const href = artifactsItemHref(workspaceId, result.pageId)
      if (navigate) navigate(href)
      else window.location.assign(href)
    } finally {
      setBusy(null)
    }
  }
  const download = async (file: CrewSharedFile) => {
    setMessage(null)
    try { await downloadSharedFile(workspaceId, crewId, file) } catch (e) { setMessage(e instanceof Error ? e.message : String(e)) }
  }

  return (
    <section aria-label="Shared with the crew" data-testid="crew-shared-files" className="mx-1 mb-3">
      <h3 className="mb-1 flex items-center gap-1.5 text-label font-medium text-muted-foreground">
        <Users className="size-3.5" aria-hidden />Shared with {crewName || "the crew"}
      </h3>
      <ul className="space-y-0.5">
        {shown.map((file) => (
          <li key={file.id} className="flex items-center gap-1 rounded-md py-1 pl-1.5 text-body hover:bg-accent">
            <span className="min-w-0 flex-1 truncate" title={file.uploaded_by ? `${file.filename} · ${file.uploaded_by}` : file.filename}>{file.filename}</span>
            <small className="shrink-0 text-micro text-muted-foreground">{formatFileSize(file.size_bytes)}</small>
            {opensAsDocument(file.filename) && file.can_open === false && (
              <small className="shrink-0 text-micro text-muted-foreground" data-testid="crew-shared-not-opened"
                title={`${file.uploaded_by || "The person who shared it"} has not opened it in ${documentAppLabel(file.filename)} yet. You can download it meanwhile.`}>
                Download only
              </small>
            )}
            {opensAsDocument(file.filename) && file.can_open !== false && (
              <button type="button" onClick={() => void open(file)} disabled={busy === file.id} data-testid="crew-shared-open"
                aria-label={`Open ${file.filename}`} title={`Open in ${documentAppLabel(file.filename)} in Artifacts`}
                className="grid size-7 shrink-0 place-items-center rounded-md text-muted-foreground outline-none hover:bg-background hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring coarse:size-[44px]">
                {busy === file.id ? <Spinner className="size-3" /> : <ExternalLink className="size-3.5" aria-hidden />}
              </button>
            )}
            <button type="button" onClick={() => void download(file)} data-testid="crew-shared-download"
              aria-label={`Download ${file.filename}`} title="Download"
              className="mr-1 grid size-7 shrink-0 place-items-center rounded-md text-muted-foreground outline-none hover:bg-background hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring coarse:size-[44px]">
              <Download className="size-3.5" aria-hidden />
            </button>
          </li>
        ))}
      </ul>
      {message && <p role="alert" className="mt-1 text-xs text-muted-foreground">{message}</p>}
    </section>
  )
}
