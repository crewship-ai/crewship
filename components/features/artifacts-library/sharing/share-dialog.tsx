"use client"

import { useState } from "react"
import { Lock, Share2 } from "lucide-react"
import { Button } from "@/components/ui/button"
import {
  CreateSurface, CreateSurfaceBody, CreateSurfaceFooter, CreateSurfaceHeader,
} from "@/components/layout/create-surface"
import { StatusPill } from "@/components/ui/status-pill"
import { useIssuePeople } from "@/hooks/use-issue-people"
import { kindOf } from "../kinds"
import { opensAsProject, type LibraryItem } from "../library-items"
import { accessSubjects, accessVia, AGENT_LEVELS_DESC, alsoVia, LEVEL_TONE, LEVELS_DESC, lockedReason } from "./access-reason"
import {
  ACCESS_LEVEL_LABEL, entryKey, SHARE_LEVEL_LABEL, SHARE_LEVEL_MEANING, useAccess, useSharingHuman, useSharingMutation,
  type AccessEntry, type AccessLevel, type ShareInput, type ShareLevel, sharingMessage } from "./sharing-api"
import { ShareClients, useClientPeople } from "./clients/share-clients"
import { usePublicLink } from "./clients/public-link"
import { shownLabel } from "./share-controls"
import { editOnlyReason, opensOnlyWithEdit, publishedNote, unopenedNote } from "./craft-readers"
import { useShareFiles } from "./share-files"
import { ShareAddress } from "./share-address"
import { ShareContentAccess } from "./share-content-access"
import { ShareVersion, type ShareVersionState } from "./share-version"

const SELECT = "h-8 rounded-md border bg-transparent px-2 text-xs disabled:opacity-50"
const EVERYONE = "workspace:"

export interface ShareDialogProps {
  workspaceId: string
  item: LibraryItem
  open: boolean
  onOpenChange: (open: boolean) => void
  /** An open project's versions: the dialog then also says which one readers see and can give them a newer one. */
  versions?: ShareVersionState
  /** The latest version of an open Word or Sheet, so the dialog can say that readers see an older one. */
  latest?: number
}

/** The kit's form surface (dialogs-through-kit guard): each change saves as it is made, so the footer only closes. */
export function ShareDialog({ workspaceId, item: listed, open, onOpenChange, versions, latest }: ShareDialogProps) {
  // A new session or item starts a new form: nothing typed or read for the previous one carries over.
  const { humanId } = useSharingHuman()
  // The open project knows its shared version sooner than the library's list does.
  const item = versions ? { ...listed, sharedVersion: versions.shared || null } : listed
  const app = item.projectBacked && kindOf(item).kind === "app"
  const slug = item.pageId ? `@${item.pageId}` : item.slug
  const clients = useClientPeople(workspaceId, slug, open && app).data?.clients?.some(client => client.state !== "revoked") === true
  const anyone = usePublicLink(workspaceId, slug, open && app).data?.state === "on"
  // Slides and Designs are read in their shared version too.
  const pinned = item.projectBacked && !app && !versions
  const published = publishedNote(item, latest)
  const close = () => onOpenChange(false)
  return <CreateSurface open={open} onOpenChange={onOpenChange} size="md" restoreOpenerFocus>
    <CreateSurfaceHeader icon={Share2} title={`Share “${item.name}”`} description="Choose who in this workspace can open it, and how." onClose={close} />
    <CreateSurfaceBody>
      {open && versions && <ShareVersion workspaceId={workspaceId} slug={item.pageId ? `@${item.pageId}` : item.slug} versions={versions} />}
      {open && app && <ShareAddress key={item.pageId ?? item.slug} workspaceId={workspaceId} slug={item.pageId ? `@${item.pageId}` : item.slug} />}
      {open && app && <p className="mb-3 text-xs text-muted-foreground">
        {!versions && <>{item.sharedVersion ? `Readers see only the shared version (v${item.sharedVersion}).` : "The owner must share a version before readers can open it."}{" "}</>}
        {item.private ? "Guests can’t access private apps." : "For guest access, select the guest by name and choose Read. Guests see a static view: an app’s own code doesn’t run for them."}
      </p>}
      {open && pinned && <p className="mb-3 text-xs text-muted-foreground">
        {item.sharedVersion ? `Readers see only the shared version (v${item.sharedVersion}).`
          : `No version is shared yet, so readers can’t open it. ${item.ownedByMe ? "Share one in Version history." : "Its owner must share one first."}`}
      </p>}
      {open && published && <p data-share-published className="mb-3 text-xs text-muted-foreground">{published}</p>}
      {open && <ShareBody key={`${humanId ?? ""}:${workspaceId}:${item.slug}`} workspaceId={workspaceId} item={item} />}
      {open && app && <ShareClients key={`clients:${slug}`} workspaceId={workspaceId} slug={slug} shared={item.sharedVersion ?? 0} privateApp={item.private} mine={item.ownerLabel === "You"} />}
      {open && app && <ShareContentAccess key={`content:${item.pageId ?? item.slug}`} workspaceId={workspaceId} slug={item.pageId ? `@${item.pageId}` : item.slug} />}
    </CreateSurfaceBody>
    <CreateSurfaceFooter hint={null} lead={<p className="mr-auto text-micro text-muted-foreground-soft">{anyone ? "Public. Anyone with the link can see this App." : clients ? "People in this workspace, and clients with their own link." : app ? "Workspace only. A link alone doesn’t grant access." : "Only people in this workspace. No public links."}</p>} onCancel={close} cancelLabel="Done" />
  </CreateSurface>
}

