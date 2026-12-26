"use client"

import { useState, type ReactNode } from "react"
import { useQuery } from "@tanstack/react-query"
import { ArtifactRequestError, previewArtifactShare, type ShareArtifactBody, type ShareOpening, type ShareOpeningLink } from "@/components/features/chat/artifact-context/projects/client"
import { Button } from "@/components/ui/button"
import { useSessionSafe } from "@/hooks/use-auth"

/** Named at once; the rest is a count that opens. */
const NAMED = 5

function Who({ opening, from }: { opening: ShareOpening; from: number }) {
  const rows = from ? opening.subjects.slice(from) : opening.subjects.slice(0, NAMED)
  return <ul aria-label={from ? "More who can open it" : "Who can open it"} className="mt-1.5 grid max-h-40 gap-1 overflow-auto">
    {rows.map((row, index) => <li key={index} className="flex min-w-0 flex-wrap gap-x-2">
      <span className="min-w-0 flex-1 break-words">{row.type === "crew" ? `Crew ${row.label}` : row.type === "agent" ? `Agent ${row.label}` : row.label}</span>
      <span className="text-muted-foreground">{[row.canEdit ? "Can edit" : row.canComment ? "Can comment" : "Can view",
        ...(row.sees === "latest" && opening.latestVersion !== opening.version ? [`sees the latest, v${opening.latestVersion}`] : []),
        ...(row.viaFolder ? ["through the folder"] : [])].join(" · ")}</span>
    </li>)}
  </ul>
}

function Links({ kind, links, keep, locked, onKeep }: { kind: "public" | "client"; links: ShareOpeningLink[]; keep: boolean; locked: boolean; onKeep: (keep: boolean) => void }) {
  if (!links.length) return null
  const one = links.length === 1
  return <div data-share-links={kind} className="rounded-md border p-2 text-xs">
    <p>{keep ? `${one ? `This ${kind} link works` : `These ${kind} links work`} again:` : `${one ? `This ${kind} link from before is` : `These ${kind} links from before are`} turned off for good:`}</p>
    <ul className="list-disc pl-4">{links.map((link, index) => <li key={index} className="break-words">{link.label || "Anyone with the link"}{link.expiresAt && `, until ${new Date(link.expiresAt).toLocaleDateString()}`}</li>)}</ul>
    <label className="mt-1.5 flex items-center gap-2 coarse:min-h-[44px]"><input type="checkbox" checked={keep} disabled={locked} onChange={event => onKeep(event.target.checked)} />{one ? `Keep this ${kind} link` : `Keep these ${kind} links`}</label>
  </div>
}

/**
 * Who a private artifact opens to with this version. `body` is null until the server has said it, for exactly
 * the links chosen now, so nobody shares with people they were not told about. A new `round` asks again from
 * nothing. The choice of links belongs to this one question: mount it anew for another person or version.
 */
export function useShareOpening(workspaceId: string, slug: string, base: number, version: number, round: number, locked: boolean): { body: ShareArtifactBody | null; notice: ReactNode } {
  const userId = useSessionSafe()?.data?.user?.id ?? ""
  const [keepPublic, setKeepPublic] = useState(false)
  const [keepClient, setKeepClient] = useState(false)
  const plain = { base_version: base, version }
  const chosen = { ...plain, ...(keepPublic && { keep_public_links: true }), ...(keepClient && { keep_client_links: true }) }
  const query = useQuery({
    queryKey: ["artifact-share-opening", workspaceId, userId, slug, base, version, round, keepPublic, keepClient],
    queryFn: ({ signal }) => previewArtifactShare(workspaceId, slug, chosen, signal),
    // Every question asks the server; the token refuses a list that is old by the time it is confirmed.
    retry: false, gcTime: 0, staleTime: Infinity, refetchOnWindowFocus: false, refetchOnReconnect: false,
    // Only so that the link just chosen stays under the pointer; its list of people is never shown.
    placeholderData: (previous, query) => query?.queryKey[6] === round ? previous : undefined,
  })
  const links = (opening: ShareOpening) => <>
    <Links kind="public" links={opening.publicLinks} keep={keepPublic} locked={locked} onKeep={setKeepPublic} />
    <Links kind="client" links={opening.clientLinks} keep={keepClient} locked={locked} onKeep={setKeepClient} />
  </>
  if (query.isFetching || query.isPlaceholderData || query.isPending) return { body: null, notice: <>
    <p role="status" className="text-xs text-muted-foreground">Checking who can open it…</p>
    {query.isPlaceholderData && query.data && links(query.data)}
  </> }
  if (query.isError) {
    const newer = query.error instanceof ArtifactRequestError && query.error.code === "artifact_version_conflict"
    return { body: null, notice: <div role="alert" className="flex flex-wrap items-center gap-2 text-xs text-destructive">
      <span className="min-w-0 flex-1">{newer ? "Someone saved a newer version meanwhile. Check it before you share." : "Who can open this artifact could not be checked, so it can’t be shared now."}</span>
      <Button type="button" size="sm" variant="outline" className="coarse:min-h-[44px]" onClick={() => void query.refetch()}>Try again</Button>
    </div> }
  }
  const opening = query.data
  if (!opening.endsPrivate) return { body: plain, notice: null }
  // Whoever edits through a crew is not listed one by one, so it is said once for all.
  const crewEdits = opening.withheldCanEdit || opening.subjects.some(row => row.type === "crew" && row.canEdit)
  const nobody = opening.subjects.length === 0 && !opening.withheldCrews && opening.folderAgents === "none" && !(keepPublic && opening.publicLinks.length) && !(keepClient && opening.clientLinks.length)
  return { body: { ...chosen, confirm: true, review_token: opening.reviewToken }, notice: <>
    <p data-share-ends-private>This artifact stops being private.</p>
    <div data-share-opening className="rounded-md border p-2 text-xs">
      <p className="font-medium">{nobody ? "Nobody new can open it yet" : "What sharing opens"}</p>
      {opening.subjects.length > 0 && <Who opening={opening} from={0} />}
      {opening.subjects.length > NAMED && <details>
        <summary className="cursor-pointer text-muted-foreground coarse:py-3.5">and {opening.subjects.length - NAMED} more</summary>
        <Who opening={opening} from={NAMED} />
      </details>}
      {opening.withheldCrews && <p className="mt-1">One or more crews you can’t see. Their members can open it{opening.withheldCanEdit ? " and some can edit" : ""}, also people listed here with fewer rights.</p>}
      {crewEdits && opening.latestVersion !== opening.version && <p className="mt-1">Editors may also see the latest version, v{opening.latestVersion}.</p>}
      {opening.folderAgents !== "none" && <p className="mt-1 text-muted-foreground">By the rule of {opening.folder ? `the folder ${opening.folder}` : "its folder"}, agents of the folder’s crew can read it{opening.folderAgents === "propose" ? " and propose changes" : ""}.</p>}
    </div>
    {links(opening)}
  </> }
}
