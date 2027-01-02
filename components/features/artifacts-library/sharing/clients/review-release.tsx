"use client"

import { lazy, Suspense, useEffect, useId, useState, type ReactNode } from "react"
import { useMutation, useQuery } from "@tanstack/react-query"
import { fetchArtifactProject } from "@/components/features/chat/artifact-context/projects/client"
import { Button } from "@/components/ui/button"
import { fmtSize } from "@/lib/file-format"
import { checkApp } from "@/lib/pages/app-kit/check"
import { WORDS } from "@/lib/pages/app-kit/language"
import { namesOf, type AppNames } from "@/lib/pages/app-kit/names"
import { approveRelease, ClientLinksError, linksMessage, type AppPlace, type ApprovedRelease, type ClientChoice, type ClientDrawing, type ClientOffer, type ClientPicture } from "@/lib/pages/client-links"
import { NotSeen } from "./not-seen"
import { previewQuery } from "./preview-query"

const ClientPreview = lazy(() => import("./client-preview"))

interface ReviewProps { at: AppPlace; current: ApprovedRelease | null; offer: ClientOffer; /** Anyone with the public link sees each release too. */ everyone?: boolean; onClose: () => void; onChanged: () => void }

/** One thing a client may see or not, by the list it is in. */
const idOf = (kind: "field" | "form" | "file", ...name: string[]) => JSON.stringify([kind, ...name])

interface Item { id: string; label: string; note?: string; /** The App itself draws it. */ shown: boolean }
interface Group { key: string; title: string; note?: string; items: Item[] }

const sentence = (text: string) => text.charAt(0).toUpperCase() + text.slice(1)
/** "sent_at" as "Sent at". */
const spoken = (name: string) => sentence(name.replace(/[_-]+/g, " ").trim()) || name

/** The offer of the server in the words of the App. Where the App has none, the label says what the field is for and the technical name is beside it. */
function groupsOf(offer: ClientOffer, names: AppNames | null): { data: Group[]; forms: Item[]; files: Item[] } {
  const data = Object.keys(offer.collections).map((name): Group => {
    const known = names?.collections.get(name)
    // In the order the App shows them.
    const place = [...(known?.fields.keys() ?? [])]
    const fields = [...offer.collections[name]].sort((a, b) => place.indexOf(a) - place.indexOf(b))
    const items = fields.map((field): Item => {
      const said = known?.fields.get(field)
      const own = said?.labels.join(" / ")
      return { id: idOf("field", name, field), label: own || (!names ? field : said?.use ? sentence(said.use) : spoken(field)), shown: said?.shown === true,
        note: own || !names ? undefined : [field, said && !said.shown && "not shown, only puts the rows in order"].filter(Boolean).join(" · ") }
    })
    // The same words twice say nothing, so there the technical name helps.
    const labels = items.map(item => item.label)
    for (const [index, item] of items.entries()) if (labels.indexOf(item.label) !== labels.lastIndexOf(item.label)) item.note ??= fields[index]
    items.sort((a, b) => Number(b.shown) - Number(a.shown))
    const title = known?.titles.join(", ") || (names ? spoken(name) : name), screens = known?.screens.filter(screen => screen !== title) ?? []
    return { key: name, title, note: screens.length ? `On ${screens.length === 1 ? "the screen" : "the screens"} ${screens.map(screen => `“${screen}”`).join(", ")}` : undefined, items }
  })
  for (const group of data) if (data.some(other => other !== group && other.title === group.title)) group.note = [group.note, group.key].filter(Boolean).join(" · ")
  const order = [...(names?.collections.keys() ?? [])]
  data.sort((a, b) => order.indexOf(a.key) - order.indexOf(b.key))
  const pictures = [...(names?.collections.values() ?? [])].some(({ fields }) => [...fields.values()].some(({ use }) => use.startsWith("picture")))
  return {
    data, forms: offer.forms.map(form => ({ id: idOf("form", form.id), label: form.title, shown: true })),
    files: offer.files.map(file => {
      const drawing = /\.dxf$/i.test(file.path), name = names?.files.get(file.path)
      const why = drawing ? "original drawing" : file.used ? "" : pictures && file.media_type.startsWith("image/") ? "only the data can name it" : "not used in the App"
      return { id: idOf("file", file.path), label: name || file.path, shown: file.used && !drawing, note: [name && file.path, why, fmtSize(file.size)].filter(Boolean).join(" · ") }
    }),
  }
}