type RowChange = { entry: AccessEntry; level: AccessLevel | null }

function ShareBody({ workspaceId, item }: { workspaceId: string; item: LibraryItem }) {
  const { humanId } = useSharingHuman()
  const { people } = useIssuePeople(workspaceId)
  const access = useAccess(workspaceId, item)
  const [subject, setSubject] = useState("")
  const [level, setLevel] = useState<ShareLevel>(opensOnlyWithEdit(item) ? "write" : "read")
  // Levels that would not open the artifact are not offered; one given earlier stays on its row.
  const offered = (held?: AccessLevel) => LEVELS_DESC.filter(l => !opensOnlyWithEdit(item) || l === "write" || l === held)
  const editOnly = editOnlyReason(item)
  const add = useSharingMutation<ShareInput, void>(workspaceId, (api, input) => api.share(item, input), item.slug)
  const change = useSharingMutation<RowChange, void>(workspaceId, (api, { entry, level }) => level
    ? api.share(item, { subjectType: entry.subjectType, subjectId: entry.subjectId, label: entry.label, level })
    : api.revoke(item, entry.subjectType, entry.subjectId), item.slug)

  // Access opens the shared version, with the files attached to it. Asked only for a chosen person: an administrator's read is audited.
  const files = useShareFiles(workspaceId, item.pageId ? `@${item.pageId}` : item.slug, subject && opensAsProject(item) ? item.sharedVersion : null)

  const entries = accessSubjects(access.data ?? [])
  const busyKey = change.isPending && change.variables ? entryKey(change.variables.entry) : null

  const submit = () => {
    if (!subject || add.isPending || !files.ready) return
    const person = people.find(p => `user:${p.id}` === subject)
    const input: ShareInput = subject === EVERYONE
      ? { subjectType: "workspace", subjectId: "", label: "Everyone in this workspace", level }
      : { subjectType: "user", subjectId: person?.id ?? subject.slice(5), label: person?.name ?? subject.slice(5), level }
    add.mutate(input, { onSuccess: () => setSubject("") })
  }

  return <div className="flex min-w-0 flex-col gap-4">
    <form className="flex flex-col gap-1.5" onSubmit={e => { e.preventDefault(); submit() }}>
      <div className="flex flex-wrap items-center gap-2">
        <select aria-label="Share with" className={`${SELECT} min-w-0 flex-1`} value={subject} disabled={add.isPending} onChange={e => setSubject(e.target.value)}>
          <option value="">Add a person…</option>
          <option value={EVERYONE}>Everyone in this workspace</option>
          {people.filter(p => p.id !== humanId).map(p => <option key={p.id} value={`user:${p.id}`}>{p.name}</option>)}
        </select>
        <select aria-label="Level" className={SELECT} value={level} disabled={add.isPending} onChange={e => setLevel(e.target.value as ShareLevel)}>
          {offered().map(l => <option key={l} value={l}>{SHARE_LEVEL_LABEL[l]}</option>)}
        </select>
        <Button type="submit" size="sm" className="h-8 text-xs" disabled={!subject || add.isPending || !files.ready}>{add.isPending ? "Sharing…" : "Share"}</Button>
      </div>
      <p className="text-micro text-muted-foreground">{SHARE_LEVEL_LABEL[level]}: {SHARE_LEVEL_MEANING[level]}</p>
      {editOnly && <p className="text-xs text-foreground">{editOnly}</p>}
      {files.notice}
      {add.error && <p role="alert" className="text-xs text-destructive">{sharingMessage(add.error)}</p>}
    </form>

    <section aria-label="People with access" className="flex flex-col gap-1">
      <h3 className="text-xs font-semibold text-muted-foreground">Who has access</h3>
      {item.private && <p className="flex items-center gap-1.5 text-micro text-muted-foreground"><Lock aria-hidden className="size-3" />Personal: admins can open it, and every open is logged.</p>}
      {access.isPending ? <p role="status" className="text-xs text-muted-foreground">Loading access…</p>
        : access.error ? <p role="alert" className="text-xs text-destructive">{sharingMessage(access.error)}</p>
        : entries.length === 0 ? <p className="text-xs text-muted-foreground">Nobody yet.</p>
        : <ul className="flex flex-col divide-y">
          {entries.map(({ entry, also, grant }, index) => {
            const key = entryKey(entry)
            const locked = lockedReason(entry, item.ownedByMe === true)
            const rowLevels: readonly AccessLevel[] = entry.subjectType === "agent" ? AGENT_LEVELS_DESC : offered(entry.level)
            const unopened = unopenedNote(item, { entry, also })
            const busy = busyKey === key
            const more = alsoVia(also)
            // A direct grant under a stronger way in: it changes nothing now, and can still be taken back.
            const under = grant && grant !== entry && !lockedReason(grant, item.ownedByMe === true) ? grant : null
            return <li key={entry.subjectId === "withheld" ? `${key}:${index}` : key} data-entry={key} aria-busy={busy || undefined} className="flex flex-wrap items-center gap-2 py-2">
              <div className="min-w-0 flex-1">
                <p className="truncate text-xs font-medium">{shownLabel(entry, humanId)}</p>
                <p className="text-micro text-muted-foreground">{accessVia(entry)}{locked && entry.via !== "owner" ? ` · ${locked}` : ""}</p>
                {more && <p className="text-micro text-muted-foreground">{more}</p>}
                {unopened && <p className="text-micro text-foreground">{unopened}</p>}
              </div>
              {locked ? <span title={locked} className="flex items-center gap-1.5">
                <Lock aria-hidden className="size-3 text-muted-foreground" />
                <StatusPill tone={LEVEL_TONE[entry.level]} label={ACCESS_LEVEL_LABEL[entry.level]} />
                {under && <Button type="button" size="sm" variant="ghost" className="h-8 text-xs coarse:min-h-[44px]" aria-label={`Remove direct access for ${entry.label}`} disabled={change.isPending}
                  onClick={() => change.mutate({ entry: under, level: null })}>{busy && change.variables?.level === null ? "Removing…" : "Remove direct access"}</Button>}
              </span> : <>
                <select aria-label={`Level for ${entry.label}`} className={SELECT} value={busy && change.variables?.level ? change.variables.level : entry.level} disabled={change.isPending}
                  onChange={e => change.mutate({ entry, level: e.target.value as AccessLevel })}>
                  {rowLevels.map(l => <option key={l} value={l}>{ACCESS_LEVEL_LABEL[l]}</option>)}
                </select>
                <Button type="button" size="sm" variant="ghost" className="h-8 text-xs" aria-label={`Remove ${entry.label}`} disabled={change.isPending}
                  onClick={() => change.mutate({ entry, level: null })}>{busy && change.variables?.level === null ? "Removing…" : "Remove"}</Button>
              </>}
            </li>
          })}
        </ul>}
      {change.error && <p role="alert" className="text-xs text-destructive">{sharingMessage(change.error)}</p>}
    </section>
  </div>
}
