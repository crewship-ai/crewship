"use client"

import { useState } from "react"
import { uncertainWrite } from "@/lib/uncertain-write"
import { Button } from "@/components/ui/button"
import { useArtifactProjectMutations } from "@/components/features/chat/artifact-context/projects/use-artifact-project-data"
import { ShareVersionConfirm } from "./share-files"

/** The versions of an open project: `shared` is 0 until one is shared, `shown` is the one on screen. */
export interface ShareVersionState { latest: number; shared: number; shown: number
  /** The artifact is private now: nobody opens `shared` until a version is shared again. */
  isPrivate?: boolean
  /** The latest one waits behind the one on screen, so nobody has seen it here yet. */
  waiting?: boolean }

/**
 * Which version readers see, and the way to give them a newer one. The files
 * that come with it are listed before the question can be answered.
 */
export function ShareVersion({ workspaceId, slug, versions }: { workspaceId: string; slug: string; versions: ShareVersionState }) {
  const { latest, shared, shown } = versions
  const { share } = useArtifactProjectMutations(workspaceId, slug)
  const isPrivate = versions.isPrivate === true
  const unconfirmed = share.isError && uncertainWrite(share.error)
  const stale = share.error?.code === "stale_review"
  const [asked, setAsked] = useState<number | null>(null)
  // Newest first; the one on screen too when it is neither the newest nor what readers already see.
  // While the artifact is private nobody else sees the shared one either: sharing it again opens it.
  const offered = (versions.waiting ? [shown] : [...new Set([latest, shown])]).filter(version => isPrivate || version !== shared)
  return <section aria-label="Shared version" className="mb-4 grid gap-2 rounded-card border p-3 text-sm">
    <div className="flex flex-wrap items-center gap-2">
      <p className="min-w-0 flex-1">{unconfirmed
        ? shared ? `Last known shared version: v${shared}.` : "No shared version confirmed."
        : shared === 0 ? "No version is shared yet, so readers can’t open it."
        : isPrivate ? `v${shared} is marked as shared, but the artifact is private, so readers can’t open it.`
        : shared === latest ? `Readers see v${shared}, the latest version.` : `Readers see v${shared}, latest is v${latest}.`}</p>
      {asked === null && offered.map((version, index) => <Button key={version} type="button" size="sm" variant={index === 0 ? "secondary" : "ghost"} className="coarse:min-h-[44px]"
        onClick={() => { share.reset(); setAsked(version) }}>Share v{version}…</Button>)}
    </div>
    {asked !== null && <ShareVersionConfirm key={asked} workspaceId={workspaceId} slug={slug} base={latest} version={asked} pending={share.isPending} stale={stale} onCancel={() => { share.reset(); setAsked(null) }}
      onShare={body => share.mutate(body, { onSettled: (_data, error) => { if (error?.code !== "stale_review") setAsked(null) } })} />}
    {share.isError && !stale && <p role="alert" className="whitespace-pre-line break-words text-xs text-destructive">{unconfirmed
      ? "We couldn’t confirm the change. Check the shared version before trying again."
      : share.error.code === "app_files_missing" || share.error.code === "app_invalid" ? share.error.message : share.error.status === 409 ? "Someone saved a newer version meanwhile. Nothing was shared; check it and try again." : "The version could not be shared. Readers still see what they saw before."}</p>}
  </section>
}
