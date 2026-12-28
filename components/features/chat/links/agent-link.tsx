"use client"

import { useEffect, useRef, type ComponentProps, type MouseEvent } from "react"
import Link from "next/link"
import { defaultComponents } from "streamdown"
import { OPENS_IN_PAGE, useGuardedRouter } from "@/hooks/use-navigation-guard"
import { normalizePage, type WirePage } from "@/hooks/use-pages"
import { apiFetch } from "@/lib/api-fetch"
import { ownAppPath } from "@/lib/own-app-link"
import { mayBeAddress } from "@/lib/pages/artifact-address"
import { cn } from "@/lib/utils"
import { useArtifactToolCardsEnabled, useArtifactViewer } from "../artifact-context/projects/artifact-viewer-context"
import { useSheetCardsWorkspace, useSheetPanel } from "../artifact-context/sheet/sheet-panel-context"

const ExternalLink = defaultComponents.a
/** How long the kind of an artifact may take before the link simply goes to its page. */
const KIND_WAIT_MS = 4_000

type Props = ComponentProps<"a"> & { node?: unknown }

/** A link in an agent's reply: a page of this app opens at once, everything else asks first. */
function AgentLink(props: Props) {
  const path = typeof window === "undefined" ? null : ownAppPath(props.href, window.location.origin)
  return path === null ? <ExternalLink {...props as ComponentProps<typeof ExternalLink>} /> : <OwnLink path={path} className={props.className}>{props.children}</OwnLink>
}

/** The artifact a path names by its ID alone, in this workspace. Short addresses, versions and other workspaces have their page. */
function artifactOf(path: string, workspaceId: string | null): string | null {
  const url = new URL(path, "https://crewship.invalid")
  const [, at, id] = /^\/artifacts\/(@?)([A-Za-z0-9_-]{1,128})\/?$/.exec(url.pathname) ?? []
  if (!id || !workspaceId || (!at && mayBeAddress(id))) return null
  if ([...url.searchParams.keys()].some(key => key !== "workspace_id")) return null
  return (url.searchParams.get("workspace_id") ?? workspaceId) === workspaceId ? id : null
}

function OwnLink({ path, className, children }: { path: string } & Pick<Props, "className" | "children">) {
  const router = useGuardedRouter()
  const panel = useSheetPanel()
  const viewer = useArtifactViewer()
  const projects = useArtifactToolCardsEnabled()
  const workspaceId = useSheetCardsWorkspace()
  const pageId = panel || (viewer && projects) ? artifactOf(path, workspaceId) : null
  // The panel as it is when the kind arrives, not as it was at the click.
  const now = useRef({ panel, viewer, projects })
  now.current = { panel, viewer, projects }
  const asking = useRef<AbortController | null>(null)
  useEffect(() => () => asking.current?.abort(), [workspaceId, path])

  const open = async (event: MouseEvent<HTMLAnchorElement>) => {
    if (!pageId || event.defaultPrevented || event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return
    event.preventDefault()
    asking.current?.abort()
    const visit = asking.current = new AbortController()
    let page: WirePage | null = null, missing = false
    try {
      const response = await apiFetch(`/api/v1/pages/${encodeURIComponent(`@${pageId}`)}?${new URLSearchParams({ workspace_id: workspaceId! })}`,
        { signal: AbortSignal.any([visit.signal, AbortSignal.timeout(KIND_WAIT_MS)]) })
      if (response.ok) page = normalizePage(await response.json())
      else missing = [403, 404, 410].includes(response.status)
    } catch { /* Its own page says what is wrong. */ }
    if (visit.signal.aborted) return
    const { panel, viewer, projects } = now.current
    if (panel && (page?.artifact_kind === "sheet" || page?.native_craft_application === "gridcraft")) panel.open(pageId)
    // Deleted, or no longer theirs: said beside the chat, which has nothing to gain from being left for it.
    else if (panel?.openDocument && (missing || page?.native_craft_application)) panel.openDocument(pageId)
    else if (viewer && projects && page?.has_artifact_project && page.slug) viewer.open({ slug: page.slug })
    else router.push(path)
  }
  return <Link href={path} prefetch={false} {...(pageId ? OPENS_IN_PAGE : {})} onClick={event => void open(event)} data-streamdown="link"
    className={cn("wrap-anywhere font-medium text-primary underline", className)}>{children}</Link>
}

/** For every MessageResponse that draws an agent's words. One object, so the renderer is not rebuilt. */
export const AGENT_LINKS = { a: AgentLink }
