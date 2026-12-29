"use client"

import { useState } from "react"
import { useQueryClient } from "@tanstack/react-query"
import { Lock, Share2 } from "lucide-react"
import { Button } from "@/components/ui/button"
import {
  CreateSurface, CreateSurfaceBody, CreateSurfaceFooter, CreateSurfaceHeader,
} from "@/components/layout/create-surface"
import { StatusPill } from "@/components/ui/status-pill"
import { useIssuePeople } from "@/hooks/use-issue-people"
import { useWorkspaceAgentDirectory } from "@/hooks/use-workspace-agent-directory"
import { sheetAgentAccessKey } from "@/components/features/chat/artifact-context/sheet/use-sheet-agent-access"
import { kindOf } from "../kinds"
import { opensAsProject, type LibraryItem } from "../library-items"
import { accessSubjects, accessVia, AGENT_LEVELS_DESC, alsoVia, LEVEL_TONE, LEVELS_DESC, lockedReason } from "./access-reason"
import {
  ACCESS_LEVEL_LABEL, ACCESS_LEVEL_MEANING, AGENT_LEVEL_MEANING, entryKey, useAccess, useRecipientChoices, useSharingHuman, useSharingMutation,
  type AccessEntry, type AccessLevel, type AgentLevel, type CreatorAgent, type ShareInput, SharingError, sharingMessage } from "./sharing-api"
import { ShareClients, useClientPeople } from "./clients/share-clients"
import { usePublicLink } from "./clients/public-link"
import { shownLabel } from "./share-controls"
import { editOnlyReason, opensOnlyWithEdit, privateReason, publishedNote, refusesPeople, unopenedNote } from "./craft-readers"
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
  const published = privateReason(item) ?? publishedNote(item, latest)
  const closed = refusesPeople(item)
  const close = () => onOpenChange(false)
  return <CreateSurface open={open} onOpenChange={onOpenChange} size="md" restoreOpenerFocus>
    <CreateSurfaceHeader icon={Share2} title={`Share “${item.name}”`} description={closed ? (item.ownedByMe && item.native ? "Choose which agents can work with it." : "See who has access.") : "Choose who in this workspace can open it, and how."} onClose={close} />
    <CreateSurfaceBody>
      {open && versions && <ShareVersion workspaceId={workspaceId} slug={item.pageId ? `@${item.pageId}` : item.slug} versions={versions} />}
      {open && app && <ShareAddress key={item.pageId ?? item.slug} workspaceId={workspaceId} slug={item.pageId ? `@${item.pageId}` : item.slug} />}
      {open && app && <p className="mb-3 text-xs text-muted-foreground">
        {!versions && <>{item.sharedVersion ? item.private ? `v${item.sharedVersion} was shared, but the artifact is private now, so readers can’t open it.` : `Readers see only the shared version (v${item.sharedVersion}).` : "The owner must share a version before readers can open it."}{" "}</>}
        {item.private ? "Guests can’t access private apps." : "For guest access, select the guest by name and choose Read. Guests see a static view: an app’s own code doesn’t run for them."}
      </p>}
      {open && pinned && <p className="mb-3 text-xs text-muted-foreground">
        {item.sharedVersion ? item.private ? `v${item.sharedVersion} was shared, but the artifact is private now, so readers can’t open it.` : `Readers see only the shared version (v${item.sharedVersion}).`
          : `No version is shared yet, so readers can’t open it. ${item.ownedByMe ? "Share one in Version history." : "Its owner must share one first."}`}
      </p>}
      {open && published && <p data-share-published className="mb-3 text-xs text-muted-foreground">{published}</p>}
      {open && <ShareBody key={`${humanId ?? ""}:${workspaceId}:${item.slug}`} workspaceId={workspaceId} item={item} />}
      {open && app && <ShareClients key={`clients:${slug}`} workspaceId={workspaceId} slug={slug} shared={item.sharedVersion ?? 0} privateApp={item.private} mine={item.ownerLabel === "You"} />}
      {open && app && <ShareContentAccess key={`content:${item.pageId ?? item.slug}`} workspaceId={workspaceId} slug={item.pageId ? `@${item.pageId}` : item.slug} />}
    </CreateSurfaceBody>
    <CreateSurfaceFooter hint={null} lead={<p className="mr-auto text-micro text-muted-foreground-soft">{anyone ? "Public. Anyone with the link can see this App." : clients ? "People in this workspace, and clients with their own link." : app ? "Workspace only. A link alone doesn’t grant access." : closed ? "Private. No public links." : "Only people in this workspace. No public links."}</p>} onCancel={close} cancelLabel="Done" />
  </CreateSurface>
}

