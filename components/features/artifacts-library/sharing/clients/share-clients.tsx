"use client"

import { useState } from "react"
import Link from "next/link"
import { useQuery, useQueryClient } from "@tanstack/react-query"
import { Button } from "@/components/ui/button"
import { useSessionSafe } from "@/hooks/use-auth"
import { useWorkspace } from "@/hooks/use-workspace"
import { fetchArtifactProject } from "@/components/features/chat/artifact-context/projects/client"
import { drawingMayCome } from "@/lib/pages/drawing-preview"
import { isAppKit } from "@/lib/pages/app-kit/check"
import { isAdminTier } from "@/lib/permissions/tiers"
import { ClientLinksError, readPeople, readRelease } from "@/lib/pages/client-links"
import { AddClients } from "./add-clients"
import { ClientList } from "./client-list"
import { PublicLink, usePublicLink } from "./public-link"
import { ReviewRelease } from "./review-release"

const codeOf = (error: unknown) => error instanceof ClientLinksError ? error.code : ""

/** What Share says about clients in its last line; asks the server the same question as the section. */
export function useClientPeople(workspaceId: string, slug: string, enabled: boolean) {
  const user = useSessionSafe()?.data?.user?.id ?? ""
  // Every reader of the App can open Share; for those who may not see clients this is refused and nothing shows.
  return useQuery({ queryKey: ["artifact-clients", user, workspaceId, slug, "people"], enabled, retry: false, gcTime: 0, queryFn: ({ signal }) => readPeople({ workspaceId, slug }, signal) })
}

/**
 * Links with which named people without an account open an App. The owner
 * chooses what they see and sends the links; people with Edit read what came
 * back; administrators can also take a link away. When the workspace turns
 * client links off, what exists can still be revoked and deleted.
 */
export function ShareClients({ workspaceId, slug, shared, privateApp, mine }: { workspaceId: string; slug: string; shared: number; privateApp: boolean; /** The person who shares owns the App. */ mine: boolean }) {
  const user = useSessionSafe()?.data?.user?.id ?? ""
  const { role } = useWorkspace()
  const queries = useQueryClient()
  const at = { workspaceId, slug }
  const key = ["artifact-clients", user, workspaceId, slug]
  const people = useClientPeople(workspaceId, slug, true)
  const release = useQuery({
    // Turned off, there is nothing to ask for: the server would refuse.
    queryKey: [...key, "release", shared], enabled: !people.isPending && people.data?.links_enabled !== false, retry: false, gcTime: 0, queryFn: ({ signal }) => readRelease(at, signal),
    // Asking also makes the server prepare the drawings.
    refetchInterval: ({ state }) => state.data?.shared.drawings?.some(drawingMayCome) ? Math.min(2000 + 1000 * state.dataUpdateCount, 15_000) : false,
  })
  const off = people.data?.links_enabled === false || codeOf(release.error) === "client_links_disabled"
  const mayTurnOn = isAdminTier(role)
  // Turned off, the server says nothing about the App, so its own files say whether it is made of blocks.
  const blocks = useQuery({ queryKey: [...key, "blocks", shared], enabled: off && (mine || mayTurnOn), retry: false, gcTime: 0, queryFn: async ({ signal }) => isAppKit((await fetchArtifactProject(workspaceId, slug, shared || undefined, signal)).manifest) })
  const anyone = usePublicLink(workspaceId, slug, true)
  const [reviewing, setReviewing] = useState(false)
  const again = () => queries.invalidateQueries({ queryKey: key })

  if (people.isPending || release.isLoading) return null
  const clients = people.data?.clients ?? []
  const current = release.data?.current ?? null, offer = release.data?.shared
  // Not an App of blocks, not turned on, or not for this person.
  if (!clients.length && !current && !offer?.supported && !blocks.data && (anyone.data?.state ?? "off") === "off") return null
  const owner = Boolean(release.data)
  const live = current?.in_use ? current : null

  return <section aria-label="Client links" className="mb-4 grid gap-3 rounded-card border p-3 text-sm">
    <div className="grid gap-1">
      <h3 className="font-semibold">Client links</h3>
      <p className="text-xs text-muted-foreground">People without an account open this App with their own link, answer its forms and write to you.</p>
      {off && <p className="text-xs">Client links are turned off in this workspace. {mayTurnOn ? <>You can turn them on in <Link className="underline underline-offset-2" href="/settings?tab=general&card=client-links">Settings › General</Link>.</> : "An owner or admin of the workspace can turn them on in Settings › General."}{clients.length > 0 && " Until then nobody can open the App with a link; links can still be revoked and data deleted."}</p>}
    </div>
    {owner && offer && (reviewing && offer.supported
      ? <ReviewRelease key={`${current?.release ?? 0}:${offer.version}`} at={at} current={current} offer={offer} everyone={(anyone.data?.state ?? "off") !== "off"} onClose={() => setReviewing(false)} onChanged={() => void again()} />
      : <div className="flex flex-wrap items-center gap-2">
        <p className="min-w-0 flex-1">{privateApp || offer.version === 0 ? "Share a version with the workspace first. Then you can choose what clients see."
          : !offer.supported ? "The shared version is not an App made of blocks, so it can’t be approved for clients."
          : !current ? "Clients see nothing yet."
          : !live ? "The App has a new owner. Clients see nothing until you approve it again."
          : live.version === offer.version ? `Clients see version ${live.version}.` : `Clients see version ${live.version}. Version ${offer.version} is shared with your team.`}</p>
        {offer.supported && !privateApp && <Button type="button" size="sm" variant="secondary" className="coarse:min-h-[44px]" onClick={() => setReviewing(true)}>{live?.version === offer.version ? "Change what clients see" : "Review and approve"}</Button>}
      </div>)}
    {owner && offer && !reviewing && !privateApp && (offer.supported || live) && <AddClients at={at} ready={Boolean(live)} mail={people.data?.email_configured === true} onChanged={() => void again()} />}
    {anyone.data && <PublicLink at={at} link={anyone.data} owner={owner} takeBack={owner || isAdminTier(role)} approved={Boolean(live) && !privateApp} />}
    {people.isError && owner && <p role="alert" className="text-xs text-destructive">The clients could not be listed. Close Share and open it again.</p>}
    {clients.length > 0 && <ClientList at={at} clients={clients} may={{ manage: owner && !off, takeBack: owner || isAdminTier(role), read: !off }} admin={people.data?.standing === "admin"} mail={people.data?.email_configured === true} onChanged={() => void again()} />}
  </section>
}
