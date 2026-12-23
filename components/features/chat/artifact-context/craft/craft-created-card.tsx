"use client"
import { useEffect, useId } from "react"
import { FileText, Lock } from "lucide-react"
import { ContentPreview } from "@/components/features/artifacts-library/content-preview"
import { Button } from "@/components/ui/button"
import { Skeleton } from "@/components/ui/skeleton"
import { Switch } from "@/components/ui/switch"
import type { TurnPart } from "@/hooks/use-chat"
import { usePage } from "@/hooks/use-pages"
import { craftAgentOutcomeOf } from "@/lib/mooring/craft-agent-tools"
import { artifactsItemHref } from "../artifacts-href"
import { CRAFT_CHAT_CARD } from "../craft-change-card"
import { SheetIcon } from "../sheet/sheet-icon"
import { useSheetPanel } from "../sheet/sheet-panel-context"
import { useSheetAgentAccess } from "../sheet/use-sheet-agent-access"
import { unwrapToolText } from "../projects/tool-result"
import { useSetAgentEdits } from "./use-agent-edits"

const toolName = (p: TurnPart): string => p.activity?.name || (typeof p.metadata?.tool_name === "string" ? p.metadata.tool_name : "") || p.content || ""

/** The page a craft_create step made, or undefined. Only its id is taken from the tool's text. */
export function craftCreatedOfTool(call: TurnPart, result?: TurnPart): string | undefined {
  if (!/(^|__)craft_create$/.test(toolName(call))) return undefined
  const content = result ? result.content : call.activity?.output
  const outcome = content === undefined ? undefined : craftAgentOutcomeOf(unwrapToolText(content).text)
  return outcome?.status === "created" && typeof outcome.page_id === "string" && /^[A-Za-z0-9_-]{1,64}$/.test(outcome.page_id) ? outcome.page_id : undefined
}

const KIND: Record<string, string> = { gridcraft: "Sheet", wordcraft: "Word document", cadcraft: "Drawing", pdfcraft: "PDF", figcraft: "Design", deckcraft: "Presentation" }

/**
 * A document the agent created in this chat: opens it and shows whether the
 * agent may go on changing it. Name, kind and access come from the server for
 * this reader; without access it says only that it is not available.
 */
export function CraftCreatedCard({ pageId, workspaceId, chatId, live }: { pageId: string; workspaceId: string; chatId?: string | null; /** Made in the turn running now. */ live: boolean }) {
  const id = useId()
  const { page, loading, notFound } = usePage(workspaceId, `@${pageId}`)
  const panel = useSheetPanel()
  const access = useSheetAgentAccess(workspaceId, page ? pageId : null, chatId, false)
  const edits = useSetAgentEdits(workspaceId, chatId)
  const sheet = page?.artifactKind === "sheet" || page?.nativeCraftApplication === "gridcraft"
  // A Sheet made in the live turn opens beside the chat, once; a turn read back from history opens nothing.
  useEffect(() => { if (live && sheet && panel) panel.noteChanged(pageId) }, [live, sheet, pageId, panel?.noteChanged]) // eslint-disable-line react-hooks/exhaustive-deps -- once per new Sheet
  if (loading) {
    return <div className={CRAFT_CHAT_CARD} aria-busy="true" aria-label="Loading document" data-testid="craft-created-card">
      <Skeleton className="size-8 rounded-[28%]" />
      <div className="flex min-w-0 flex-1 flex-col gap-1.5"><Skeleton className="h-4 w-40" /><Skeleton className="h-3 w-28" /></div>
    </div>
  }
  if (!page || notFound) {
    return <div className={CRAFT_CHAT_CARD} data-testid="craft-created-card-restricted">
      <span aria-hidden="true" className="flex size-8 shrink-0 items-center justify-center rounded-[28%] border bg-muted text-muted-foreground"><Lock className="size-4" /></span>
      <p className="min-w-0 flex-1 truncate text-sm text-muted-foreground">Not available</p>
    </div>
  }
  const title = page.name || page.slug || "Document"
  const editsOn = access.editsOn
  return <article aria-label={title} data-testid="craft-created-card" className={CRAFT_CHAT_CARD}>
    <ContentPreview workspaceId={workspaceId} pageRef={`@${pageId}`} className="h-14 w-24 shrink-0 rounded-md border"
      fallback={<span className="absolute inset-0 grid place-items-center">{sheet ? <SheetIcon /> : <FileText className="size-5 text-muted-foreground" aria-hidden />}</span>} />
    <div className="grid min-w-0 flex-[1_1_140px] gap-0.5">
      <p className="truncate text-sm font-semibold">{title}</p>
      <p className="text-xs text-muted-foreground">{KIND[page.nativeCraftApplication ?? (sheet ? "gridcraft" : "")] ?? "Document"} · created by the agent</p>
    </div>
    {sheet && panel
      ? <Button type="button" size="xs" variant="secondary" aria-label={`Open ${title}`} aria-pressed={panel.activePageId === pageId} onClick={() => panel.open(pageId)}>Open</Button>
      : <Button asChild size="xs" variant="secondary"><a href={artifactsItemHref(workspaceId, pageId)} aria-label={`Open ${title}`}>Open</a></Button>}
    {editsOn !== undefined && <div className="flex basis-full flex-wrap items-center gap-x-2 text-xs">
      <Switch id={`${id}-edits`} size="sm" checked={editsOn} disabled={edits.saving} aria-describedby={`${id}-about`} onCheckedChange={on => void edits.set(pageId, on)} />
      <label htmlFor={`${id}-edits`} className="coarse:py-3">Allow agent edits</label>
      <span id={`${id}-about`} className="text-muted-foreground">{editsOn ? "The agent may change it in this chat." : "The agent can’t change it."}</span>
    </div>}
    <p role="alert" className="basis-full text-xs text-destructive empty:hidden">{edits.error}</p>
  </article>
}
