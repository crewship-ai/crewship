"use client"

import { FileText } from "lucide-react"
import type { DocumentChatResult } from "@/hooks/use-document-chat-results"
import { cn } from "@/lib/utils"
import type { V5CardContext } from "./types"

/**
 * K6 · a document the agent made in this chat (Harbor 4 `.gx-card`). The
 * saved card is built ONLY from the server's verified saved-documents list
 * (`useDocumentChatResults`), never from model text or tool output; while the
 * agent's `doc_create` call is still running the card says "Drafting…".
 * Sheets keep their own existing card (SheetChatCard via ArtifactToolCard).
 */
/**
 * The card's thumbnail (reference 09): a small page drawn from tokens, cut by
 * the card's bottom edge, with content lines while saved and a pulse while
 * drafting. Decorative: the title and meta carry the meaning.
 */
export function V5ResultThumb({ drafting = false }: { drafting?: boolean }) {
  return (
    <span aria-hidden="true" data-testid="v5-result-thumb"
      className="relative -mb-5 ml-auto flex h-16 w-14 shrink-0 rotate-3 flex-col gap-1 self-end rounded-md border border-border bg-muted/60 p-1.5 shadow-sm">
      {[100, 80, 92, 64, 86].map((width, i) => (
        <span key={i} className={cn("h-1 rounded-full bg-muted-foreground/30", drafting && "motion-safe:animate-pulse")} style={{ width: `${width}%` }} />
      ))}
    </span>
  )
}

export function V5ResultCard({ title, version, madeBy, drafting, onOpen }: {
  title: string
  version?: number
  madeBy?: string
  drafting?: boolean
  onOpen?: (opener: HTMLElement) => void
}) {
  const meta = drafting ? "Drafting…" : ["Document", version ? `Version ${version}` : null, madeBy ? `made by ${madeBy}` : null].filter(Boolean).join(" · ")
  const body = <>
    <span aria-hidden="true" className="flex size-9 shrink-0 items-center justify-center rounded-lg bg-muted text-muted-foreground [&_svg]:size-4"><FileText /></span>
    <span className="flex min-w-0 flex-col text-left">
      <span className="truncate font-semibold text-foreground">{title || "Untitled document"}</span>
      <span className={cn("text-label text-muted-foreground", drafting && "motion-safe:animate-pulse")}>{meta}</span>
    </span>
    <V5ResultThumb drafting={drafting} />
  </>
  const frame = "my-1.5 flex w-full max-w-[520px] items-center gap-3 overflow-hidden rounded-xl border border-border bg-background px-3.5 py-3 text-sm"
  if (drafting || !onOpen) return <div role="group" aria-label="Document" aria-busy={drafting || undefined} data-testid="v5-result-card" data-state={drafting ? "drafting" : "saved"} className={frame}>{body}</div>
  return <button type="button" data-testid="v5-result-card" data-state="saved" aria-label={`Open ${title || "document"}`}
    onClick={event => onOpen(event.currentTarget)}
    className={cn(frame, "outline-none hover:bg-accent focus-visible:ring-2 focus-visible:ring-ring coarse:min-h-[44px]")}>{body}</button>
}

export function V5DocumentResultCard({ result, ctx }: { result: DocumentChatResult; ctx: V5CardContext }) {
  const open = ctx.onOpenDocument
  return <V5ResultCard title={result.title} version={result.revision} madeBy={result.agent_name || ctx.agentName}
    onOpen={open ? opener => open({ workspaceId: ctx.workspaceId, pageId: result.page_id, type: "document", mode: "latest" }, opener) : undefined} />
}