/** What was approved before, as far as this version still has it. */
function approvedBefore(current: ApprovedRelease | null): Set<string> {
  if (!current) return new Set()
  return new Set([
    ...Object.entries(current.collections).flatMap(([name, fields]) => fields.map(field => idOf("field", name, field))),
    ...current.forms.map(id => idOf("form", id)), ...current.files.map(path => idOf("file", path)),
  ])
}

const SAID = WORDS.en.drawing
/** What the owner has to know about a drawing, or nothing. A ready one with a gap may still be approved. */
function drawingNotes({ state, reason = "", dimensions = [], unchecked_dimensions: unchecked = 0, missing = {} }: ClientDrawing): string[] {
  if (state === "pending") return ["Still being prepared for clients."]
  if (state !== "ready") return [
    SAID.why[state === "unavailable" ? "unavailable" : reason] ?? "Clients can’t get this drawing. Attach a PDF instead.",
    ...(dimensions.length ? [SAID.wrong(dimensions.map(({ kind, value, layer }) => SAID.dimension(SAID.kinds[kind] ?? "", value, layer).trim()).join(", "))] : []),
  ]
  const gone = Object.entries(missing).filter(([, count]) => count > 0)
  return [
    unchecked > 0 && `${unchecked} ${unchecked === 1 ? "dimension" : "dimensions"} could not be checked. Compare ${unchecked === 1 ? "it" : "them"} with the original before you approve.`,
    gone.length > 0 && `Not in what clients see: ${gone.map(([kind, count]) => `${SAID.missing[kind] ?? SAID.missing.other} (${count})`).join(", ")}.`,
  ].filter(note => note !== false)
}

function Drawings({ drawings }: { drawings: readonly ClientDrawing[] }) {
  return <ul aria-label="Drawings" className="grid gap-1.5 text-xs">{drawings.map(drawing => <li key={drawing.path}>
    <p className="break-words font-medium">{drawing.title || drawing.path}</p>
    {drawingNotes(drawing).map(note => <p key={note} className={drawing.state === "pending" ? "text-muted-foreground" : drawing.state === "ready" ? "text-warn" : "text-destructive"}>{note}</p>)}
  </li>)}</ul>
}

/**
 * The files that stopped the approval. One that can't be cleaned, such as a
 * GIF, stops the rest too, until it is left out or replaced. A video or a
 * document goes to clients as it is only when the owner says so here.
 */
function Pictures({ pictures, cleaning, onContinue }: { pictures: readonly ClientPicture[]; /** The owner has agreed to it already. */ cleaning: boolean; onContinue: (without: string[], clean: boolean, accepted: string[]) => void }) {
  const [accepted, setAccepted] = useState<readonly string[]>([])
  const stuck = pictures.filter(picture => !picture.can_clean && !accepted.includes(picture.path)).map(picture => picture.path)
  const cleans = cleaning || pictures.some(picture => picture.can_clean)
  const copies = "Crewship can make a new shared version with clean copies, at most 2560 pixels wide or high. Earlier versions keep the originals; clients can’t open them."
  return <div className="grid justify-items-start gap-1.5">
    <ul aria-label="Files with a location" className="grid gap-1">{pictures.map(({ path, message, can_accept }) => <li key={path} className="[overflow-wrap:anywhere]"><span className="font-medium">{path}</span>{message && <span className="block">{message}</span>}
      {can_accept && <label className="flex items-center gap-2 py-1 text-foreground coarse:min-h-[44px]">
        <input type="checkbox" className="size-4 shrink-0 accent-primary" checked={accepted.includes(path)} onChange={event => setAccepted(event.target.checked ? [...accepted, path] : accepted.filter(other => other !== path))} />
        <span className="min-w-0">I have checked {path}. Clients may get it as it is.</span>
      </label>}</li>)}</ul>
    {stuck.length > 0 ? <>
      <p>{stuck.length === 1 ? "One file" : `${stuck.length} files`} can’t be cleaned. Leave {stuck.length === 1 ? "it" : "them"} out, and clients see an empty place where the App shows {stuck.length === 1 ? "it" : "them"}. Or replace {stuck.length === 1 ? "it" : "them"} in the App and share the new version.</p>
      {cleans && <p className="text-muted-foreground">{copies}</p>}
      <Button type="button" size="sm" variant="secondary" className="h-auto min-h-8 whitespace-normal coarse:min-h-[44px]" onClick={() => onContinue(stuck, cleans, [...accepted])}>{cleans ? "Leave out, remove other locations and continue" : "Leave out and continue"}</Button>
    </> : <>
      {cleans && <p className="text-muted-foreground">{copies}</p>}
      <Button type="button" size="sm" variant="secondary" className="coarse:min-h-[44px]" onClick={() => onContinue([], cleans, [...accepted])}>{cleans ? "Remove location and continue" : "Continue"}</Button>
    </>}
  </div>
}

