"use client"
import { useCallback, useId, useState } from "react"
import { FileText } from "lucide-react"
import { Switch } from "@/components/ui/switch"
import { usePage } from "@/hooks/use-pages"
import type { OpenDocument } from "../open-document"

/**
 * "Allow agent edits" for the Craft document open beside the chat from Files
 * (Sheet, Word, CAD, FigCraft, PDF alike). The person's choice is for one
 * message and the version they see: another document, another version (any
 * save) or a sent message starts over, off. On, the message carries
 * `artifact_refs: [{page_id, version}]`, the same consent the Sheet chip sends;
 * the server decides again (the application's craft_agent_tools flag, the
 * person's own private chat, read access, the version).
 */
export function useCraftDocumentConsent({ scope, doc, exclude, blocked = false }: {
  /** Identity of the person, workspace and conversation. */
  scope: string
  doc: OpenDocument | null
  /** A page another chip already offers (the realtime Sheet beside the chat). */
  exclude?: string | null
  blocked?: boolean
}) {
  const pageId = doc?.page_id && doc.page_id !== exclude && doc.version ? doc.page_id : null
  const version = pageId ? String(doc!.version) : undefined
  const key = JSON.stringify([scope, pageId, version, blocked])
  const [choice, setChoice] = useState<{ key: string; on: boolean }>({ key, on: false })
  if (choice.key !== key) setChoice({ key, on: false })
  const on = !blocked && choice.key === key && choice.on && pageId !== null
  const setAllowed = useCallback((value: boolean) => setChoice({ key, on: value }), [key])
  const sent = useCallback(() => setChoice({ key, on: false }), [key])
  const metadata = useCallback((): { artifact_refs: { page_id: string; version: string }[] } | undefined =>
    on && pageId && version ? { artifact_refs: [{ page_id: pageId, version }] } : undefined, [on, pageId, version])
  return { pageId, version, allowed: on, setAllowed, sent, metadata }
}

export function CraftDocumentChip({ workspaceId, pageId, version, allowed, sending, checking, refusal, sentWithConsent, onAllowedChange }: {
  workspaceId: string
  pageId: string
  version: string
  allowed: boolean
  sending: boolean
  checking: boolean
  refusal: string | null
  sentWithConsent: boolean
  onAllowedChange: (allowed: boolean) => void
}) {
  const id = useId()
  const { page, notFound } = usePage(workspaceId, `@${pageId}`)
  if (notFound) return null
  const name = page?.name ?? "Document"
  const sent = sending && sentWithConsent
  return <div role="group" aria-label="Document for this message" data-testid="craft-document-chip"
    className="mx-auto flex w-full max-w-3xl flex-wrap items-center gap-x-3 gap-y-1 px-4 py-1 text-xs">
    <span className="flex min-w-0 flex-1 basis-40 items-center gap-2">
      <FileText className="size-4 shrink-0" aria-hidden />
      <span className="truncate">{name}</span>
      <span className="shrink-0 text-muted-foreground">Version {version}</span>
    </span>
    <span className="flex items-center gap-2">
      <Switch id={`${id}-switch`} size="sm" checked={sent || allowed} disabled={sending || checking || Boolean(refusal)} aria-describedby={`${id}-about`} onCheckedChange={onAllowedChange} />
      <label htmlFor={`${id}-switch`} className="coarse:py-3">Allow agent edits</label>
    </span>
    <p id={`${id}-about`} className="basis-full text-muted-foreground">
      {sent ? "Edit permission was sent with this message only."
        : checking ? "Checking agent access…"
        : refusal ? refusal
        : allowed
        ? "The agent may edit this version for this message only. Naming the file later allows reading only."
        : "The agent can read this document but not change it."}
    </p>
  </div>
}
