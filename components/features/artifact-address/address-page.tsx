"use client"

import { useCallback, useEffect, useLayoutEffect } from "react"
import Link from "next/link"
import { useQuery } from "@tanstack/react-query"
import { Button } from "@/components/ui/button"
import { Skeleton } from "@/components/ui/skeleton"
import { ArtifactViewerProvider } from "@/components/features/chat/artifact-context/projects/artifact-viewer-context"
import { ArtifactViewerPanel, type ArtifactViewerParts } from "@/components/features/chat/artifact-context/viewer/artifact-viewer-panel"
import { SharedArtifactPreview } from "@/components/features/artifacts-library/shared-artifact-preview"
import { useAccessMode } from "@/hooks/use-access-mode"
import { useSessionSafe } from "@/hooks/use-auth"
import { resolveAddress, type AddressTarget } from "@/lib/pages/artifact-address"
import { useAppStore } from "@/lib/store"

/** A newer shared version, a moved address or a lost right shows within this time. */
const ASK_AGAIN_MS = 30_000

/**
 * /artifacts/<name>: the shared version of one artifact on the whole screen,
 * without Crewship's navigation, for its owner too. The address stays as it
 * is. A name that opens nothing here may be an older link, which `fallback` reads;
 * null is an ID, which is never asked about.
 */
export function ArtifactAddressPage({ name, fallback }: { name: string | null; fallback: React.ReactNode }) {
  const user = useSessionSafe()?.data?.user?.id
  const { data: target, error, refetch } = useQuery({
    queryKey: ["artifact-address", user, name],
    queryFn: ({ signal }) => resolveAddress(name!, signal), enabled: name !== null,
    retry: false, gcTime: 0, refetchInterval: query => query.state.data === null ? false : ASK_AGAIN_MS, refetchIntervalInBackground: false,
  })
  const setFullArea = useAppStore(state => state.setFullArea)
  const full = name !== null && target !== null
  useLayoutEffect(() => {
    if (!full) return
    setFullArea(true)
    return () => setFullArea(false)
  }, [full, setFullArea])
  const again = useCallback(() => void refetch(), [refetch])

  if (name === null || target === null) return fallback
  if (target === undefined) return error
    ? <Message title="This page could not be loaded"><Button type="button" size="sm" onClick={again}>Try again</Button></Message>
    : <Skeleton aria-label="Loading" className="m-6 h-12" />
  if (target.version === 0) return <Message title="Nothing is shared yet" text="This address will open the version you share. Until then nobody else can tell that it exists.">
    <Button asChild size="sm"><Link href={`/artifacts/${encodeURIComponent(target.pageId)}?${new URLSearchParams({ workspace_id: target.workspaceId })}`}>Open the draft</Link></Button>
  </Message>
  return <SharedVersion key={`${user}:${target.workspaceId}:${target.pageId}:${target.version}`} target={target} name={name} onGone={again} />
}

function Message({ title, text, children }: { title: string; text?: string; children: React.ReactNode }) {
  return <div className="grid h-full place-content-center justify-items-center gap-3 p-6 text-center">
    <h1 className="text-lg font-semibold">{title}</h1>
    {text && <p className="max-w-md text-sm text-muted-foreground">{text}</p>}
    {children}
  </div>
}

function SharedVersion({ target, name, onGone }: { target: AddressTarget; name: string; onGone: () => void }) {
  const guest = useAccessMode() === "restricted"
  if (guest) return <div className="h-full"><SharedArtifactPreview workspaceId={target.workspaceId} id={target.pageId} name={name} version={target.version} onDenied={onGone} full /></div>
  return <ArtifactViewerProvider workspaceId={target.workspaceId} target={{ slug: `@${target.pageId}`, version: target.version }} onTargetChange={onGone}>
    <ArtifactViewerPanel variant="library" render={parts => <Screens parts={parts} />} />
  </ArtifactViewerProvider>
}

/** Only the screen itself. An App made of blocks has its own menu of screens. */
function Screens({ parts }: { parts: ArtifactViewerParts }) {
  const title = parts.data.name
  useEffect(() => {
    if (!title) return
    const before = document.title
    document.title = title
    return () => { document.title = before }
  }, [title])
  const choice = parts.previewKind !== "app-kit" && parts.previewKind !== "slides" && parts.screens.length > 1
  return <div className="flex h-full min-h-0 flex-col bg-background">
    {choice && <nav aria-label="Screens" className="flex shrink-0 gap-1 overflow-x-auto border-b p-1.5">
      {parts.screens.map(screen => <Button key={screen} type="button" size="sm" variant={screen === parts.screen ? "secondary" : "ghost"} aria-current={screen === parts.screen ? "page" : undefined} className="coarse:min-h-[44px]" onClick={() => parts.setScreen(screen)}>{parts.labelOf(screen)}</Button>)}
    </nav>}
    <div ref={parts.canvasRef} className="relative min-h-0 flex-1">{parts.preview}</div>
  </div>
}