/** Asks for the names first, so they do not change under the hand of the person choosing. */
export function ReviewRelease(props: ReviewProps) {
  const { at, offer } = props
  const names = useQuery({
    queryKey: ["artifact-client-names", at.workspaceId, at.slug, offer.version], retry: false, gcTime: 0, staleTime: Infinity, refetchOnWindowFocus: false,
    queryFn: async ({ signal }) => { const { app } = checkApp((await fetchArtifactProject(at.workspaceId, at.slug, offer.version, signal)).manifest.files); return app && namesOf(app) },
  })
  return names.isPending ? <p role="status" className="text-xs text-muted-foreground">Loading…</p> : <Choice {...props} names={names.data ?? null} />
}

/** Asks the server once the owner stops ticking, and says nothing of an older choice meanwhile. */
function ChoiceNotSeen({ at, version, choice }: { at: AppPlace; version: number; choice: ClientChoice }) {
  const now = JSON.stringify(choice)
  const [asked, setAsked] = useState(now)
  useEffect(() => {
    const timer = setTimeout(() => setAsked(now), 400)
    return () => clearTimeout(timer)
  }, [now])
  const { data, isError } = useQuery(previewQuery(at, version, JSON.parse(asked) as ClientChoice))
  if (isError && asked === now) return <p className="text-xs text-muted-foreground">What clients don’t see could not be listed. Open the preview to check.</p>
  if (!data || asked !== now) return <p role="status" className="text-xs text-muted-foreground">Checking what clients don’t see…</p>
  return <NotSeen left={data.not_seen} />
}

/**
 * The choice of what clients see. The first time nothing is ticked; later the
 * last choice is, and what it did not have is marked and left for the owner.
 */
