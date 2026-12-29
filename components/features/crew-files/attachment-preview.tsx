"use client"
import { useSessionSafe } from "@/hooks/use-auth"
import { useLongWait } from "@/hooks/use-long-wait"

import { useEffect, useMemo, useState } from "react"
import { Download, ExternalLink, Maximize2, Minimize2, X } from "lucide-react"

import { Button } from "@/components/ui/button"
import { apiFetch } from "@/lib/api-fetch"
import { AuthenticatedDownload } from "@/components/features/chat/files/authenticated-download"
import { FilePreview } from "@/components/features/chat/files/file-preview"
import { XlsxPreview } from "@/components/features/chat/artifact/xlsx-preview"
import { XLSX_LIMITS } from "@/components/features/chat/artifact/xlsx-limits"
import { TablePreview } from "@/components/features/chat/artifact/table-preview"
import { chatAttachmentHref, type ChatAttachment } from "@/lib/crew-files/origins"
import { readDocxBlocks, type DocxBlock } from "@/lib/crew-files/docx-text"
import { openCrewSharedDocument } from "@/components/features/chat/v5/panel/tabs/crew-shared-files"
import { artifactsItemHref } from "@/components/features/chat/artifact-context/artifacts-href"
import { useReportOpenDocument } from "@/components/features/chat/artifact-context/open-document"
import { fileKindIcon } from "./file-kind"

/** Past this a chat attachment is downloaded, not previewed. */
export const ATTACHMENT_PREVIEW_LIMIT = 25 * 1024 * 1024

type Kind = "workbook" | "table" | "word" | "binary" | "text" | "none"
export function attachmentPreviewKind(name: string): Kind {
  if (/\.(xlsx|xlsm)$/i.test(name)) return "workbook"
  if (/\.(csv|tsv)$/i.test(name)) return "table"
  if (/\.docx$/i.test(name)) return "word"
  if (/\.(pdf|png|jpe?g|webp|gif)$/i.test(name)) return "binary"
  if (/\.(txt|md|json|ya?ml|log|xml|html?|js|ts|py|go|sql|ini|toml)$/i.test(name)) return "text"
  return "none"
}

/**
 * The one explicit action that makes an Artifacts item from a chat workbook:
 * the crew's Sheet, through the crew shared-document route. Opens it and
 * returns null, or returns why it could not (a file kept in the chat, for one).
 */
export async function openAttachmentAsSheet(workspaceId: string, crewId: string, att: ChatAttachment, navigate: (href: string) => void = href => window.location.assign(href)): Promise<string | null> {
  const result = await openCrewSharedDocument(workspaceId, crewId, att.id).catch(() => ({ error: "The document could not be opened." }))
  if ("pageId" in result) { navigate(artifactsItemHref(workspaceId, result.pageId)); return null }
  return result.error
}

function DocxView({ blocks }: { blocks: DocxBlock[] }) {
  if (!blocks.some(b => b.kind === "table" || b.text.trim())) return <p className="p-4 text-sm text-muted-foreground">This document has no text to show.</p>
  return <article aria-label="Document preview" className="mx-auto max-w-[720px] space-y-2 px-6 py-5 text-sm leading-relaxed">
    {blocks.map((block, i) => block.kind === "table"
      ? <table key={i} className="w-full border-collapse text-xs"><tbody>{block.rows.map((row, r) => <tr key={r}>{row.map((cell, c) => <td key={c} className="border px-2 py-1 align-top">{cell}</td>)}</tr>)}</tbody></table>
      : block.kind === "heading" ? <p key={i} role="heading" aria-level={block.level + 1} className={block.level === 1 ? "pt-2 text-lg font-semibold" : "pt-1 text-base font-semibold"}>{block.text}</p>
      : <p key={i} className="whitespace-pre-wrap">{block.text || " "}</p>)}
  </article>
}

interface ChatAttachmentPreviewProps {
  att: ChatAttachment
  workspaceId: string
  agentId: string
  onClose: () => void
  /** The explicit action that makes the crew's Sheet from a workbook; omitted where it can't be offered. */
  onOpenAsArtifact?: (att: ChatAttachment) => Promise<string | null>
  /** Set where the panel can take the whole width: the preview then gives the way there and back. */
  expanded?: boolean
  onExpandedChange?: (expanded: boolean) => void
  /** Why the file shows here instead of in its Craft application, in one quiet line. */
  notice?: string
  /** Offered beside the notice when opening it in its application can be tried again. */
  onRetry?: () => void
}

/**
 * A chat attachment previewed in the chat (owner decision 2026-12-16): read
 * from the chat's own attachment route, shown here and nowhere else. Nothing
 * is created by opening it; "Open as Sheet in Artifacts" is the one explicit
 * action that makes the crew's document.
 */
export function ChatAttachmentPreview(props: ChatAttachmentPreviewProps) {
  const human = useSessionSafe().data?.user?.id
  const scope = JSON.stringify([human, props.workspaceId, props.agentId, props.att.chatId, props.att.id])
  return <ChatAttachmentPreviewSession key={scope} {...props} />
}

