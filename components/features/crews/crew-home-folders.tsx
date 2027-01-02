"use client"

import { useEffect, useState } from "react"
import { FolderOpen, RefreshCw, Terminal } from "lucide-react"

import { Button } from "@/components/ui/button"
import { apiFetch } from "@/lib/api-fetch"
import { toApiError } from "@/lib/api-error"

import { formatBytes } from "./bottom-panel/shared"
import { CrCard, CrNote } from "./cr-card"

interface HomeFolder {
  path: string
  size_bytes: number
  modified_at: string
  backup_excluded: boolean
}

interface HomeFolders {
  folders: HomeFolder[]
  folders_available: boolean
  folders_partial?: boolean
  latest_backup: { created_at: string; home_captured: boolean } | null
  backup_status: "available" | "none" | "unavailable"
}

export function CrewHomeFolders({ workspaceId, crewId, onOpenTerminal }: {
  workspaceId: string
  crewId: string
  onOpenTerminal?: () => void
}) {
  const [data, setData] = useState<HomeFolders | null>(null)
  const [error, setError] = useState("")
  const [refresh, setRefresh] = useState(0)
  const url = `/api/v1/crews/${encodeURIComponent(crewId)}/home-folders?workspace_id=${encodeURIComponent(workspaceId)}`

  useEffect(() => {
    const request = new AbortController()
    async function load() {
      try {
        const response = await apiFetch(url, { signal: request.signal })
        if (!response.ok) throw await toApiError(response, "Home folders are unavailable")
        const listing: HomeFolders = await response.json()
        if (!request.signal.aborted) setData(listing)
      } catch (failure) {
        if (!request.signal.aborted) {
          setError(failure instanceof Error ? failure.message : "Home folders are unavailable")
        }
      }
    }
    void load()
    return () => request.abort()
  }, [url, refresh])

  function reload() {
    setData(null)
    setError("")
    setRefresh((previous) => previous + 1)
  }

  const latest = data?.latest_backup
  return (
    <CrCard
      title="Home folder"
      icon={FolderOpen}
      className="xl:col-span-2"
      action={<Button variant="ghost" size="sm" onClick={reload}>
        <RefreshCw className="size-3.5" aria-hidden /> Refresh
      </Button>}
    >
      <div className="flex flex-wrap items-center justify-between gap-2 px-4 pb-3">
        <code className="text-label text-muted-foreground">/home/agent</code>
        {onOpenTerminal && <Button variant="outline" size="sm" onClick={onOpenTerminal}>
          <Terminal className="size-3.5" aria-hidden /> Open terminal
        </Button>}
      </div>
      <CrNote>Agents in this crew can read logins stored here.</CrNote>
      {error && <p role="alert" className="px-4 py-3 text-body text-destructive">{error}</p>}
      {!data && !error && <p role="status" className="px-4 py-3 text-body text-muted-foreground">Scanning home folders…</p>}
      {data && (
        <>
          <p className="px-4 py-3 text-label text-muted-foreground">
            {latest
              ? `Latest readable crew or workspace backup (${new Date(latest.created_at).toLocaleString()}) ${latest.home_captured ? "captured the home volume" : "has no home volume data"}.`
              : data.backup_status === "unavailable"
                ? "Backup evidence is unavailable."
                : "No crew or workspace backup was found for this crew."}
          </p>
          {!data.folders_available && (
            <p className="px-4 pb-3 text-body text-muted-foreground">The folder scan is unavailable. Try again while the crew container is running.</p>
          )}
          {data.folders_partial && (
            <p className="px-4 pb-3 text-label text-muted-foreground">Some folders could not be read by the agent user, so their sizes are missing or lower.</p>
          )}
          {data.folders_available && data.folders.length === 0 && <p className="px-4 pb-3 text-body text-muted-foreground">No folders yet.</p>}
          {data.folders.length > 0 && (
            <div className="overflow-x-auto">
              <table className="w-full text-left text-label">
                <thead className="border-t border-border text-muted-foreground">
                  <tr>
                    <th scope="col" className="px-4 py-2 font-medium">Folder</th>
                    <th scope="col" className="whitespace-nowrap px-4 py-2 font-medium">Size</th>
                    <th scope="col" className="whitespace-nowrap px-4 py-2 font-medium">Last changed</th>
                    <th scope="col" className="whitespace-nowrap px-4 py-2 font-medium">Backup policy</th>
                  </tr>
                </thead>
                <tbody>
                  {data.folders.map((folder) => (
                    <tr key={folder.path} className="border-t border-border">
                      <td className="break-all px-4 py-2 font-mono">~/{folder.path}</td>
                      <td className="whitespace-nowrap px-4 py-2 tabular-nums">{formatBytes(folder.size_bytes)}</td>
                      <td className="whitespace-nowrap px-4 py-2">{new Date(folder.modified_at).toLocaleString()}</td>
                      <td className="whitespace-nowrap px-4 py-2">
                        {folder.backup_excluded ? "Excluded · cache or installed tools" : "Included in Standard and Full"}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </>
      )}
    </CrCard>
  )
}