function Choice({ at, current, offer, everyone = false, names: called, onClose, onChanged }: ReviewProps & { names: AppNames | null }) {
  const [before] = useState(() => approvedBefore(current))
  const [ticked, setTicked] = useState(before)
  const [preview, setPreview] = useState(false)
  const waiting = useId()
  const names = Object.keys(offer.collections).sort()
  const choice: ClientChoice = {
    collections: Object.fromEntries(names.map(name => [name, offer.collections[name].filter(field => ticked.has(idOf("field", name, field)))] as const).filter(([, fields]) => fields.length)),
    forms: offer.forms.map(form => form.id).filter(id => ticked.has(idOf("form", id))),
    files: offer.files.map(file => file.path).filter(path => ticked.has(idOf("file", path))),
  }
  const approve = useMutation({ mutationFn: ({ clean, without = [], accepted }: { clean: boolean; without?: string[]; accepted?: string[] }) => approveRelease(at, current?.release ?? 0, offer.version, { ...choice, files: choice.files.filter(path => !without.includes(path)) }, clean, accepted), onSuccess: () => { onChanged(); onClose() },
    onError: error => { if (error instanceof ClientLinksError && (error.code === "client_release_changed" || error.code === "client_drawings_not_ready")) onChanged() } })
  const set = (ids: string[], on: boolean) => { approve.reset(); setTicked(old => { const next = new Set(old); for (const id of ids) if (on) next.add(id); else next.delete(id); return next }) }

  // The owner first sees what each finished drawing lacks. The server refuses the others anyway.
  const states = offer.drawings?.map(drawing => drawing.state) ?? []
  const waits = states.some(state => state === "refused" || state === "unavailable") ? "This version can’t be approved until every drawing in it can be shown to clients."
    : states.includes("pending") ? "A drawing is still being prepared. You can approve once you see the result here." : ""
  const { data, forms, files } = groupsOf(offer, called)
  const everything = [...data.flatMap(part => part.items), ...forms, ...files].filter(item => item.shown).map(item => item.id)

  const group = (title: string, items: Item[], note?: ReactNode, key = title) => {
    const all = items.every(item => ticked.has(item.id))
    return <fieldset key={key} className="grid min-w-0 gap-1 rounded-md border p-2">
      <legend className="px-1 text-xs font-semibold">{title}</legend>
      {note && <p className="break-words text-xs text-muted-foreground">{note}</p>}
      {items.length > 1 && <Button type="button" size="sm" variant="ghost" className="justify-self-start coarse:min-h-[44px]" aria-label={`${all ? "Clear" : "Select all"}: ${title}`} onClick={() => set(items.map(item => item.id), !all)}>{all ? "Clear" : "Select all"}</Button>}
      {items.map(item => <label key={item.id} className="flex min-w-0 items-center gap-2 py-1 text-xs coarse:min-h-[44px]">
        <input type="checkbox" className="size-4 shrink-0 accent-primary" checked={ticked.has(item.id)} onChange={event => set([item.id], event.target.checked)} />
        <span className="min-w-0 [overflow-wrap:anywhere]">{item.label}{item.note && <span className="block text-micro text-muted-foreground">{item.note}</span>}</span>
        {current && !before.has(item.id) && <span className="shrink-0 rounded-full border px-1.5 text-micro">New</span>}
      </label>)}
    </fieldset>
  }
  const pictures = approve.error instanceof ClientLinksError ? approve.error.pictures : []
  const nothing = !Object.keys(choice.collections).length && !choice.forms.length && !choice.files.length
  return <div className="grid gap-3">
    <p>Choose what clients see in version {offer.version}. Clients read the texts of the App. Blocks without an approved field and forms you don’t select are left out.</p>
    {everyone && <p className="rounded-md border p-2 text-xs text-warn">This App is public. Anyone with the link sees what you approve here too, with every file and price in it, but no forms. A file that can show where it was made waits until you confirm it for everyone.</p>}
    {called ? everything.length > 0 && <div className="grid justify-items-start gap-1">
      <Button type="button" size="sm" variant="secondary" className="coarse:min-h-[44px]" onClick={() => set(everything, true)}>Select everything the App shows</Button>
      <p className="text-xs text-muted-foreground">Original drawings, files the App does not use and data it does not show stay as they are.</p>
    </div> : <p className="text-xs text-warn">The names used in the App could not be loaded, so you see technical names.</p>}
    {data.map(part => group(part.title, part.items, part.note, part.key))}
    {forms.length > 0 && group("Forms clients can answer", forms)}
    {files.length > 0 && group("Files", files)}
    {offer.drawings && offer.drawings.length > 0 && <section className="grid gap-1.5 rounded-md border p-2">
      <h4 className="text-xs font-semibold">Drawings in the App</h4>
      <p className="text-xs text-muted-foreground">Clients see each drawing as a PDF. They get the original only when you select it under Files.</p>
      <Drawings drawings={offer.drawings} />
    </section>}
    {nothing && <p className="text-xs text-muted-foreground">Nothing is selected, so clients see only the texts of the App.</p>}
    {approve.error && <div role="alert" className="grid gap-1.5 text-xs text-destructive"><p>{linksMessage(approve.error, "Nothing was approved.")}</p>
      {approve.error instanceof ClientLinksError && approve.error.drawings.length > 0 && <Drawings drawings={approve.error.drawings} />}
      {pictures.length > 0 && <Pictures pictures={pictures} cleaning={approve.variables?.clean === true}
        onContinue={(without, clean, accepted) => { set(without.map(path => idOf("file", path)), false); approve.mutate({ clean, without, accepted: [...approve.variables?.accepted ?? [], ...accepted] }) }} />}</div>}
    <ChoiceNotSeen at={at} version={offer.version} choice={choice} />
    <p id={waiting} role="status" className="text-xs text-muted-foreground empty:hidden">{waits}</p>
    <div className="flex flex-wrap justify-end gap-2">
      <Button type="button" size="sm" variant="ghost" className="coarse:min-h-[44px]" onClick={onClose}>Cancel</Button>
      <Button type="button" size="sm" variant="secondary" className="coarse:min-h-[44px]" onClick={() => setPreview(true)}>Preview as client</Button>
      <Button type="button" size="sm" className="coarse:min-h-[44px]" disabled={approve.isPending || waits !== ""} aria-describedby={waits ? waiting : undefined} onClick={() => approve.mutate({ clean: false })}>{approve.isPending ? "Approving…" : `Approve version ${offer.version}`}</Button>
    </div>
    {preview && <Suspense fallback={null}><ClientPreview at={at} version={offer.version} choice={choice} onClose={() => setPreview(false)} /></Suspense>}
  </div>
}
