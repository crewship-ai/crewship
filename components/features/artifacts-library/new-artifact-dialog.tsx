"use client"

import { useMemo, useRef, useState } from "react"
import { useGuardedRouter as useRouter } from "@/hooks/use-navigation-guard"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { Eye, FileSpreadsheet, Plus, Search, TriangleAlert } from "lucide-react"
import { apiFetch } from "@/lib/api-fetch"
import { workbookUploadLimitBytes, uploadWorkbook } from "@/components/features/chat/artifact-context/sheet/workbook-upload"
import { cn } from "@/lib/utils"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Textarea } from "@/components/ui/textarea"
import { Segmented, type SegmentedOption } from "@/components/ui/segmented"
import {
  CREATE_SURFACE_INPUT,
  CreateSurface,
  CreateSurfaceBody,
  CreateSurfaceField,
  CreateSurfaceFooter,
  CreateSurfaceHeader,
  CreateSurfaceNotice,
  CreateSurfaceRefusal,
  CreateSurfaceTile,
} from "@/components/layout/create-surface"
import { pagesKeys, usePages, type PageView } from "@/hooks/use-pages"
import { usePageFolderMutations, usePageFolders, type PageFolderView } from "@/hooks/use-page-folders"
import { useWordDocumentCreation } from "@/components/features/pages/use-word-document-creation"
import {
  ARTIFACT_KINDS,
  artifactKind,
  artifactKindOfPage,
  comingKinds,
  creatableKinds,
  type ArtifactKindEntry,
  type ArtifactKindKey,
} from "@/components/features/chat/artifact-context/new-artifact/artifact-kinds"
import { useArtifactCapabilities } from "@/components/features/chat/artifact-context/new-artifact/use-artifact-capabilities"
import { craftFileAppFor, craftFileKind } from "@/lib/mooring/craft-apps"
import { pageSlug } from "@/lib/pages/page-slug"
import { initializeNativeFile, releaseInitializedLease } from "@/lib/mooring/native-document-client"
import { WORKBOOK_ACCEPT, workbookBaseName } from "@/components/features/chat/artifact-context/sheet/workbook-file"

type Start = "blank" | "tmpl" | "upload" | "sample" | "describe"

/** The search appears once the registry outgrows one screen of thumbnails. */
const SEARCH_FROM = 12

/**
 * Start options per kind. Only what works today is enabled: Crafts have no
 * template or import route in the browser yet, so those say "Coming".
 */
function startOptions(kind: ArtifactKindEntry): SegmentedOption<Start>[] {
  if (kind.make === "canvas") return [{ value: "blank", label: "Blank canvas" }]
  if (kind.make === "upload") return [...(kind.blank ? [{ value: "blank" as const, label: "Blank" }] : []), { value: "upload", label: "Upload a file" }, ...(kind.sample ? [{ value: "sample" as const, label: "Sample file" }] : [])]
  if (kind.make === "agent") return [{ value: "describe", label: "Describe it" }, { value: "tmpl", label: "From template" }, ...(kind.key === "project" ? [{ value: "blank" as const, label: "Empty, with panels" }] : [])]
  const tmpl: SegmentedOption<Start> = { value: "tmpl", label: "From template", disabled: true, title: "Coming" }
  if (kind.make === "panels") return [{ value: "blank", label: "Empty, with panels" }, tmpl]
  return [
    { value: "blank", label: "Blank" },
    tmpl,
    // A Sheet takes an .xlsx workbook; no other kind has an upload yet.
    kind.key === "sheet"
      ? { value: "upload" as const, label: "Upload .xlsx or .xlsm" }
      : { value: "upload" as const, label: "Upload", disabled: true, title: `Coming: ${kind.uploadExtensions.join(" or ")}` },
    ...(kind.drafted ? [{ value: "describe" as const, label: "Describe it" }] : []),
  ]
}

/** An address no Page in the cached list uses; the server still refuses a clash. */
function freeSlug(name: string, fallback: string, pages: readonly PageView[]): string {
  const base = pageSlug(name, fallback)
  const taken = new Set(pages.map(p => p.slug))
  let slug = base
  for (let n = 2; taken.has(slug); n++) slug = `${base}-${n}`
  return slug
}

