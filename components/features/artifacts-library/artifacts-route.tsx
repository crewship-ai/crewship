"use client"

import { useSearchParams } from "next/navigation"
import dynamic from "next/dynamic"
import { Skeleton } from "@/components/ui/skeleton"
import { useGuardedRouter } from "@/hooks/use-navigation-guard"
import { usePageWorkspace } from "@/hooks/use-page-workspace"
import { useAccessMode } from "@/hooks/use-access-mode"
import { useAccessContext } from "@/components/features/restricted/access-notice"
import { ArtifactsLibrary } from "./artifacts-library"
import { RestrictedArtifacts } from "./restricted-artifacts"
import { filtersFromParams, filtersToParams } from "./library-filter"
import { versionPin } from "./library-items"

const DesignEditor = dynamic(() => import("@/components/features/artifacts-design/design-editor").then(module => module.DesignEditor), { ssr: false })

/** Where one artifact opens: its own address inside Artifacts, with the view it was opened from. */
export function artifactHref(id: string, params: URLSearchParams) {
  return `/artifacts/${encodeURIComponent(id)}${params.size ? `?${params}` : ""}`
}

/**
 * The Artifacts library. /artifacts is the library and
 * /artifacts/<id> one open artifact; the view and filters stay in their own
 * parameters next to the workspace, so a detail or a filtered view survives
 * reload, can be shared, and Back returns to the list it was opened from.
 */
export function ArtifactsRoute({ item, bySlug }: { item: string | null; bySlug?: boolean }) {
  const params = useSearchParams()
  const router = useGuardedRouter()
  const { workspaceId, loading, linkUnavailable } = usePageWorkspace()
  // Session-level: one restricted membership restricts every request (#2861).
  const accessMode = useAccessMode()
  const workspaceQuery = new URLSearchParams()
  const linked = params?.get("workspace_id")
  if (linked) workspaceQuery.set("workspace_id", linked)

  const pinned = versionPin(params?.get("version"))
  // A restricted member's Artifacts is their restricted catalog (#5132): the
  // library reads (GET /api/v1/pages, GET /api/v1/pages/{slug}) are outside the
  // restricted allowlist, so the library, the detail, Design and every redirect
  // below stay unmounted.
  const restricted = accessMode === "restricted"

  if (linkUnavailable) return <p className="p-6" role="alert">Artifacts unavailable.</p>
  if (loading || !workspaceId || accessMode === "loading") return <Skeleton className="m-6 h-12" />
  if (restricted) return <RestrictedEntry key={workspaceId} workspaceId={workspaceId} item={item} bySlug={bySlug} workspaceQuery={workspaceQuery} />

  const filters = filtersFromParams(params)
  const select = (id: string | null, slug?: string) => {
    const next = filtersToParams(filters, workspaceQuery)
    if (id) return router.push(artifactHref(id, next))
    // An artifact without an immutable ID keeps the slug address it always had.
    if (slug) next.set("item", slug)
    router.push(`/artifacts${next.size ? `?${next}` : ""}`)
  }
  // A link from before IDs, /artifacts?item=<slug> or /artifacts/<slug>, moves to the ID address
  // once the slug resolves, keeping the version it pins and the reference it came from.
  const canonical = (id: string) => {
    const next = filtersToParams(filters, workspaceQuery)
    if (pinned !== undefined) next.set("version", String(pinned))
    const ref = params?.get("ref")
    if (ref) next.set("ref", ref)
    if (params?.get("edit") === "1") next.set("edit", "1")
    if (params?.get("clients") === "1") next.set("clients", "1")
    // From /artifacts/<slug> only the address changes: a navigation would draw the open artifact
    // anew and lose a click or a place in it. The router still learns the new address.
    if (bySlug) router.replace(artifactHref(id, next))
    else window.history.replaceState(null, "", artifactHref(id, next))
  }
  // A filter change replaces the entry: typing a search is not a trail of Back steps.
  const filter = (nextFilters: typeof filters) => {
    const next = filtersToParams(nextFilters, workspaceQuery)
    router.replace(`/artifacts${next.size ? `?${next}` : ""}`)
  }
  // A crumb or ‹ from an open artifact: the list it names, as a new entry, so Back returns to the artifact.
  const list = (nextFilters: typeof filters) => {
    const next = filtersToParams(nextFilters, workspaceQuery)
    router.push(`/artifacts${next.size ? `?${next}` : ""}`)
  }
  // `?edit=1` opens the editor inside the frame; leaving it replaces the entry, so Back leaves the artifact.
  const edit = item !== null && params?.get("edit") === "1"
  const mark = (name: "edit" | "clients", on: boolean) => {
    const query = new URLSearchParams(params?.toString() ?? "")
    if (on) query.set(name, "1"); else query.delete(name)
    router.replace(`${window.location.pathname}${query.size ? `?${query}` : ""}`)
  }
  // `?clients=1`, from the Inbox: what clients sent, over the open App.
  const clients = item !== null && params?.get("clients") === "1"
  const designSlug = params?.get("design") === "1" ? params.get("item") : null
  if (designSlug) return <div className="h-full p-4"><DesignEditor workspaceId={workspaceId} slug={designSlug} initialVersion={pinned} /></div>
  return <ArtifactsLibrary workspaceId={workspaceId} item={item} version={item ? pinned : undefined} bySlug={bySlug} onSelect={select} onCanonical={canonical} filters={filters} onFiltersChange={filter}
    edit={edit} onEditChange={next => mark("edit", next)} clients={clients} onClientsClose={() => mark("clients", false)} onList={list} />
}

/**
 * A restricted member opens a shared version or granted actions through the
 * same directory as the home. Only a listed pin can trigger a project read.
 * Any address outside the directory gets the same gate (#5135).
 */
function RestrictedEntry({ workspaceId, item, bySlug, workspaceQuery }: { workspaceId: string; item: string | null; bySlug?: boolean; workspaceQuery: URLSearchParams }) {
  const access = useAccessContext()
  const homeHref = `/artifacts${workspaceQuery.size ? `?${workspaceQuery}` : ""}`
  const hrefFor = (slug: string) => {
    const next = new URLSearchParams(workspaceQuery)
    next.set("item", slug)
    return `/artifacts?${next}`
  }
  return <RestrictedArtifacts workspaceId={workspaceId} access={access} focus={item} byId={item !== null && !bySlug} hrefFor={hrefFor} homeHref={homeHref} />
}
