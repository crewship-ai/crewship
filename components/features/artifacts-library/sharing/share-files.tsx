"use client"

import { useState, type ReactNode } from "react"
import { useQuery } from "@tanstack/react-query"
import { fetchShareContents } from "@/components/features/chat/artifact-context/projects/client"
import { Button } from "@/components/ui/button"
import { useSessionSafe } from "@/hooks/use-auth"
import { fmtSize } from "@/lib/file-format"
import { usePrivateArtifact } from "./private-artifact"

/** Named at once; the rest is a count that opens. */
const NAMED = 5

function FileNames({ label, files }: { label: string; files: readonly { path: string; size: number }[] }) {
  return <ul aria-label={label} className="mt-1.5 grid max-h-40 gap-1 overflow-auto">
    {files.map(file => <li key={file.path} className="flex min-w-0 gap-2">
      <span className="min-w-0 flex-1 break-all">{file.path}</span>
      <span className="shrink-0 text-muted-foreground">{fmtSize(file.size)}</span>
    </li>)}
  </ul>
}

/**
 * What readers get with a version: its files, and what they will not see. `ready` is false until the server
 * has listed them, so nobody shares files they were not told about. Without a
 * version there is nothing to list.
 */
export function useShareFiles(workspaceId: string, slug: string, version: number | null): { ready: boolean; notice: ReactNode } {
  const userId = useSessionSafe()?.data?.user?.id ?? ""
  const query = useQuery({
    queryKey: ["artifact-share-files", workspaceId, userId, slug, version],
    enabled: Boolean(workspaceId && slug && version),
    queryFn: ({ signal }) => fetchShareContents(workspaceId, slug, version!, signal),
    // A version never changes, but every new question asks the server.
    retry: false, gcTime: 0, staleTime: Infinity,
  })
  if (!version) return { ready: true, notice: null }
  if (query.isFetching || query.isPending) return { ready: false, notice: <p role="status" className="text-xs text-muted-foreground">Checking for attached files…</p> }
  if (query.isError) return { ready: false, notice: <div role="alert" className="flex flex-wrap items-center gap-2 text-xs text-destructive">
    <span className="min-w-0 flex-1">The attached files of v{version} could not be listed, so it can’t be shared now.</span>
    <Button type="button" size="sm" variant="outline" className="coarse:min-h-[44px]" onClick={() => void query.refetch()}>Try again</Button>
  </div> }
  const { files, live, notPictures } = query.data
  if (!files.length && !live) return { ready: true, notice: null }
  return { ready: true, notice: <>
    {live && <p data-share-live className="text-xs text-muted-foreground">This app shows live data: members always see the current numbers, also in an older version. Guests see v{version} without its data.</p>}
    {notPictures.length > 0 && <div role="status" className="text-xs text-warn">
      <p>{notPictures.length === 1 ? "This file is not a picture inside, so readers see its description instead:" : "These files are not pictures inside, so readers see their descriptions instead:"}</p>
      <ul className="list-disc pl-4">{notPictures.slice(0, NAMED).map(path => <li key={path} className="break-all">{path}</li>)}</ul>
      {notPictures.length > NAMED && <p>and {notPictures.length - NAMED} more</p>}
    </div>}
    {files.length > 0 && <div data-share-files className="rounded-md border p-2 text-xs">
      <p className="font-medium">Includes {files.length} attached {files.length === 1 ? "file" : "files"}</p>
      <FileNames label={`Files attached to v${version}`} files={files.slice(0, NAMED)} />
      {files.length > NAMED && <details>
        <summary className="cursor-pointer text-muted-foreground coarse:py-3.5">and {files.length - NAMED} more</summary>
        <FileNames label={`More files attached to v${version}`} files={files.slice(NAMED)} />
      </details>}
      <p className="mt-1 text-muted-foreground">Everyone who can open this artifact can download them.</p>
    </div>}
  </> }
}

/** The question before a version is shared; render it only while it is asked. */
export function ShareVersionConfirm({ workspaceId, slug, version, pending, onShare, onCancel }: {
  workspaceId: string; slug: string; version: number; pending: boolean; onShare: () => void; onCancel: () => void
}) {
  const files = useShareFiles(workspaceId, slug, version)
  const { isPrivate, known, asking } = usePrivateArtifact(workspaceId, slug)
  // Two quick presses are one share: the mutation reports pending only after a render.
  const [sent, setSent] = useState(false)
  return <div className="grid gap-3 text-sm">
    <p>People with access will see v{version}. Later versions stay private until you share them.</p>
    {(isPrivate || !known && !asking) && <p data-share-ends-private>{isPrivate ? "This artifact stops being private." : "If this artifact is private, it stops being private."} Everyone with access to it through its folder or earlier sharing can open it. Check who has access after you share.</p>}
    {files.notice}
    <div className="flex justify-end gap-2">
      <Button type="button" size="sm" variant="ghost" className="coarse:min-h-[44px]" onClick={onCancel}>Cancel</Button>
      <Button type="button" size="sm" className="coarse:min-h-[44px]" disabled={pending || sent || asking || !files.ready} onClick={() => { setSent(true); onShare() }}>Share v{version}</Button>
    </div>
  </div>
}