/** The chat draft an agent starts from. The person reads and sends it. */
function agentPrompt(kind: ArtifactKindEntry, start: Start, name: string, prompt: string, template: string): string {
  const noun = (kind.newLabel ?? kind.label).toLowerCase()
  const named = name ? ` "${name}"` : ""
  const a = /^[aeiou]/.test(noun) ? "an" : "a"
  if (start === "tmpl" && kind.dataTemplates?.includes(template)) return `Create ${a} ${noun} with live data from the ${template} template${name ? ` named "${name}"` : ""}`
  if (start === "tmpl") return `Create ${a} ${noun} from the ${template} template${name ? ` named "${name}"` : ""}`
  return prompt ? `Create ${a} ${noun}${named}: ${prompt}` : `Create ${a} ${noun}${named}`
}

interface Created { slug: string; pagesVersion: number; /** The Page ID when the server confirmed it. */ id?: string }

export interface NewArtifactDialogProps {
  workspaceId: string
  open: boolean
  onOpenChange: (open: boolean) => void
  defaultFolderSlug?: string
  defaultKind?: ArtifactKindKey
  /** Opens the artifact: the new one, or an existing one the duplicate warning points at.
   *  `id` is the new Page's ID when the server confirmed it, so it opens at its own address at once. */
  onCreated: (slug: string, id?: string) => void
}

export function NewArtifactDialog(props: NewArtifactDialogProps) {
  // Mounted only while open, so every opening starts from the defaults.
  return props.open ? <NewArtifactForm {...props} /> : null
}

