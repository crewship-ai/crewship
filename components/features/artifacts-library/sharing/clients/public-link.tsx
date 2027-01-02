"use client"

import { useId, useState } from "react"
import Link from "next/link"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Button } from "@/components/ui/button"
import { StatusPill } from "@/components/ui/status-pill"
import { Switch } from "@/components/ui/switch"
import { useSessionSafe } from "@/hooks/use-auth"
import { useWorkspace } from "@/hooks/use-workspace"
import { copyToClipboard } from "@/lib/clipboard"
import { isAdminTier } from "@/lib/permissions/tiers"
import { ClientLinksError, linksMessage, readPublicLink, turnOffPublicLink, turnOnPublicLink, type AppPlace, type PublicLink as PublicLinkState, type PublicLinkShows } from "@/lib/pages/client-links"

const keyOf = (user: string, workspaceId: string, slug: string) => ["artifact-clients", user, workspaceId, slug, "public"]

/** Whether anyone with the link can see the App. Refused to those who may not see its clients. */
export function usePublicLink(workspaceId: string, slug: string, enabled: boolean) {
  const user = useSessionSafe()?.data?.user?.id ?? ""
  return useQuery({ queryKey: keyOf(user, workspaceId, slug), enabled, retry: false, gcTime: 0, queryFn: ({ signal }) => readPublicLink({ workspaceId, slug }, signal) })
}

const many = (count: number, one: string, more: string) => count === 0 ? "" : `${count} ${count === 1 ? one : more}`

function Shows({ shows: { version, lists, pictures, documents } }: { shows: PublicLinkShows }) {
  const counts = [many(lists, "list", "lists"), many(pictures, "picture", "pictures")].filter(Boolean).join(" and ")
  return <>
    <p>They see version {version}{counts && `: ${counts}`}{documents.length > 0 ? `${counts ? ", and" : ", with"} these documents:` : "."}</p>
    {documents.length > 0 && <ul className="list-disc pl-5 font-medium [overflow-wrap:anywhere]">{documents.map(path => <li key={path}>{path}</li>)}</ul>}
  </>
}

/** What the owner agreed to for clients says nothing about everyone, so each file is asked about again. */
function Confirm({ files, accepted, onAccept }: { files: readonly { path: string; message?: string }[]; accepted: readonly string[]; onAccept: (accepted: string[]) => void }) {
  return <ul aria-label="Files to confirm for everyone" className="grid gap-1">{files.map(({ path, message }) => <li key={path} className="[overflow-wrap:anywhere]">
    {message && <span className="block"><span className="font-medium">{path}</span>: {message}</span>}
    <label className="flex items-center gap-2 py-1 text-foreground coarse:min-h-[44px]">
      <input type="checkbox" className="size-4 shrink-0 accent-primary" checked={accepted.includes(path)} onChange={event => onAccept(event.target.checked ? [...accepted, path] : accepted.filter(other => other !== path))} />
      <span className="min-w-0">I have checked {path}. Anyone with the link may get it as it is.</span>
    </label></li>)}</ul>
}

/**
 * One switch: anyone with the link sees what clients see, without a sign-in.
 * Turning it on asks first and names every document; turning it off is at once
 * and for good, because the next link has another address. What somebody has open
 * stays on their screen until their page asks again.
 */
