"use client"
import { useLongWait } from "@/hooks/use-long-wait"
import { useCallback, useEffect, useState } from "react"
import { apiFetch } from "@/lib/api-fetch"
import { createNativeDocumentClient } from "@/lib/mooring/native-document-client"
import { requestSheetUndo } from "@/lib/mooring/native-undo"
import { Lock } from "lucide-react"
import { SheetIcon } from "./sheet-icon"
import { ContentPreview } from "@/components/features/artifacts-library/content-preview"
import { Button } from "@/components/ui/button"
import { Skeleton } from "@/components/ui/skeleton"
import { usePage } from "@/hooks/use-pages"
import { artifactsItemHref } from "../artifacts-href"
import { CRAFT_CHAT_CARD, CraftChangeCard } from "../craft-change-card"
import { useArtifactViewer } from "../projects/artifact-viewer-context"
import { useSheetCardsWorkspace, useSheetPanel, useSheetPick } from "./sheet-panel-context"
import { publishAgentVersion, subscribeAgentVersions } from "@/lib/mooring/native-agent-version"
import { SHEET_REFUSAL_TEXT, type SheetApplyActivity } from "./sheet-tool-result"

/**
 * Chat card for a Sheet the agent changed. Name, kind and access come from the
 * server for this reader; the tool text only names the Sheet. Without access,
 * or once the Sheet is gone, it says only that it is not available.
 */