function ChatAttachmentPreviewSession({ att, workspaceId, agentId, onClose, onOpenAsArtifact, notice, onRetry, expanded = false, onExpandedChange }: ChatAttachmentPreviewProps) {
  const href = chatAttachmentHref(workspaceId, agentId, att.chatId, att.id)
  const kind = attachmentPreviewKind(att.filename)
  // P1b: a file read here is still the document beside the chat ("this PDF"), its latest version, read only.
  useReportOpenDocument(att.chatId, { attachment_id: att.id, view: "viewing" }, att.filename)
  const [loaded, setLoaded] = useState<{ href: string; bytes?: Uint8Array<ArrayBuffer>; error?: string } | null>(null)
  const [busy, setBusy] = useState(false)
  const [message, setMessage] = useState<string | null>(null)
  // A workbook is read only up to its window, so it may be larger than other files.
  const tooLarge = att.size > (kind === "workbook" ? XLSX_LIMITS.compressedBytes : ATTACHMENT_PREVIEW_LIMIT)
  useEffect(() => {
    if (kind === "none" || tooLarge) return
    const controller = new AbortController()
    apiFetch(href, { signal: controller.signal })
      .then(async res => {
        if (!res.ok) throw new Error(res.status === 404 ? "This attachment is no longer there, or you can no longer see it." : "This attachment couldn’t be loaded.")
        const bytes = new Uint8Array(await res.arrayBuffer())
        if (!controller.signal.aborted) setLoaded({ href, bytes })
      })
      .catch((error: unknown) => { if (!controller.signal.aborted) setLoaded({ href, error: error instanceof Error ? error.message : String(error) }) })
    return () => controller.abort()
  }, [href, kind, tooLarge])
  const current = loaded?.href === href ? loaded : null
  const showLoading = useLongWait(!current && kind !== "none" && !tooLarge)
  const docx = useMemo(() => {
    if (kind !== "word" || !current?.bytes) return null
    try { return { blocks: readDocxBlocks(current.bytes) } } catch (error) { return { error: error instanceof Error ? error.message : String(error) } }
  }, [kind, current])
  const text = useMemo(() => kind === "text" && current?.bytes ? new TextDecoder().decode(current.bytes) : "", [kind, current])
  const Icon = fileKindIcon(att.filename)

  const openAsArtifact = async () => {
    if (!onOpenAsArtifact) return
    setBusy(true); setMessage(null)
    try { const refusal = await onOpenAsArtifact(att); if (refusal) setMessage(refusal) } finally { setBusy(false) }
  }

  let body: React.ReactNode
  if (tooLarge) body = <p className="p-4 text-center text-xs text-muted-foreground">This file is too large to preview. Use Download to open it.</p>
  else if (kind === "none") body = <p className="p-4 text-center text-xs text-muted-foreground">No preview for this file type. Use Download to open it.</p>
  else if (!current) body = <p role="status" className={showLoading ? "p-4 text-xs text-muted-foreground" : "sr-only"}>Loading…</p>
  else if (current.error || !current.bytes) body = <p role="alert" className="p-4 text-xs text-muted-foreground">{current.error ?? "This attachment couldn’t be loaded."}</p>
  else if (kind === "workbook") body = <XlsxPreview bytes={current.bytes} path={att.filename} />
  else if (kind === "table") body = <TablePreview bytes={current.bytes} path={att.filename} />
  else if (kind === "word") body = docx && "blocks" in docx ? <DocxView blocks={docx.blocks!} /> : <p role="alert" className="p-4 text-xs text-muted-foreground">{docx?.error}</p>
  else if (kind === "binary") body = <FilePreview url={href} name={att.filename} onClose={onClose} showHeader={false} bytes={current.bytes} />
  else body = <pre className="h-full overflow-auto whitespace-pre-wrap break-words p-4 font-mono text-xs">{text}</pre>

  return <div data-testid="chat-attachment-preview" data-kind={kind} className="flex min-h-0 flex-1 flex-col bg-sidebar">
    <header className="flex h-12 shrink-0 items-center gap-2 border-b px-3">
      <Icon className="size-4 shrink-0 text-muted-foreground" aria-hidden />
      <h2 className="min-w-0 flex-1 truncate text-sm font-semibold" title={att.filename}>{att.filename}</h2>
      {kind === "workbook" && onOpenAsArtifact && <Button type="button" size="sm" variant="ghost" disabled={busy} onClick={() => void openAsArtifact()} className="coarse:min-h-[44px]"
        title="Makes the crew’s Sheet from this file. It shows in Artifacts.">
        <ExternalLink className="size-3.5" aria-hidden />Open as Sheet in Artifacts
      </Button>}
      <Button asChild size="sm" variant="ghost" className="coarse:min-h-[44px]">
        <AuthenticatedDownload href={href} download={att.filename}><Download className="size-3.5" aria-hidden />Download</AuthenticatedDownload>
      </Button>
      {onExpandedChange && <Button type="button" size="icon" variant="ghost" aria-pressed={expanded} aria-label={expanded ? "Show chat alongside" : "Expand"} onClick={() => onExpandedChange(!expanded)} className="size-8 coarse:size-[44px]">
        {expanded ? <Minimize2 className="size-4" aria-hidden /> : <Maximize2 className="size-4" aria-hidden />}
      </Button>}
      <Button type="button" size="icon" variant="ghost" aria-label="Close preview" onClick={onClose} className="size-8 coarse:size-[44px]"><X className="size-4" aria-hidden /></Button>
    </header>
    {notice && <p role="status" data-testid="chat-attachment-fallback" className="border-b px-3 py-1.5 text-xs text-muted-foreground">{notice}</p>}
    {notice && onRetry && <div className="border-b px-3 py-1.5"><Button type="button" size="sm" variant="outline" onClick={onRetry} className="coarse:min-h-[44px]">Try again</Button></div>}
    {message && <p role="alert" className="border-b px-3 py-2 text-xs text-muted-foreground">{message}</p>}
    <div className="min-h-0 flex-1 overflow-auto">{body}</div>
  </div>
}