export function PublicLink({ at, link, owner, takeBack, approved }: { at: AppPlace; link: PublicLinkState; /** Only the owner of the App turns it on. */ owner: boolean; takeBack: boolean; /** Clients see a release now. */ approved: boolean }) {
  const user = useSessionSafe()?.data?.user?.id ?? ""
  const queries = useQueryClient()
  const [asking, setAsking] = useState(false)
  const [copied, setCopied] = useState(false)
  const [accepted, setAccepted] = useState<string[]>([])
  const { role } = useWorkspace()
  const label = useId()
  const change = useMutation({
    mutationFn: (release: number | null) => release === null ? turnOffPublicLink(at) : turnOnPublicLink(at, release, accepted),
    onSuccess: (state: PublicLinkState) => { setAsking(false); setCopied(false); setAccepted([]); queries.setQueryData(keyOf(user, at.workspaceId, at.slug), state) },
    // What was asked about may have changed, so the next question is about what there is now.
    onError: error => {
      // The same question goes on, with the files it has to name.
      if (error instanceof ClientLinksError && error.code === "public_link_pictures") return
      setAsking(false); setAccepted([])
      void queries.invalidateQueries({ queryKey: keyOf(user, at.workspaceId, at.slug) })
    },
  })
  if (link.state === "off" && !owner) return null
  if (link.state === "off" && !link.enabled) return <p className="border-t pt-3 text-xs text-muted-foreground">Public links are turned off in this workspace, so only people with access and clients with their own link can open this App. {isAdminTier(role)
    ? <>You can turn them on in <Link className="underline underline-offset-2" href="/settings?tab=general&card=public-links">Settings › General</Link>.</> : "An owner or admin of the workspace can turn them on in Settings › General."}</p>
  const on = link.state !== "off", shows = link.shows
  const stopped = change.error instanceof ClientLinksError ? change.error.pictures : []
  const asked = stopped.filter(picture => picture.can_accept), stuck = stopped.length > asked.length
  // On, the files that wait are known before anybody asks.
  const waiting = link.unconfirmed ?? []
  const address = link.url ? new URL(link.url, window.location.origin) : null
  const here = address !== null && ["localhost", "127.0.0.1", "[::1]"].includes(address.hostname)

  return <div className="grid gap-2 border-t pt-3">
    <div className="flex items-center gap-2">
      <p id={label} className="min-w-0 flex-1 font-medium">Anyone with the link</p>
      {on && <StatusPill tone="warn" label="Public" />}
      <Switch checked={on} aria-labelledby={label} disabled={change.isPending || (on ? !takeBack : !approved || !shows)}
        onCheckedChange={next => { change.reset(); setAccepted([]); if (next) setAsking(true); else change.mutate(null) }} />
    </div>
    {!on && !asking && <p className="text-xs text-muted-foreground">{!approved ? "Review and approve what clients see first. Anyone with the link would see the same." : !shows ? "This App has only forms, and a public link leaves them out." : "Off. Only people with access and clients with their own link can open this App."}</p>}
    {!on && asking && shows && <div role="group" aria-label="Make this App public" className="grid gap-2 rounded-md border p-3 text-xs">
      <p className="text-sm font-semibold">Anyone with the link can see this App</p>
      <p>No sign-in is needed, and people can pass the link on. You won’t see who opened it.</p>
      <Shows shows={shows} />
      {(shows.agent_entries ?? 0) > 0 && <p className="font-medium">{shows.agent_entries === 1 ? "One entry was" : `${shows.agent_entries} entries were`} written by an agent. Only clients could see {shows.agent_entries === 1 ? "it" : "them"} so far.</p>}
      {shows.incomplete_data && <p className="font-medium">The last refresh of a chart in this App did not finish, so its data may be incomplete.</p>}
      <p>New entries appear here too; what an agent writes from now on waits until you show it. Forms and messages are left out.</p>
      <p className="font-medium">Each version you approve for clients later is shown to everyone too, with every file and price in it.</p>
      {asked.length > 0 && <Confirm files={asked} accepted={accepted} onAccept={setAccepted} />}
      <div className="flex flex-wrap justify-end gap-2">
        <Button type="button" size="sm" variant="ghost" className="coarse:min-h-[44px]" onClick={() => { change.reset(); setAsking(false); setAccepted([]) }}>Cancel</Button>
        <Button type="button" size="sm" className="coarse:min-h-[44px]" disabled={change.isPending || stuck || asked.some(picture => !accepted.includes(picture.path))} onClick={() => change.mutate(shows.release)}>{change.isPending ? "Making public…" : "Make public"}</Button>
      </div>
    </div>}
    {on && <>
      {address && <div className="flex min-w-0 items-center gap-2">
        <input readOnly aria-label="Public link" value={address.href} onFocus={event => event.target.select()} className="h-8 min-w-0 flex-1 rounded-md border bg-transparent px-2 text-xs" />
        <Button type="button" size="sm" variant="secondary" className="coarse:min-h-[44px]" aria-label="Copy the public link" onClick={() => void copyToClipboard(address.href).then(setCopied)}>{copied ? "Copied" : "Copy"}</Button>
      </div>}
      <p className="text-xs text-muted-foreground">{link.state === "paused" ? `The link opens nothing now, because ${link.enabled ? "the App is archived" : "public links are turned off in this workspace"}. It works again after that changes.`
        : "Works without a sign-in until you turn it off. Each version you approve for clients is shown here too. After you turn it off, nothing more is sent; a page that is open can show what it has until it asks again."} The next link will have another address.</p>
      {here && <p className="text-xs text-warn">This link works only on this computer.</p>}
      {shows && link.state === "on" && <div className="grid gap-1 text-xs text-muted-foreground"><Shows shows={shows} /></div>}
      {owner && link.state === "on" && waiting.length > 0 && <div role="group" aria-label="Files that wait for you" className="grid justify-items-start gap-2 rounded-md border p-3 text-xs">
        <p>Clients get {waiting.length === 1 ? "this file" : "these files"}, and anyone with the link does not. {waiting.length === 1 ? "It" : "They"} can show where {waiting.length === 1 ? "it was" : "they were"} made, so you decide about everyone separately.</p>
        <Confirm files={waiting.map(path => ({ path }))} accepted={accepted} onAccept={setAccepted} />
        <Button type="button" size="sm" variant="secondary" className="coarse:min-h-[44px]" disabled={change.isPending || !link.release || waiting.some(path => !accepted.includes(path))} onClick={() => change.mutate(link.release ?? 0)}>Show to everyone</Button>
      </div>}
    </>}
    {change.error && <p role="alert" className="text-xs text-destructive">{linksMessage(change.error, "Nothing was changed.")}</p>}
  </div>
}