function NewArtifactForm({ workspaceId, onOpenChange, defaultFolderSlug, defaultKind, onCreated }: NewArtifactDialogProps) {
  const router = useRouter()
  const client = useQueryClient()
  // The opener, read while rendering: the Name field's autoFocus moves focus
  // before the surface's own open handler could see who opened it.
  const [opener] = useState(() => typeof document !== "undefined" && document.activeElement instanceof HTMLElement ? document.activeElement : null)
  const caps = useArtifactCapabilities(workspaceId)
  const creatable = creatableKinds(caps)
  const coming = comingKinds(caps)
  const { pages } = usePages(workspaceId)
  const { folders } = usePageFolders(workspaceId)
  const { addPage } = usePageFolderMutations(workspaceId)
  const word = useWordDocumentCreation(workspaceId)

  const [query, setQuery] = useState("")
  const [picked, setPicked] = useState<ArtifactKindKey | undefined>(defaultKind)
  const [name, setName] = useState("")
  const [prompt, setPrompt] = useState("")
  const [template, setTemplate] = useState<string>()
  const [startPick, setStartPick] = useState<Start>()
  const [language, setLanguage] = useState(() => typeof navigator !== "undefined" && navigator.language?.toLowerCase().startsWith("cs") ? "cs" : "en")
  // Only a folder the caller may file into; one marked otherwise starts unfiled.
  const [folderPick, setFolderPick] = useState(() => folders.find(f => f.slug === defaultFolderSlug && f.canAcceptPages !== false)?.slug)
  const [created, setCreated] = useState<{ slug: string; id?: string; name: string; folder: string; error: string } | null>(null)
  // A workbook to import into a new Sheet, how far the import is, and what did not come across.
  const [file, setFile] = useState<File | null>(null)
  const [importState, setImportState] = useState<"uploading">()
  const [discardError, setDiscardError] = useState<string | null>(null)
  const [discarding, setDiscarding] = useState(false)
  const importAbort = useRef<AbortController | null>(null)
  // A Page create has no idempotency key; an unconfirmed one is never repeated.
  const pageIntent = useRef<{ slug: string; created?: Created; uncertain?: boolean }>(undefined)

  const kindFrozen = word.frozen || Boolean(pageIntent.current) || Boolean(created)
  // An uncertain create must keep its kind even when that capability disappears.
  // Falling back to a live kind here would bypass the original creation intent.
  const kind = kindFrozen ? creatable.find(k => k.key === picked) ?? ARTIFACT_KINDS.find(k => k.key === picked) : creatable.find(k => k.key === picked) ?? creatable[0]
  const starts = kind ? startOptions(kind) : []
  const start = starts.find(o => o.value === startPick && !o.disabled)?.value ?? starts[0]?.value ?? "blank"
  // The same holds for its template: a retry must not turn into a chat with an agent.
  const chosenTemplate = template && (kind?.templates.includes(template) || kindFrozen && kind?.serverTemplates?.[template]) ? template : kind?.templates[0] ?? ""
  // The server makes the App from this one at once; every other template is a prompt for an agent.
  const serverTemplate = start === "tmpl" ? kind?.serverTemplates?.[chosenTemplate] : undefined
  const handoff = start === "describe" || (kind?.make === "agent" && start === "tmpl" && !serverTemplate)
  // A defaultFolderSlug may arrive before the folder list; keep it once the list has it.
  const folderSlug = folderPick ?? folders.find(f => f.slug === defaultFolderSlug && f.canAcceptPages !== false)?.slug ?? ""
  const folder: PageFolderView | undefined = handoff ? undefined : folders.find(f => f.slug === folderSlug)
  const trimmed = name.trim()

  const shown = useMemo(() => {
    const q = query.trim().toLowerCase()
    if (!q) return creatable
    return creatable.filter(k => [k.label, k.newLabel ?? "", k.description, ...k.templates].join(" ").toLowerCase().includes(q))
  }, [creatable, query])

  const duplicate = trimmed && kind ? pages.find(p => artifactKind(artifactKindOfPage(p)).label === kind.label && (p.folder?.slug ?? "") === (folder?.slug ?? "") && p.name.trim().toLowerCase() === trimmed.toLowerCase()) : undefined

  // Word never sends the Doc format: that opens as Docs. With only the Doc
  // format and commands confirmed, Word uses commands (#5153 review).
  const wordFormat = word.wordFormat === "doc" && caps.words === true && word.availability.wordcraftCommands === true ? "commands" as const : word.wordFormat
  const wordFormatAvailable = wordFormat === "commands" ? word.availability.wordcraftCommands === true : word.wordFormatAvailable
  const create = useMutation<Created, Error, ArtifactKindEntry>({ mutationFn: async k => {
    setPicked(k.key)
    if (k.key === "word" || k.key === "sheet" || k.key === "docs") {
      const doc = await word.create.mutateAsync(k.key === "word" ? { name: trimmed, slug: freeSlug(trimmed, "document", pages), format: wordFormat }
        : k.key === "docs" ? { name: trimmed, slug: freeSlug(trimmed, "document", pages), format: "doc" }
        : { name: trimmed, slug: freeSlug(trimmed, "sheet", pages), format: "sheet",
          ...(start === "upload" && file ? { prepareImport: async (pageId: string) => {
            // The workbook itself becomes version 1, as it is: nothing is converted.
            return async () => {
              const abort = importAbort.current = new AbortController()
              setImportState("uploading")
              try { return await uploadWorkbook({ workspaceId, pageId, file, signal: abort.signal }) }
              finally { setImportState(undefined); importAbort.current = null }
            }
          } } : {}) })
      const pageId = doc.nativePageId ?? (k.key === "docs" ? doc.pageId : undefined)
      return { slug: doc.slug, pagesVersion: doc.pagesVersion, ...(pageId ? { id: pageId } : {}) }
    }
    let sampleFile: File | undefined
    const shipped = !k.craftApp ? undefined : start === "sample" ? k.sample : start === "blank" ? k.blank : undefined
    if (shipped) {
      // The example (or the empty file) ships with the web app; it becomes version 1 like an uploaded file.
      const res = await fetch(shipped.path)
      if (!res.ok) throw new Error(start === "blank" ? "The blank file could not be loaded." : "The sample file could not be loaded.")
      sampleFile = new File([await res.blob()], shipped.name)
    }
    // Checked before anything is created; the server checks the file again.
    if (k.craftApp && !shipped && file) {
      const app = craftFileAppFor(file.name)
      if (app && !craftFileKind(app, new Uint8Array(await file.arrayBuffer()))) throw new Error(`This is not a ${k.uploadExtensions.join(" or ")} file ${app.label} can open.`)
    }
    const intent = pageIntent.current ??= { slug: freeSlug(trimmed, k.key === "design" ? "design" : serverTemplate ?? "page", pages) }
    if (intent.created) return intent.created
    if (intent.uncertain) throw new Error("Page creation could not be confirmed. Check the library before starting again.")
    intent.uncertain = true
    const response = serverTemplate
      ? await apiFetch(`/api/v1/pages/artifacts?workspace_id=${encodeURIComponent(workspaceId)}`, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ name: trimmed, slug: intent.slug, template: serverTemplate, language, time_zone: Intl.DateTimeFormat().resolvedOptions().timeZone }) })
      : await apiFetch(`/api/v1/pages${k.key === "design" ? "/design" : ""}?workspace_id=${encodeURIComponent(workspaceId)}`, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(k.key === "design" ? { name: trimmed, slug: intent.slug } : { name: trimmed, slug: intent.slug, panels: [], allow_empty: true }) })
    const value = await response.json().catch(() => null)
    if (!response.ok) {
      // A clear refusal created nothing, so the person may change the name and try again.
      if (response.status >= 400 && response.status < 500 && ![408, 429].includes(response.status)) pageIntent.current = undefined
      throw new Error(value?.error ?? "Page creation could not be confirmed.")
    }
    intent.uncertain = false
    const confirmedId = k.key === "design" || serverTemplate ? value?.page_id : value?.id
    if (k.craftApp) {
      // The file becomes the document's first version as it is, in the application that opens it.
      const source = sampleFile ?? file
      const app = source ? craftFileAppFor(source.name) : undefined
      if (!app || app.id !== k.craftApp || !source || typeof confirmedId !== "string" || !confirmedId) throw new Error(`Choose a ${k.uploadExtensions.join(" or ")} file.`)
      const init = await initializeNativeFile({ workspaceId, pageId: confirmedId, applicationId: app.id, file: source })
      const reply = await init.json().catch(() => null)
      if (!init.ok) throw new Error(typeof reply?.error === "string" ? reply.error : `${app.label} could not open this file.`)
      await releaseInitializedLease({ workspaceId, pageId: confirmedId, reply })
    }
    intent.created = { slug: typeof value?.slug === "string" ? value.slug : intent.slug, pagesVersion: typeof value?.pages_version === "number" ? value.pages_version : 0, ...(typeof confirmedId === "string" && confirmedId ? { id: confirmedId } : {}) }
    await client.invalidateQueries({ queryKey: pagesKeys.all(workspaceId) })
    return intent.created
  } })

  const busy = create.isPending
  const discardEmpty = async () => {
    setDiscardError(null)
    setDiscarding(true)
    try { await word.discardEmptyPage(); create.reset(); pageIntent.current = undefined }
    catch (error) { setDiscardError(error instanceof Error ? error.message : "Deletion not confirmed. Check the library.") }
    finally { setDiscarding(false) }
  }
  const frozen = busy || kindFrozen
  const close = () => { if (!busy) onOpenChange(false) }
  const open = (slug: string, id?: string) => { if (id) onCreated(slug, id); else onCreated(slug); onOpenChange(false) }

  const submit = async () => {
    if (!kind || busy) return
    if (created) return open(created.slug, created.id)
    if (handoff) {
      const text = agentPrompt(kind, start, trimmed, prompt.trim(), chosenTemplate)
      // The composer's own creation switch carries the intent; this only fills the draft.
      router.push(`/chat?${new URLSearchParams({ prompt: text, draft: "1" })}`)
      onOpenChange(false)
      return
    }
    let made: Created
    setDiscardError(null)
    try { made = await create.mutateAsync(kind) } catch { return }
    if (folder) {
      try {
        await addPage.mutateAsync({ folder: folder.slug, page: made.slug, pagesVersion: made.pagesVersion, aclVersion: folder.aclVersion })
      } catch (error) {
        setCreated({ slug: made.slug, id: made.id, name: trimmed, folder: folder.name, error: error instanceof Error ? error.message : "the folder refused it" })
        return
      }
    }
    open(made.slug, made.id)
  }

  const canSubmit = Boolean(kind) && !busy && (created ? true
    : kind?.live(caps) === true && (handoff ? start === "tmpl" || Boolean(prompt.trim() || trimmed)
    : Boolean(trimmed) && (!kind?.craftApp || start === "sample" || start === "blank" || (Boolean(file) && Boolean(file && craftFileAppFor(file.name)?.id === kind.craftApp) && (file?.size ?? 0) <= 32 * 1024 * 1024)) && (kind?.key !== "word" || (word.allowed && wordFormatAvailable)) && (kind?.key !== "sheet" || (word.allowed && word.availability.gridcraftNative === true && (start !== "upload" || (Boolean(file) && (file?.size ?? 0) <= workbookUploadLimitBytes())))) && (kind?.key !== "docs" || (word.allowed && word.availability.data === true))))
  const panels = kind?.make === "panels" || kind?.make === "agent" && start === "blank"
  const primaryLabel = created ? "Open it" : start === "upload" && busy ? "Uploading…" : start === "upload" && !word.retrying ? "Upload and open" : handoff ? "Continue in chat" : busy ? "Creating…" : word.retrying && (kind?.key === "word" || kind?.key === "sheet" || kind?.key === "docs") ? "Retry initialization" : panels || serverTemplate ? "Create app" : "Create and edit"
  const cancelled = create.error?.name === "AbortError"
  const refusal = cancelled ? "The upload was cancelled. The empty Sheet was created: choose the file again to continue, or open it from the library." : created ? `${created.name} was created but not put in ${created.folder}: ${created.error}` : create.error?.message ?? null

  return <CreateSurface open size="lg" restoreOpenerFocus restoreFocusTo={opener} onOpenChange={next => { if (!next) close() }} onSubmit={() => { if (canSubmit) void submit() }} ariaLabel="New artifact">
    <CreateSurfaceHeader icon={Plus} context={folder ? `in ${folder.name}` : "Artifacts"} title="New artifact" description="Pick what you are making. An artifact holds one kind of content." onClose={busy ? undefined : close} />
    <CreateSurfaceBody className="flex flex-col gap-3.5">
      {kindFrozen && kind && !kind.live(caps) && !created && <CreateSurfaceNotice tone="info">
        {kind.label} is unavailable. Your creation is kept. Retry when it is available again.
      </CreateSurfaceNotice>}
      {creatable.length >= SEARCH_FROM && <label className="relative block">
        <Search aria-hidden className="pointer-events-none absolute left-2.5 top-1/2 size-3.5 -translate-y-1/2 text-muted-foreground" />
        <Input type="search" aria-label="Find a kind or template" placeholder="Find a kind or template" className={cn(CREATE_SURFACE_INPUT, "pl-8")} value={query} onChange={e => setQuery(e.target.value)} />
      </label>}
      {creatable.length === 0
        ? <CreateSurfaceNotice tone="info">Nothing can be created in this workspace right now.</CreateSurfaceNotice>
        : <div role="group" aria-label="Kind" className="grid grid-cols-1 gap-2 sm:grid-cols-3">
          {shown.map(k => <CreateSurfaceTile key={k.key} data-kind={k.key} icon={k.icon} accent={k.accent} title={k.newLabel ?? k.label} description={k.description}
            selected={k.key === kind?.key} disabled={frozen} onClick={() => { setPicked(k.key); setStartPick(undefined) }} />)}
        </div>}
      {coming.length > 0 && <p className="text-micro text-muted-foreground-soft">Coming: {coming.map(k => k.label).join(", ")}</p>}

      {kind && <>
        <div className="grid gap-3 sm:grid-cols-2">
          <CreateSurfaceField label={handoff ? <>Name <span className="font-normal text-muted-foreground-soft">· optional</span></> : "Name"} htmlFor="new-artifact-name">
            <Input id="new-artifact-name" className={CREATE_SURFACE_INPUT} autoFocus autoComplete="off" disabled={frozen} value={name}
              placeholder={start === "describe" ? "The agent names it" : start === "tmpl" ? chosenTemplate : kind.placeholder} onChange={e => setName(e.target.value)} />
          </CreateSurfaceField>
          <CreateSurfaceField label="Folder" htmlFor="new-artifact-folder" hint={handoff ? "The agent creates it unfiled; file it after." : undefined}>
            <select id="new-artifact-folder" className={cn(CREATE_SURFACE_INPUT, "rounded-md border bg-transparent px-2")} disabled={frozen || handoff} value={handoff ? "" : folderSlug} onChange={e => setFolderPick(e.target.value)}>
              <option value="">Unfiled</option>
              {folders.map(f => <option key={f.slug} value={f.slug} disabled={f.canAcceptPages === false}>{f.name}{f.canAcceptPages === false ? " · view only" : ""}</option>)}
            </select>
          </CreateSurfaceField>
        </div>

        {duplicate && <div className="flex items-start gap-2 rounded-md border border-warn/30 bg-warn/[0.07] p-2.5 text-xs">
          <TriangleAlert aria-hidden className="mt-px size-3.5 shrink-0 text-warn" />
          <p className="min-w-0 flex-1"><b className="font-semibold">{duplicate.name}</b> already exists here. A second one with the same name is hard to tell apart.</p>
          <Button type="button" size="sm" variant="secondary" className="h-7 text-xs" onClick={() => open(duplicate.slug, duplicate.immutablePageId)}>Open it</Button>
        </div>}

        <p className="flex items-center gap-2 text-xs text-muted-foreground">
          <Eye aria-hidden className="size-3.5 shrink-0" />
          <span>Who can open: <b className="font-medium text-foreground">{folder ? `People with access to ${folder.name}` : kind.key === "docs" ? "You, and workspace owners and admins. Others only after you share it." : "Only you until you share it"}</b></span>
          <span className="ml-auto text-micro text-muted-foreground-soft max-sm:hidden">Change in Share after</span>
        </p>

        <div className="flex flex-col gap-1.5">
          <span className="text-xs font-semibold text-muted-foreground">Start with</span>
          <Segmented ariaLabel="Start with" value={start} options={frozen ? starts.map(o => ({ ...o, disabled: true })) : starts} onChange={setStartPick} />
        </div>

        {start === "describe" && <CreateSurfaceField label={kind.make === "edit" ? "What should the first draft contain?" : "What should it contain?"} htmlFor="new-artifact-prompt"
          hint={`Opens chat with this as a draft. Send it with New ${kind.make === "edit" ? "Word" : "App"} picked under + › New artifact.`}>
          <Textarea id="new-artifact-prompt" rows={3} value={prompt} placeholder={kind.starterPrompts[0]} onChange={e => setPrompt(e.target.value)} />
        </CreateSurfaceField>}
        {start === "tmpl" && <div role="group" aria-label="Templates" className="flex flex-wrap gap-1.5">
          {kind.templates.map(t => <button key={t} type="button" disabled={frozen} aria-pressed={t === chosenTemplate} onClick={() => setTemplate(t)}
            className={cn("rounded-card border px-2.5 py-1.5 text-xs hover:bg-muted focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring coarse:min-h-[44px]", t === chosenTemplate && "border-transparent ring-2 ring-primary")}>{t}</button>)}
        </div>}
        {serverTemplate && <CreateSurfaceField label="Language of the page" htmlFor="new-artifact-language" hint="The page starts with sample texts, pictures and a price offer, all marked as a sample. Replace them with your own.">
          <select id="new-artifact-language" className={cn(CREATE_SURFACE_INPUT, "rounded-md border bg-transparent px-2")} disabled={frozen} value={language} onChange={e => setLanguage(e.target.value)}>
            <option value="cs">Čeština</option>
            <option value="en">English</option>
          </select>
        </CreateSurfaceField>}
        {start === "sample" && kind.sample && <p className="text-xs text-muted-foreground">Starts from <b className="font-medium text-foreground">{kind.sample.name}</b>, an example file. It opens in {kind.viewer} as the first version.</p>}
        {start === "upload" && kind.craftApp && <div className="flex flex-col gap-2">
          <CreateSurfaceField label="File" htmlFor="new-artifact-file" hint={`A ${kind.uploadExtensions.join(" or ")} file up to 32 MiB. It becomes the first version as it is.`}>
            <input id="new-artifact-file" type="file" accept={kind.uploadExtensions.join(",")} disabled={busy}
              className={cn(CREATE_SURFACE_INPUT, "rounded-md border bg-transparent px-2 py-1.5 file:mr-2 file:rounded file:border-0 file:bg-muted file:px-2 file:py-1 file:text-xs")}
              onChange={event => {
                const next = event.target.files?.[0] ?? null
                setFile(next)
                if (next && !name.trim()) setName(next.name.replace(/\.[^.]+$/, "").slice(0, 120))
              }} />
          </CreateSurfaceField>
          {file && craftFileAppFor(file.name)?.id !== kind.craftApp && <p role="alert" className="text-xs text-destructive">Choose a {kind.uploadExtensions.join(" or ")} file.</p>}
          {file && file.size > 32 * 1024 * 1024 && <p role="alert" className="text-xs text-destructive">This file is over 32 MiB.</p>}
        </div>}
        {start === "upload" && kind.key === "sheet" && <div className="flex flex-col gap-2">
          <CreateSurfaceField label="Workbook" htmlFor="new-artifact-xlsx" hint={`An .xlsx or .xlsm file up to ${workbookUploadLimitBytes() >> 20} MiB. It becomes the Sheet's first version as it is, macros kept and never run; your file stays yours.`}>
            <input id="new-artifact-xlsx" type="file" accept={WORKBOOK_ACCEPT} disabled={busy}
              className={cn(CREATE_SURFACE_INPUT, "rounded-md border bg-transparent px-2 py-1.5 file:mr-2 file:rounded file:border-0 file:bg-muted file:px-2 file:py-1 file:text-xs")}
              onChange={event => {
                const next = event.target.files?.[0] ?? null
                setFile(next)
                if (next && !name.trim()) setName(workbookBaseName(next.name).slice(0, 120))
              }} />
          </CreateSurfaceField>
          {file && file.size > workbookUploadLimitBytes() && <p role="alert" className="text-xs text-destructive">This workbook is over {workbookUploadLimitBytes() >> 20} MiB, which is more than an import accepts.</p>}
          {file && <p className="flex items-center gap-2 text-xs text-muted-foreground"><FileSpreadsheet aria-hidden className="size-3.5 shrink-0 text-sheet" /><span className="truncate">{file.name}</span><span>· {(file.size / (1024 * 1024)).toFixed(1)} MiB</span></p>}
          {importState && <div role="status" aria-live="polite" className="flex flex-wrap items-center gap-2 rounded-md border bg-muted/30 p-2.5 text-xs">
            <span className="min-w-0 flex-1">Uploading the workbook…</span>
            <Button type="button" size="sm" variant="outline" className="h-7 text-xs" onClick={() => importAbort.current?.abort()}>Cancel</Button>
          </div>}
        </div>}
        {start === "blank" && <p className="text-micro text-muted-foreground-soft">{panels
          ? "An empty App. Crews add panels on their next run."
          : kind.make === "canvas" ? "A shared canvas with live presence and retained versions."
          : kind.key === "docs" ? "A blank document. Share it to write together."
          : `Opens with you holding the lock. Until you share a version, only you and workspace administrators can open it.`}</p>}
      </>}
    </CreateSurfaceBody>
    <CreateSurfaceRefusal message={refusal} />
    {start === "upload" && kind?.key === "sheet" && !busy && create.isError && word.emptyPage && <div className="flex items-center gap-2 px-4 pb-2 text-xs">
      <span role="status" className="min-w-0 flex-1 text-muted-foreground">{discardError ?? "The empty Sheet was created and the workbook was not stored in it."}</span>
      <Button type="button" size="sm" variant="outline" className="h-7 text-xs" disabled={discarding} onClick={() => void discardEmpty()}>{discarding ? "Deleting…" : "Delete the empty Sheet"}</Button>
    </div>}
    <CreateSurfaceFooter
      hint={kind?.key === "docs" ? "Write together · versions" : kind?.make === "canvas" ? "Collaborative canvas · versions" : kind?.make === "edit" ? "One editor at a time · versions" : panels ? "Panels · no versions" : "Versions · comments for the agent"}
      onCancel={busy ? undefined : close} guardCancel={false}
      primaryLabel={primaryLabel} primaryDisabled={!canSubmit} busy={busy} onPrimary={() => void submit()} />
  </CreateSurface>
}
