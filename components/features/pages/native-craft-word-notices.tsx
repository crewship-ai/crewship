"use client"
// Notices in the editor host: someone else (a person, or the agent in Word) asks to edit while this
// person edits (lease hand-off), and in Word the file this document was imported from held content it doesn't keep.
import * as React from "react"
import { Bot, TriangleAlert, UserRound } from "lucide-react"
import { Button } from "@/components/ui/button"
import { WORD_HANDOVER, wordDroppedName, wordImportDroppedText, type WordDroppedMarkup } from "@/lib/mooring/craft-agent-word"

export function HandoverBar({ name, kind = "agent", pending, onHandOver, onKeepEditing }: { name: string; kind?: "human" | "agent"; pending: boolean; onHandOver: () => void; onKeepEditing: () => void }) {
  const Icon = kind === "agent" ? Bot : UserRound
  return (
    <div role="alert" data-craft-banner="handover" className="flex flex-wrap items-center gap-2 border-y px-3 py-1.5 text-sm">
      <div className="flex min-w-[min(100%,16rem)] flex-1 items-start gap-2">
        <Icon aria-hidden className="mt-0.5 size-4 shrink-0 text-muted-foreground" />
        <span className="min-w-0 flex-1"><b>{WORD_HANDOVER.wants(name)}</b><small className="block text-muted-foreground">{kind === "agent" ? WORD_HANDOVER.detail : WORD_HANDOVER.detailHuman}</small></span>
      </div>
      <div className="flex flex-wrap gap-2">
        <Button size="sm" disabled={pending} onClick={onHandOver}>{WORD_HANDOVER.handOver}</Button>
        <Button size="sm" variant="outline" disabled={pending} onClick={onKeepEditing}>{WORD_HANDOVER.keepEditing}</Button>
      </div>
    </div>
  )
}

export function WordImportDroppedNotice({ dropped }: { dropped: readonly WordDroppedMarkup[] }) {
  if (dropped.length === 0) return null
  const text = wordImportDroppedText(dropped)
  return (
    <div role="status" data-craft-banner="word-import-dropped" className="flex items-start gap-2 border-y px-3 py-1.5 text-sm">
      <TriangleAlert aria-hidden className="mt-0.5 size-4 shrink-0 text-muted-foreground" />
      <span className="min-w-0 flex-1"><b>{text.title}</b>
        <details className="text-xs text-muted-foreground"><summary className="cursor-pointer">What was left out</summary>
          <p>{text.detail}</p>
          <ul className="list-disc pl-4">{dropped.map(d => <li key={d.part}>{d.part}: {d.namespaces.map(wordDroppedName).join(", ")}</li>)}</ul>
        </details>
      </span>
    </div>
  )
}
