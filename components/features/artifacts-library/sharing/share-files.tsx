"use client"

import { useState, type ReactNode } from "react"
import { useQuery } from "@tanstack/react-query"
import { fetchAttachedFiles } from "@/components/features/chat/artifact-context/projects/client"
import { Button } from "@/components/ui/button"
import { useSessionSafe } from "@/hooks/use-auth"
import { fmtSize } from "@/lib/file-format"

/**
 * The files that readers get with a version. `ready` is false until the server
 * has listed them, so nobody shares files they were not told about. Without a
 * version there is nothing to list.
 */
export function useShareFiles(workspaceId: string, slug: string, version: number | null): { ready: boolean; notice: ReactNode } {
  const userId = useSessionSafe()?.data?.user?.id ?? ""
  const query = useQuery({
    queryKey: ["artifact-share-files", workspaceId, userId, slug, version],
    enabled: Boolean(workspaceId && slug && version),
    queryFn: ({ signal }) => fetchAttachedFiles(workspaceId, slug, version!, signal),
    // A version never changes, but every new question asks the server.
    retry: false, gcTime: 0, staleTime: Infinity,
  })
  if (!version) return { ready: true, notice: null }
  if (query.isFetching || query.isPending) return { ready: false, notice: <p role="status" className="text-xs text-muted-foreground">Checking for attached files…</p> }
  if (query.isError) return { ready: false, notice: <div role="alert" className="flex flex-wrap items-center gap-2 text-xs text-destructive">
    <span className="min-w-0 flex-1">The attached files of v{version} could not be listed, so it can’t be shared now.</span>
    <Button type="button" size="sm" variant="outline" className="coarse:min-h-[44px]" onClick={() => void query.refetch()}>Try again</Button>
  </div> }
  const files = query.data
  if (!files.length) return { ready: true, notice: null }
  return { ready: true, notice: <div data-share-files className="rounded-md border p-2 text-xs">
    <details>
      <summary className="cursor-pointer font-medium coarse:min-h-[44px]">Includes {files.length} attached {files.length === 1 ? "file" : "files"}</summary>
      <ul aria-label={`Files attached to v${version}`} className="mt-1.5 grid max-h-40 gap-1 overflow-auto">
        {files.map(file => <li key={file.path} className="flex min-w-0 gap-2">
          <span className="min-w-0 flex-1 break-all">{file.path}</span>
          <span className="shrink-0 text-muted-foreground">{fmtSize(file.size)}</span>
        </li>)}
      </ul>
    </details>
    <p className="mt-1 text-muted-foreground">Everyone who can open this artifact can download them.</p>
  </div> }
}

/** The question before a version is shared; render it only while it is asked. */
export function ShareVersionConfirm({ workspaceId, slug, version, pending, onShare, onCancel }: {
  workspaceId: string; slug: string; version: number; pending: boolean; onShare: () => void; onCancel: () => void
}) {
  const files = useShareFiles(workspaceId, slug, version)
  // Two quick presses are one share: the mutation reports pending only after a render.
  const [sent, setSent] = useState(false)
  return <div className="grid gap-3 text-sm">
    <p>People with access will see v{version}. Later versions stay private until you share them.</p>
    {files.notice}
    <div className="flex justify-end gap-2">
      <Button type="button" size="sm" variant="ghost" className="coarse:min-h-[44px]" onClick={onCancel}>Cancel</Button>
      <Button type="button" size="sm" className="coarse:min-h-[44px]" disabled={pending || sent || !files.ready} onClick={() => { setSent(true); onShare() }}>Share v{version}</Button>
    </div>
  </div>
}
