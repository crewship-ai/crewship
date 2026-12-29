"use client"

import { useEffect, useLayoutEffect, useRef, useState } from "react"
import { FolderCog } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Spinner } from "@/components/ui/spinner"
import {
  CreateSurface, CreateSurfaceBody, CreateSurfaceFooter, CreateSurfaceHeader,
} from "@/components/layout/create-surface"
import { KINDS, storedKind } from "../kinds"
import { LevelSelect, SubjectSelect, useSubjects, type Subject } from "./share-controls"
import {
  entryKey, FolderReopenRequired, SharingError, uncertainWrite, useFolderSettings, useRecipientChoices, useSharingApi, useSharingHuman, useSharingMutation,
  FOLDER_AGENT_LABEL, FOLDER_AGENT_LEVELS,
  type AccessEntry, type DefaultAudience, type FolderAgentLevel, type FolderSettings, type ShareLevel, type SharingApi, type SharingCapabilities,
} from "./sharing-api"

export interface FolderSettingsDialogProps {
  workspaceId: string
  folder: { slug: string; name: string }
  open: boolean
  onOpenChange: (open: boolean) => void
}

const AUDIENCE: { value: DefaultAudience; label: string; hint: string }[] = [
  { value: "private", label: "Private to the creator", hint: "Others see a new artifact once it is shared." },
  { value: "folder", label: "Shared like the folder", hint: "A new artifact opens to everyone this folder shares with." },
]

/** Who a folder shares with and how new artifacts in it start (change 23). */
export function FolderSettingsDialog({ workspaceId, folder, open, onOpenChange }: FolderSettingsDialogProps) {
  const settings = useFolderSettings(workspaceId, open ? folder.slug : null)
  const { capabilities } = useSharingApi(workspaceId)
  const { humanId } = useSharingHuman()
  // The form starts from a settled read for this human, workspace and folder, never from a cached one being
  // refetched or one read for another scope, and keeps its edits after that.
  const scope = `${humanId ?? ""}:${workspaceId}:${folder.slug}`
  const [seed, setSeed] = useState<{ scope: string; settings: FolderSettings } | null>(null)
  const settled = open && settings.data && settings.data.slug === folder.slug && !settings.isFetching ? settings.data : null
  useEffect(() => {
    if (!open) setSeed(null)
    else if (settled) setSeed(current => current?.scope === scope ? current : { scope, settings: settled })
  }, [open, settled, scope])
  const initial = seed?.scope === scope ? seed.settings : null
  const close = () => onOpenChange(false)
  // The kit's form surface (dialogs-through-kit guard). The form owns the body and the footer once the read has settled.
  return <CreateSurface open={open} onOpenChange={onOpenChange} size="md" restoreOpenerFocus>
    <CreateSurfaceHeader icon={FolderCog} title="Folder settings" description={folder.name} onClose={close} />
    {initial && !settings.error
      ? <SettingsForm key={scope} workspaceId={workspaceId} folder={folder} initial={initial} capabilities={capabilities} onClose={close} />
      : <>
        <CreateSurfaceBody className="text-xs">
          {settings.error ? <p role="alert" className="text-destructive">The settings could not be read: {settings.error.message}</p>
            : <p role="status" className="flex items-center gap-2 text-muted-foreground"><Spinner className="size-3.5" />Reading settings…</p>}
        </CreateSurfaceBody>
        <CreateSurfaceFooter hint={null} onCancel={close} />
      </>}
  </CreateSurface>
}