type RowChange = { entry: AccessEntry; level: AccessLevel | null }
/** An agent removed here that made the document, so its own edits in that chat go on. */
type StillEdits = CreatorAgent & { label: string }

function ShareBody({ workspaceId, item }: { workspaceId: string; item: LibraryItem }) {
  const { humanId } = useSharingHuman()
  const [attempt, setAttempt] = useState(0)
  const noPeople = refusesPeople(item)
  const members = useIssuePeople(workspaceId, !noPeople, attempt)
  const people = members.people.filter(p => p.id !== humanId)
  // Only the owner adds an agent. A private artifact takes one only when it is a Craft document.
  const mayAddAgents = item.ownedByMe === true && (!item.private || item.native)
  const directory = useWorkspaceAgentDirectory(mayAddAgents ? workspaceId : undefined, attempt)
  const agents = mayAddAgents ? directory.agents : null
  const failed = (!noPeople && members.error) || (mayAddAgents && directory.error)
  const loading = (!noPeople && members.loading) || (mayAddAgents && directory.loading)
  const access = useAccess(workspaceId, item)
  const [expectedLevels, setExpectedLevels] = useState<AccessLevel[]>([])
  const [subject, setSubject] = useState("")
  const personLevel: AccessLevel = opensOnlyWithEdit(item) ? "write" : "read"
  const [level, setLevel] = useState<AccessLevel>(personLevel)
  const toAgent = subject.startsWith("agent:")
  const selected = people.find(p => `user:${p.id}` === subject)?.id ?? ""
  const recipient = useRecipientChoices(workspaceId, item.slug, "page", selected, access.data?.recipients)
  // Levels that would not open the artifact are not offered; one given earlier stays on its row.
  const offered = (key: string, held?: AccessLevel) => {
    const allowed = access.data?.recipients
    const levels = key === subject ? recipient.levels : allowed?.[key.slice(5)]
    return LEVELS_DESC.filter(l => l === held || ((!opensOnlyWithEdit(item) || l === "write")
      && (!key.startsWith("user:") || allowed === null || levels?.includes(l))))
  }
  const choices: readonly AccessLevel[] = toAgent ? AGENT_LEVELS_DESC : offered(subject)
  const usable = choices.includes(level)
  const editOnly = toAgent ? null : editOnlyReason(item)
  const choose = (next: string) => {
    // People and agents have different levels, so each starts at its own.
    if (next.startsWith("agent:") !== toAgent || !offered(next).some(l => l === level)) setLevel(next.startsWith("agent:") ? "read" : personLevel)
    const direct = access.data?.entries.find(entry => entry.via === "grant" && entryKey(entry) === next)
    setExpectedLevels(direct ? direct.directLevels ?? [direct.level] : [])
    setSubject(next)
  }
  const add = useSharingMutation<ShareInput, void>(workspaceId, (api, input) => api.share(item, input), item.slug)
  const change = useSharingMutation<RowChange, CreatorAgent | null>(workspaceId, (api, { entry, level }) => level
    ? api.share(item, { subjectType: entry.subjectType, subjectId: entry.subjectId, label: entry.label, level, expectedLevels: entry.directLevels ?? [entry.level] }).then(() => null)
    : api.revoke(item, entry.subjectType, entry.subjectId), item.slug)
  const queryClient = useQueryClient()
  const [stillEdits, setStillEdits] = useState<StillEdits | null>(null)
  const stop = useSharingMutation<StillEdits, void>(workspaceId, (api, { chatId }) => api.stopCreatorEdits(item, chatId), item.slug)
  const remove = (entry: AccessEntry) => change.mutate({ entry, level: null }, { onSuccess: creator => {
    if (entry.subjectType !== "agent") return
    stop.reset()
    setStillEdits(creator?.editsOn && creator.agentId === entry.subjectId ? { ...creator, label: entry.label } : null)
  } })
  // An open chat shows the same switch, so it is read again there.
  const stopEdits = (agent: StillEdits) => stop.mutate(agent, { onSuccess: () => {
    void queryClient.invalidateQueries({ queryKey: sheetAgentAccessKey(workspaceId, item.pageId ?? null, agent.chatId) })
  } })

  // Access opens the shared version, with the files attached to it. Asked only for a chosen person: an administrator's read is audited.
  const files = useShareFiles(workspaceId, item.pageId ? `@${item.pageId}` : item.slug, subject && opensAsProject(item) ? item.sharedVersion : null)

  const entries = accessSubjects(access.data?.entries ?? [])
  const busyKey = change.isPending && change.variables ? entryKey(change.variables.entry) : null

  const canChoose = !!access.data && !access.isFetching && !access.isError && !add.isPending
  const submit = () => {
    if (!canChoose || !usable || failed || loading || !subject || add.isPending || !files.ready) return
    const person = people.find(p => `user:${p.id}` === subject)
    const agent = toAgent ? agents?.find(a => `agent:${a.id}` === subject) : undefined
    let input: ShareInput
    if (agent) input = { subjectType: "agent", subjectId: agent.id, label: agent.name, level }
    else if (person) input = { subjectType: "user", subjectId: person.id, label: person.name, level }
    else if (subject === EVERYONE) input = { subjectType: "workspace", subjectId: "", label: "Everyone in this workspace", level }
    else return
    add.mutate({ ...input, expectedLevels }, {
      onSuccess: () => { choose(""); if (agent && agent.id === stillEdits?.agentId) setStillEdits(null) },
      onError: error => { if (error instanceof SharingError && error.status === 409) choose("") },
    })
  }

  const whom = noPeople ? "agents" : mayAddAgents ? "people and agents" : "people"
  return <div className="flex min-w-0 flex-col gap-4">
    {noPeople && !mayAddAgents ? null : failed ? <div role="alert" className="text-xs">
      We couldn’t load {whom}. Try again before sharing.{" "}
      <Button type="button" size="sm" variant="outline" onClick={() => setAttempt(n => n + 1)}>Retry</Button>
    </div> : loading ? <p role="status" className="text-xs">Loading {whom}…</p>
    : <form className="flex flex-col gap-1.5" onSubmit={e => { e.preventDefault(); submit() }}>
      {!people.length && !agents?.length && <p className="text-xs text-muted-foreground">{noPeople ? "No agents to add." : `No individual people${mayAddAgents ? " or agents" : ""} to add.`}</p>}
      <div className="flex flex-wrap items-center gap-2">
        <select aria-label="Share with" className={`${SELECT} min-w-0 flex-1`} value={subject} disabled={!canChoose} onChange={e => choose(e.target.value)}>
          <option value="">{noPeople ? "Add an agent…" : mayAddAgents ? "Add a person or an agent…" : "Add a person…"}</option>
          {!noPeople && <option value={EVERYONE}>Everyone in this workspace</option>}
          {!noPeople && people.map(p => <option key={p.id} value={`user:${p.id}`}>{p.name}</option>)}
          {mayAddAgents && !!agents?.length && <optgroup label="Agents">
            {agents.map(a => <option key={a.id} value={`agent:${a.id}`}>{a.name}</option>)}
          </optgroup>}
        </select>
        <select aria-label="Level" className={SELECT} value={level} disabled={!choices.length || add.isPending} onChange={e => setLevel(e.target.value as AccessLevel)}>
          {choices.map(l => <option key={l} value={l}>{ACCESS_LEVEL_LABEL[l]}</option>)}
        </select>
        <Button type="submit" size="sm" className="h-8 text-xs" disabled={!canChoose || !usable || !subject || !files.ready}>{add.isPending ? "Sharing…" : "Share"}</Button>
      </div>
      {subject.startsWith("user:") && !choices.length && <p role="status" className="text-xs">{recipient.loading ? "Checking access…" : recipient.error || access.error ? "Couldn’t check access. Reopen sharing to try again." : "You can’t share this document with this person."}</p>}
      {subject.startsWith("user:") && choices.length === 1 && choices[0] === "read" && <p role="status" className="text-xs">This person can only view the shared version.</p>}
      {usable && <p className="text-micro text-muted-foreground">{ACCESS_LEVEL_LABEL[level]}: {toAgent ? AGENT_LEVEL_MEANING[level as AgentLevel] : ACCESS_LEVEL_MEANING[level]}</p>}
      {toAgent && item.native && <p className="text-xs text-foreground">The agent sees this document only in your own private chats with it.</p>}
      {editOnly && <p className="text-xs text-foreground">{editOnly}</p>}
      {files.notice}
      {add.error && <p role="alert" className="text-xs text-destructive">{sharingMessage(add.error)}</p>}
    </form>}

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
            const rowLevels: readonly AccessLevel[] = entry.subjectType === "agent" ? AGENT_LEVELS_DESC : offered(key, entry.level)
            const unopened = unopenedNote(item, { entry, also })
            const busy = busyKey === key
            const more = alsoVia(also)
            // A direct grant under a stronger way in: it changes nothing now, and can still be taken back.
            const under = grant && grant !== entry && !lockedReason(grant, item.ownedByMe === true) ? grant : null
            return <li key={entry.subjectId === "withheld" ? `${key}:${index}` : key} data-entry={key} aria-busy={busy || undefined} className="flex flex-wrap items-center gap-2 py-2">
              <div className="min-w-0 flex-1">
                <p className="truncate text-xs font-medium">{shownLabel(entry, humanId)}</p>
                <p className="text-micro text-muted-foreground">{accessVia(entry)}{locked && entry.via !== "owner" ? ` · ${locked}` : ""}</p>
                {grant?.effective && grant.effective !== grant.level && <p className="text-micro text-foreground">Effective access is {ACCESS_LEVEL_LABEL[grant.effective]}.</p>}
                {grant?.produce && <p className="text-micro text-foreground">Also has producer access.</p>}
                {more && <p className="text-micro text-muted-foreground">{more}</p>}
                {unopened && <p className="text-micro text-foreground">{unopened}</p>}
              </div>
              {locked ? <span title={locked} className="flex items-center gap-1.5">
                <Lock aria-hidden className="size-3 text-muted-foreground" />
                <StatusPill tone={LEVEL_TONE[entry.level]} label={ACCESS_LEVEL_LABEL[entry.level]} />
                {under && <Button type="button" size="sm" variant="ghost" className="h-8 text-xs coarse:min-h-[44px]" aria-label={`Remove direct access for ${entry.label}`} disabled={change.isPending}
                  onClick={() => change.mutate({ entry: under, level: null })}>{busy && change.variables?.level === null ? "Removing…" : "Remove direct access"}</Button>}
              </span> : <>
                {entry.subjectType === "user" && access.data?.recipients && !access.data.recipients[entry.subjectId] && key !== subject && people.some(p => p.id === entry.subjectId)
                  ? <Button type="button" size="sm" variant="outline" aria-label={`Change level for ${entry.label}`} onClick={() => choose(key)}>{ACCESS_LEVEL_LABEL[entry.level]} · Change</Button>
                  : <select aria-label={`Level for ${entry.label}`} className={SELECT} value={busy && change.variables?.level ? change.variables.level : entry.level} disabled={change.isPending || rowLevels.length < 2}
                  onChange={e => change.mutate({ entry, level: e.target.value as AccessLevel })}>
                  {rowLevels.map(l => <option key={l} value={l}>{ACCESS_LEVEL_LABEL[l]}</option>)}
                </select>}
                <Button type="button" size="sm" variant="ghost" className="h-8 text-xs" aria-label={`Remove ${entry.label}`} disabled={change.isPending}
                  onClick={() => remove(entry)}>{busy && change.variables?.level === null ? "Removing…" : "Remove"}</Button>
              </>}
            </li>
          })}
        </ul>}
      {stillEdits && <div role="status" className="flex flex-wrap items-center gap-2 text-xs text-foreground">
        {stop.isSuccess ? <p>{stillEdits.label} can no longer change this document in the chat where it created it.</p> : <>
          <p className="min-w-0 flex-1">{stillEdits.label} created this document, so it can still change it in that chat.</p>
          <Button type="button" size="sm" variant="outline" className="h-8 text-xs coarse:min-h-[44px]" disabled={stop.isPending} onClick={() => stopEdits(stillEdits)}>{stop.isPending ? "Turning off…" : "Turn off agent edits"}</Button>
        </>}
      </div>}
      {stop.error && <p role="alert" className="text-xs text-destructive">Agent edits could not be turned off. Try again.</p>}
      {change.error && <p role="alert" className="text-xs text-destructive">{sharingMessage(change.error)}</p>}
    </section>
  </div>
}