export function SheetChatCard({ activity, turnStreaming }: { activity: SheetApplyActivity; turnStreaming: boolean }) {
  const viewer = useArtifactViewer()
  const cards = useSheetCardsWorkspace()
  const workspaceId = cards ?? viewer?.workspaceId
  const reference = activity.slug ?? activity.pageId
  const { page, loading, notFound } = usePage(workspaceId, reference)
  const showLoading = useLongWait(loading)
  const panel = useSheetPanel()
  const pick = useSheetPick()
  // Opens beside the chat the first time the agent changes this Sheet in the
  // live turn. A turn read back from history never opens anything.
  const shown = Boolean(page && (page.artifactKind === "sheet" || page.nativeCraftApplication === "gridcraft"))
  const live = turnStreaming && activity.state === "done" && shown
  // The open editor of this Sheet shows the agent's version (once per version; the host ignores any it already has).
  const savedVersion = activity.saved?.version
  useEffect(() => { if (page && shown && activity.state === "done" && activity.saved) publishAgentVersion({ pageId: page.id, ...activity.saved }) }, [page?.id, savedVersion]) // eslint-disable-line react-hooks/exhaustive-deps -- once per saved version
  useEffect(() => { if (live && page && panel) panel.noteChanged(page.id) }, [live, page?.id, panel?.noteChanged]) // eslint-disable-line react-hooks/exhaustive-deps -- once per Sheet becoming live
  if (!workspaceId) return null
  if (activity.reason === "engine_failed" || (activity.state === "running" && !turnStreaming)) {
    return <p role="status" data-testid="sheet-update-unconfirmed" className="max-w-[520px] px-1 text-sm text-muted-foreground">The Sheet update wasn’t confirmed.</p>
  }
  if (activity.state === "failed") {
    // The message did not let the agent change the Sheet: a plain line on how to allow it, never a second Sheet chip.
    if (activity.reason === "not_attached") return <p role="status" data-testid="sheet-refusal" className="max-w-[520px] px-1 text-xs text-muted-foreground">Allow edits in your next message.</p>
    if (activity.kept) return <SheetKeptCells kept={activity.kept} total={activity.keptCells ?? activity.kept.length} />
    // Say why only when the server gave a reason from its list; otherwise the step shows its own error.
    return activity.reason
      ? <div role="status" data-testid="sheet-refusal" className="max-w-[520px] rounded-xl border bg-muted/30 px-3 py-2 text-xs text-muted-foreground">
        Couldn’t update the Sheet.{activity.reason === "fidelity_loss" && " Nothing was saved."}
        <details>
          <summary>Details</summary>
          {SHEET_REFUSAL_TEXT[activity.reason]}
          {activity.refusalDetails && activity.refusalDetails.length > 0 && <ul className="ml-4 list-disc">
            {activity.refusalDetails.map((part, index) => <li key={index}>{part.label} ({part.count})</li>)}
          </ul>}
        </details>
      </div>
      : null
  }
  if (activity.state === "running") {
    return <div className={CRAFT_CHAT_CARD} aria-busy="true" aria-label="Changing the Sheet" data-testid="sheet-chat-card">
      <Skeleton className="size-8 rounded-[28%]" />
      <div className="flex min-w-0 flex-1 flex-col gap-1.5"><Skeleton className="h-4 w-40" /><Skeleton className="h-3 w-28" /></div>
    </div>
  }
  if (loading) {
    return <div className={CRAFT_CHAT_CARD} aria-busy="true" aria-label="Loading Sheet" data-testid="sheet-chat-card">
      <div className={showLoading ? "contents" : "contents invisible"}>
        <Skeleton className="size-8 rounded-[28%]" />
        <div className="flex min-w-0 flex-1 flex-col gap-1.5"><Skeleton className="h-4 w-40" /><Skeleton className="h-3 w-28" /></div>
      </div>
    </div>
  }
  if (!page || notFound || (page.artifactKind !== "sheet" && page.nativeCraftApplication !== "gridcraft")) {
    // No name: the reader may not learn what the item is called.
    return <div className={CRAFT_CHAT_CARD} data-testid="sheet-chat-card-restricted">
      <span aria-hidden="true" className="flex size-8 shrink-0 items-center justify-center rounded-[28%] border bg-muted text-muted-foreground"><Lock className="size-4" /></span>
      <p className="min-w-0 flex-1 truncate text-sm text-muted-foreground">Not available</p>
    </div>
  }
  const title = page.name || page.slug || "Sheet"
  const version = activity.saved?.version
  if (activity.summary && version) return <SheetChangeCard key={JSON.stringify([workspaceId, page.id, activity.operationId, version])} workspaceId={workspaceId} pageId={page.id} title={title} version={version} activity={activity} />
  return <article aria-label={title} data-testid="sheet-chat-card" className={CRAFT_CHAT_CARD}>
    <SheetThumb workspaceId={workspaceId} pageId={page.id} />
    <div className="grid min-w-0 flex-[1_1_140px] gap-0.5">
      <p className="truncate text-sm font-semibold">{title}</p>
      <p className="text-xs text-muted-foreground">Sheet · changed by the agent</p>
    </div>
    {panel
      ? <Button type="button" size="xs" variant="secondary" aria-label={`Open ${title}`} aria-pressed={panel.activePageId === page.id} aria-busy={panel.openingPageId === page.id || undefined} onClick={() => panel.open(page.id)}>{panel.openingPageId === page.id ? "Opening…" : "Open"}</Button>
      : <Button asChild size="xs" variant="secondary">
        <a href={artifactsItemHref(workspaceId, page.id)} aria-label={`Open ${title}`}>Open</a>
      </Button>}
    {!panel && pick && <Button type="button" size="xs" variant="outline" className="coarse:min-h-[44px]" aria-label={`Use ${title} with the next message`} aria-pressed={pick.chosenPageId === page.id} onClick={() => pick.choose(page.id)}>Use</Button>}
  </article>
}

const KEPT_SHOWN = 5

/** The person was first: their values stay, and what the agent wanted is still readable here. */
function SheetKeptCells({ kept, total }: { kept: NonNullable<SheetApplyActivity["kept"]>; total: number }) {
  const more = total - Math.min(kept.length, KEPT_SHOWN)
  return <div role="status" data-testid="sheet-refusal" className="max-w-[520px] rounded-xl border bg-muted/30 px-3 py-2 text-xs text-muted-foreground">
    <p>{SHEET_REFUSAL_TEXT.cells_changed}</p>
    <p className="mt-1">In the cells you changed, the agent wanted to write:</p>
    <ul className="ml-4 list-disc">
      {kept.slice(0, KEPT_SHOWN).map(({ cell, wanted }) => <li key={cell} className="break-words">{cell}: {wanted ?? "see the agent's step"}</li>)}
      {more > 0 && <li>{more} more {more === 1 ? "cell" : "cells"}</li>}
    </ul>
  </div>
}