function SettingsForm({ workspaceId, folder, initial, capabilities, onClose }: {
  workspaceId: string; folder: { slug: string }; initial: FolderSettings; capabilities: SharingCapabilities; onClose: () => void
}) {
  const [audience, setAudience] = useState<DefaultAudience | null>(capabilities.folderDefaultAudience ? initial.defaultAudience ?? "folder" : null)
  const levels = capabilities.folderLevels
  const [entries, setEntries] = useState<AccessEntry[]>(initial.entries)
  const [subject, setSubject] = useState<Subject | null>(null)
  const [level, setLevel] = useState<ShareLevel>("read")
  const { subjects: directory, error: peopleError } = useSubjects(workspaceId, true)
  const bulk = initial.recipientLevels && Object.keys(initial.recipientLevels).length > 0
  const subjects = directory.filter(person => person.subjectType !== "user" || !bulk || initial.recipientLevels?.[person.subjectId]?.length)
  const selected = subject?.subjectType === "user" ? subject.subjectId : ""
  const recipient = useRecipientChoices(workspaceId, folder.slug, "folder", selected, initial.recipientLevels)
  const canAdd = Boolean(subject && subjects.some(s => entryKey(s) === entryKey(subject)) &&
    (!selected || !initial.recipientLevels || recipient.levels?.includes(level)))
  const [agents, setAgents] = useState<FolderAgentLevel | null>(initial.agents?.level ?? null)
  const entriesSaved = useRef(initial.entries)
  const agentsSaved = useRef(initial.agents ?? null)
  // Can suggest is offered only for the kinds the server says take a real proposal (#5317 step 5.2: Docs).
  const suggestKinds = [...new Set((initial.agents?.suggestKinds ?? []).flatMap(k => storedKind(k) ?? []))]
  const suggestLabel = suggestKinds.map(k => KINDS[k].plural).join(", ")
  // A refused save (409) can come from this form's own entry writes after a partial save (#5343): they move the
  // folder's acl_version too. Read the folder again. When its agents level is still the one this form last saw,
  // the agents setting was not changed elsewhere (other entry edits may have moved the version; the agents setting
  // is independent of them), so save once more, still fenced, against the current version. A level changed
  // elsewhere is shown, never overwritten. Any other refusal, including the flag being off, passes through as is.
  const saveAgents = async (api: SharingApi, next: FolderAgentLevel, was: { level: FolderAgentLevel; aclVersion: number }) => {
    try {
      return await api.saveFolderAgents(folder.slug, next, was.aclVersion)
    } catch (error) {
      if (!(error instanceof SharingError) || error.status !== 409) throw error
      const fresh = (await api.folderSettings(folder.slug)).agents
      if (!fresh) throw error
      if (fresh.level !== was.level) {
        agentsSaved.current = fresh
        setAgents(fresh.level)
        throw new SharingError(`The crew agents level was changed by someone else and is now ${FOLDER_AGENT_LABEL[fresh.level]}. Check it and save again.`, 409)
      }
      return api.saveFolderAgents(folder.slug, next, fresh.aclVersion)
    }
  }
  // The agents row saves first, against the version this form was read at, so a concurrent change is refused
  // rather than overwritten; the entries then save as before.
  const save = useSharingMutation(workspaceId, async (api, input: Pick<FolderSettings, "defaultAudience" | "entries"> & { agents: FolderAgentLevel | null }) => {
    const was = agentsSaved.current
    if (input.agents !== null && was && input.agents !== was.level) {
      // Remember what the server took, so a retry after a failed entry save neither resends it nor fences on the old version.
      try {
        agentsSaved.current = { level: input.agents, aclVersion: await saveAgents(api, input.agents, was) }
      } catch (error) {
        if (!uncertainWrite(error)) throw error
        const fresh = await api.folderSettings(folder.slug).catch(() => null)
        if (!fresh?.agents) throw new FolderReopenRequired()
        if (fresh.agents.level === was.level) throw error
        if (fresh.agents.level !== input.agents) throw new FolderReopenRequired()
        agentsSaved.current = fresh.agents
        throw new SharingError("Confirmed the crew agents level after checking access. Review the remaining changes before saving.", 409)
      }
    }
    await api.saveFolderSettings(folder.slug, { defaultAudience: input.defaultAudience, entries: input.entries }, entriesSaved.current, confirmed => { entriesSaved.current = confirmed })
  }, folder.slug)

  const add = () => {
    if (!subject || !canAdd) return
    setEntries(list => [...list.filter(e => entryKey(e) !== entryKey(subject)), { ...subject, level, via: "folder" }])
    setSubject(null)
    setLevel("read")
  }
  const setEntryLevel = (key: string, next: ShareLevel) => setEntries(list => list.map(e => entryKey(e) === key ? { ...e, level: next } : e))
  const remove = (key: string) => setEntries(list => list.filter(e => entryKey(e) !== key))

  const summary = `${entries.length} ${entries.length === 1 ? "entry" : "entries"}${audience === null ? "" : ` · new artifacts ${audience === "private" ? "private" : "shared like the folder"}`}`

  const reopen = save.error instanceof FolderReopenRequired
  // Only close the form the person submitted. Confirmed entries already advance
  // entriesSaved, so another Save sends just the outstanding edits.
  const snapshot = JSON.stringify([audience, agents, entries.map(e => [entryKey(e), e.level]), subject && entryKey(subject), level])
  const latest = useRef(snapshot)
  useLayoutEffect(() => { latest.current = snapshot }, [snapshot])
  const [moreEdits, setMoreEdits] = useState(false)
  const submit = () => {
    if (reopen || save.isPending) return
    setMoreEdits(false)
    save.mutate({ defaultAudience: audience, entries, agents }, {
      onSuccess: () => {
        if (latest.current === snapshot) onClose()
        else setMoreEdits(true)
      },
    })
  }

  return <>
  <CreateSurfaceBody className="flex flex-col gap-4 text-xs">
    {audience !== null && <fieldset className="flex flex-col gap-1.5">
      <legend className="mb-1.5 font-medium">New artifacts in this folder</legend>
      {AUDIENCE.map(option => <label key={option.value} className="flex items-start gap-2">
        <input type="radio" name="default-audience" value={option.value} checked={audience === option.value} onChange={() => setAudience(option.value)} className="mt-0.5" />
        <span><span className="block">{option.label}</span><span className="block text-muted-foreground">{option.hint}</span></span>
      </label>)}
    </fieldset>}

    <section aria-label="Folder sharing" className="flex flex-col gap-2">
      <h3 className="font-medium">Shared with</h3>
      {entries.length === 0 ? <p className="text-muted-foreground">Only the people who add artifacts here.</p>
        : <ul aria-label="Folder access" className="flex flex-col divide-y divide-border/40 rounded-md border border-border/50">
          {entries.map(entry => <li key={entryKey(entry)} className="flex items-center gap-2 px-2.5 py-1.5">
            <span className="min-w-0 flex-1 truncate">{entry.label}</span>
            <LevelSelect label={`Level for ${entry.label}`} levels={levels} value={entry.level as ShareLevel /* a folder entry is Read or Edit: readFolder never yields propose */} onChange={next => setEntryLevel(entryKey(entry), next)} />
            <Button type="button" variant="ghost" size="xs" aria-label={`Remove ${entry.label}`} onClick={() => remove(entryKey(entry))}>Remove</Button>
          </li>)}
        </ul>}
      <div className="flex flex-wrap items-center gap-2">
        <SubjectSelect label="Add person or everyone" subjects={subjects} value={subject} onChange={setSubject} exclude={entries.map(entryKey)} />
        <LevelSelect label="Level to add" levels={levels} value={level} onChange={setLevel} />
        <Button type="button" variant="outline" size="xs" disabled={!canAdd} onClick={add}>Add</Button>
      </div>
      {bulk && <p className="text-muted-foreground">Guests can’t open folders. Share an individual item with them instead.</p>}
      {selected && !canAdd && <p role="status" className="text-muted-foreground">{recipient.loading ? "Checking access…" : recipient.error ? "Couldn’t check access. Select the person again to retry." : "This person can’t open folders. Share an individual item with them instead."}</p>}
      {peopleError && <p role="status" className="text-muted-foreground">People could not be read; Everyone is still available.</p>}
      {!levels.includes("comment") && <p className="text-muted-foreground">A folder shares Read or Edit. Give Comment on each artifact from Share.</p>}
      <p className="text-muted-foreground">PDF, CAD and FigCraft files in the folder open only with Edit.</p>
    </section>

    {agents !== null && <section aria-labelledby="folder-crew-agents" className="flex flex-col gap-1.5">
      <h3 id="folder-crew-agents" className="font-medium">Crew agents</h3>
      <div className="flex flex-wrap items-center gap-2 rounded-md border border-border/50 px-2.5 py-1.5">
        <span className="min-w-0 flex-1 truncate">Agents of this folder&apos;s crew</span>
        <select aria-label="Agents of this folder's crew" className="h-7 max-w-full rounded-md border bg-transparent px-2 text-xs" value={agents} disabled={save.isPending}
          onChange={e => setAgents(e.target.value as FolderAgentLevel)}>
          {FOLDER_AGENT_LEVELS.map(l => <option key={l} value={l}>{FOLDER_AGENT_LABEL[l]}</option>)}
          {suggestKinds.length > 0
            ? <option value="propose">{FOLDER_AGENT_LABEL.propose}</option>
            : agents === "propose" && <option value="propose" disabled>Viewer (set as Can suggest)</option>}
        </select>
      </div>
      {suggestKinds.length > 0 && <p data-testid="folder-agents-suggest-note" className="text-muted-foreground">
        Can suggest works only for {suggestLabel}: an agent proposes changes only when a person with their own Edit on the document asks it in a chat (Edit held only through the Admin or Owner role cannot start a suggestion), and a person with Edit accepts each one.
        For other kinds in this folder it acts as Viewer.
      </p>}
      <p className="text-muted-foreground">Agents never edit through a folder and never see Personal artifacts. Other agents need access on each artifact.</p>
    </section>}

    <p role="status" data-slot="folder-settings-summary" className="text-muted-foreground">{summary}</p>
    {!capabilities.atomicFolderSave && <p className="text-muted-foreground">Each change is saved on its own; if one fails, the ones before it stay saved.</p>}
    {moreEdits && <p role="status">Earlier changes saved. Review your newer edits before saving again.</p>}
    {save.error && <p role="alert" className="text-destructive">{save.error.message}</p>}
  </CreateSurfaceBody>
  <CreateSurfaceFooter hint={null} onCancel={onClose} primaryLabel={save.isPending ? "Saving…" : "Save"} onPrimary={submit} primaryDisabled={reopen} busy={save.isPending} />
  </>
}
