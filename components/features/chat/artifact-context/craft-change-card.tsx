"use client"

import { useEffect, useState, type ReactNode } from "react"
import { Button } from "@/components/ui/button"
import { STORAGE_HEADROOM_MESSAGE } from "@/lib/api-error"
import { agentVersionHref } from "@/lib/mooring/version-href"

export const CRAFT_CHAT_CARD = "flex w-full min-w-0 max-w-[520px] flex-wrap items-center gap-2.5 rounded-xl border bg-card py-2 pl-2 pr-2.5"

type Undo = { at: "idle" } | { at: "working" } | { at: "done"; version: string; details: string[]; kept: number; nothing: boolean } | { at: "refused"; text: string }

const UNDO_REFUSED: Record<string, string> = {
  storage_headroom: STORAGE_HEADROOM_MESSAGE,
  busy: "Couldn’t undo. Try again.",
  forbidden: "Undo unavailable.",
  not_found: "Undo unavailable.",
  not_undoable: "Undo unavailable.",
  moved: "Couldn’t undo. Try again.",
  fidelity_loss: "Couldn’t undo safely.",
}

interface CraftChangeCardProps {
  title: string
  testId: string
  icon: ReactNode
  open: ReactNode
  version: string
  baseVersion?: string
  summary: string
  details: string
  historyHref: string
  operationId?: string
  undoable?: boolean
  /** The authorized receipt for this exact operation, with no editor required. */
  readUndo(operationId: string, signal: AbortSignal): Promise<Response>
  /** The application's Undo path, which settles the open editor when needed. */
  sendUndo(operationId: string): Promise<Response | "no_editor" | "not_editing">
  /** Only the application adapter interprets locations of the cells kept by Undo. */
  skippedDetails?(value: unknown): string[]
  onUndone(version: string): void
}

function undoOutcome(fields: Record<string, unknown>, skippedDetails?: CraftChangeCardProps["skippedDetails"]): Extract<Undo, { at: "done" }> | undefined {
  const value = fields.version
  const version = typeof value === "number" && Number.isSafeInteger(value) && value > 0 ? String(value)
    : typeof value === "string" && /^[1-9][0-9]*$/.test(value) ? value : undefined
  if (!version) return undefined
  const details = skippedDetails?.(fields.skipped) ?? []
  const kept = typeof fields.skipped === "number" && Number.isSafeInteger(fields.skipped) && fields.skipped >= 0 ? fields.skipped : details.length
  // The server also leaves a cell when it cannot tell whether it changed later, so the card says only
  // what happened to the cells. An answer without restored says nothing about it.
  return { at: "done", version, details, kept, nothing: fields.restored === 0 }
}

async function undoFields(response: Response): Promise<Record<string, unknown>> {
  const body: unknown = await response.json().catch(() => null)
  return body && typeof body === "object" ? body as Record<string, unknown> : {}
}

export function CraftChangeCard({ title, testId, icon, open, version, baseVersion, summary, details, historyHref, operationId, undoable, readUndo, sendUndo, skippedDetails, onUndone }: CraftChangeCardProps) {
  const [undo, setUndo] = useState<Undo>({ at: "idle" })
  useEffect(() => {
    if (!operationId || !undoable) return
    const controller = new AbortController()
    const { signal } = controller
    void (async () => {
      try {
        const receipt = await readUndo(operationId, signal)
        if (!receipt.ok) return
        const outcome = undoOutcome(await undoFields(receipt), skippedDetails)
        if (outcome && !signal.aborted) {
          setUndo(current => current.at === "idle" || current.at === "refused" ? outcome : current)
        }
      } catch {
        // An unavailable receipt leaves the server-checked Undo action available.
      }
    })()
    return () => controller.abort()
  }, [operationId, readUndo, skippedDetails, undoable])

  const run = async () => {
    if (!operationId || undo.at === "working") return
    setUndo({ at: "working" })
    try {
      const response = await sendUndo(operationId)
      if (response === "no_editor" || response === "not_editing") {
        setUndo({ at: "refused", text: "Undo unavailable." })
        return
      }
      const fields = await undoFields(response)
      const outcome = response.ok && undoOutcome(fields, skippedDetails)
      if (outcome) {
        setUndo(outcome)
        onUndone(outcome.version)
        return
      }
      const code = typeof fields.code === "string" ? fields.code : ""
      setUndo({ at: "refused", text: UNDO_REFUSED[response.status === 403 ? "forbidden" : response.status === 404 ? "not_found" : code] ?? "Couldn’t undo. Try again." })
    } catch {
      setUndo({ at: "refused", text: "Couldn’t undo. Try again." })
    }
  }

  return <article aria-label={title} data-testid={testId} className={CRAFT_CHAT_CARD}>
    {icon}
    <p className="min-w-0 flex-[1_1_180px] text-sm">Updated <b className="font-semibold">{title}</b> · {summary}</p>
    {open}
    <details className="basis-full text-xs text-muted-foreground"><summary>Details</summary>Version {version}{details}</details>
    {operationId && undoable && undo.at !== "done" && <Button type="button" size="xs" variant="outline" disabled={undo.at === "working"} onClick={() => void run()}>Undo</Button>}
    {operationId && undoable === false && <p className="basis-full text-xs text-muted-foreground">
      Undo unavailable ·{" "}
      <a className="underline underline-offset-2" href={baseVersion ? agentVersionHref(historyHref, baseVersion) : historyHref}>Version history</a>.
    </p>}
    <div role="status" className="basis-full text-xs text-muted-foreground empty:hidden">
      {undo.at === "done" ? (undo.kept === 0 && !undo.nothing ? "Undone"
        : <>{undo.nothing ? "Nothing was undone. The cells were left unchanged." : <>Undone · {undo.kept === 1 ? "1 cell was left unchanged." : `${undo.kept.toLocaleString()} cells were left unchanged.`}</>}
          {undo.details.length > 0 && <details><summary>Details</summary>{undo.details.slice(0, 20).join(", ")}{undo.details.length > 20 ? ", …" : ""}</details>}{" "}
          <a className="underline underline-offset-2" href={historyHref}>Version history</a></>)
        : undo.at === "refused" ? undo.text : ""}
    </div>
  </article>
}