/** The Sheet's first cells, or its icon in a frame of the same size, so the card never moves. */
function SheetThumb({ workspaceId, pageId, version }: { workspaceId: string; pageId: string; version?: string }) {
  // Every card of this Sheet shows its current cells, so a later change refreshes the earlier ones too.
  const [latest, setLatest] = useState(version)
  useEffect(() => subscribeAgentVersions(pageId, event => setLatest(shown => shown && BigInt(shown) >= BigInt(event.version) ? shown : event.version)), [pageId])
  return <ContentPreview workspaceId={workspaceId} pageRef={`@${pageId}`} revision={latest} className="h-14 w-24 shrink-0 rounded-md border"
    fallback={<span className="absolute inset-0 grid place-items-center"><SheetIcon /></span>} />
}

function skippedCells(value: unknown): string[] {
  if (!Array.isArray(value)) return []
  return value.flatMap(cell => cell && typeof cell === "object" && typeof cell.sheet === "string" &&
    typeof cell.cell === "string" && /^\$?[A-Z]{1,3}\$?[1-9][0-9]{0,6}$/.test(cell.cell)
    ? [`'${cell.sheet.replace(/'/g, "''")}'!${cell.cell}`] : [])
}

function SheetChangeCard({ workspaceId, pageId, title, version, activity }: { workspaceId: string; pageId: string; title: string; version: string; activity: SheetApplyActivity }) {
  const panel = useSheetPanel()
  const summary = activity.summary!
  const count = `${summary.cellsChanged.toLocaleString()} ${summary.cellsChanged === 1 ? "cell" : "cells"}`
  const where = summary.ranges.length > 0
    ? ` in ${summary.ranges.slice(0, 3).join(", ")}${summary.ranges.length > 3 ? ` and ${summary.ranges.length - 3} more` : ""}`
    : summary.sheets.length === 0 ? "" : ` on ${summary.sheets.length === 1 ? "sheet" : "sheets"} ${summary.sheets.join(", ")}`
  const history = artifactsItemHref(workspaceId, pageId)
  const readUndo = useCallback((operationId: string, signal: AbortSignal) => {
    const query = new URLSearchParams({ workspace_id: workspaceId, operation_id: operationId })
    const page = encodeURIComponent("@" + pageId)
    return apiFetch(`/api/v1/pages/${page}/craft/document/undo?${query}`, { cache: "no-store", signal })
  }, [workspaceId, pageId])
  const sendUndo = async (operationId: string) => {
    // An open editor settles its local writes before submitting an undo.
    const answer = await requestSheetUndo(pageId, operationId)
    if (answer !== "no_editor") return answer
    if (panel?.chatId) {
      const client = createNativeDocumentClient({ workspaceId, pageId, chatId: panel.chatId })
      const signal = AbortSignal.timeout(30_000)
      try {
        const { realtime } = await client.open(signal)
        if (realtime?.canWrite && realtime.generation) return await client.undo(operationId, realtime.generation, signal)
      } finally {
        client.close()
      }
    }
    panel?.open(pageId)
    return answer
  }
  const open = panel
    ? <Button type="button" size="xs" variant="outline" aria-busy={panel.openingPageId === pageId || undefined} onClick={() => panel.open(pageId)}>{panel.openingPageId === pageId ? "Opening…" : "Open"}</Button>
    : <Button asChild size="xs" variant="outline"><a href={history}>Open</a></Button>
  return <CraftChangeCard title={title} icon={<SheetThumb workspaceId={workspaceId} pageId={pageId} version={version} />} testId="sheet-chat-card" open={open}
    version={version} baseVersion={activity.baseVersion} summary={count} details={where} historyHref={history}
    operationId={activity.operationId} undoable={activity.undoable} readUndo={readUndo} sendUndo={sendUndo}
    skippedDetails={skippedCells} onUndone={version => publishAgentVersion({ pageId, version })} />
}
