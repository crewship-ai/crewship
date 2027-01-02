"use client"

import { Share2 } from "lucide-react"
import { Button } from "@/components/ui/button"
import { StatusPill } from "@/components/ui/status-pill"
import type { LibraryItem } from "../library-items"
import { ACCESS_LEVELS_DESC, accessSubjects, accessVia, alsoVia, LEVEL_TONE, lockedReason } from "./access-reason"
import { ACCESS_LEVEL_LABEL, ACCESS_LEVEL_MEANING, entryKey, SharingError, sharingMessage, useAccess, useSharingHuman } from "./sharing-api"
import { unopenedNote } from "./craft-readers"
import { shownLabel } from "./share-controls"

export interface AccessTabProps {
  workspaceId: string
  item: LibraryItem
  /** Missing for a person who may not change who opens it. */
  onShare?: () => void
}

export function AccessTab({ workspaceId, item, onShare }: AccessTabProps) {
  const access = useAccess(workspaceId, item)
  const { humanId } = useSharingHuman()
  const entries = accessSubjects(access.data?.entries ?? [])
  const groups = ACCESS_LEVELS_DESC.map(level => ({ level, entries: entries.filter(({ entry }) => entry.level === level) })).filter(g => g.entries.length > 0)

  return <section aria-label="Access" className="flex min-w-0 flex-col gap-3 p-3">
    <div className="flex items-center gap-2">
      <div className="min-w-0 flex-1">
        <h3 className="text-xs font-semibold">Who can open it</h3>
        {access.data && <p className="text-micro text-muted-foreground">
          {entries.length === 1 ? "1 person or group" : `${entries.length} people and groups`}
          {groups.length > 0 && ` · ${groups.map(g => `${g.entries.length} ${ACCESS_LEVEL_LABEL[g.level]}`).join(", ")}`}
        </p>}
      </div>
      {onShare && <Button type="button" size="sm" variant="secondary" className="h-7 text-xs" onClick={onShare}><Share2 aria-hidden className="size-3.5" />Share…</Button>}
    </div>

    {access.isPending ? <p role="status" className="text-xs text-muted-foreground">Loading access…</p>
      : access.error ? <p role="alert" className="text-xs text-muted-foreground">
        {access.error instanceof SharingError && access.error.status === 403 ? "Only people who can share this artifact see its access list." : sharingMessage(access.error)}
      </p>
      : groups.length === 0 ? <p className="text-xs text-muted-foreground">Nobody else has been given access. Workspace administrators can open it.</p>
      : groups.map(({ level, entries }) => <div key={level} role="group" aria-label={`${ACCESS_LEVEL_LABEL[level]} access`} data-level={level} className="flex flex-col gap-1">
        <div className="flex items-center gap-2">
          <StatusPill tone={LEVEL_TONE[level]} label={ACCESS_LEVEL_LABEL[level]} />
          <span className="text-micro tabular-nums text-muted-foreground">{entries.length}</span>
        </div>
        <p className="text-micro text-muted-foreground-soft">{ACCESS_LEVEL_MEANING[level]}</p>
        <ul className="flex flex-col divide-y">
          {entries.map(({ entry, also }, index) => {
            const locked = lockedReason(entry, item.ownedByMe === true)
            const unopened = unopenedNote(item, { entry, also })
            return <li key={`${entryKey(entry)}:${index}`} className="flex items-baseline gap-2 py-1.5">
              <span className="min-w-0 flex-1 truncate text-xs">{shownLabel(entry, humanId)}</span>
              <span className="shrink-0 text-micro text-muted-foreground">{accessVia(entry)}{entry.via === "folder" && locked ? ` · ${locked}` : ""}{also.length > 0 && <span className="block text-right">{alsoVia(also)}</span>}{unopened && <span className="block text-right text-foreground">{unopened}</span>}</span>
            </li>
          })}
        </ul>
      </div>)}
  </section>
}
