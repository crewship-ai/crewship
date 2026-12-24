"use client"

import { MessagesSquare } from "lucide-react"
import { CreateSurface, CreateSurfaceBody, CreateSurfaceFooter, CreateSurfaceHeader } from "@/components/layout/create-surface"
import { ClientList, type ClientRights } from "./client-list"
import { useClientPeople } from "./share-clients"

/** Whether there is anybody whose answers this person may read, as the server says. */
export function useClientAnswers(workspaceId: string, slug: string, enabled: boolean): { any: boolean } {
  return { any: (useClientPeople(workspaceId, slug, enabled).data?.clients.length ?? 0) > 0 }
}

// The links themselves stay in Share, also for the owner.
const READ: ClientRights = { manage: false, takeBack: false, read: true }

/** What clients sent and the messages with them, for everybody the server lets read it: the list of Share without the links. */
export function ClientAnswers({ workspaceId, slug, name, onClose }: { workspaceId: string; slug: string; name: string; onClose: () => void }) {
  const { data, isPending, refetch } = useClientPeople(workspaceId, slug, true)
  const off = data?.links_enabled === false
  return <CreateSurface open onOpenChange={open => { if (!open) onClose() }} size="md" restoreOpenerFocus>
    <CreateSurfaceHeader icon={MessagesSquare} title="Client answers" description={`What clients sent in “${name}”, and your messages with them.`} onClose={onClose} />
    <CreateSurfaceBody>
      {isPending ? <p role="status" className="text-xs text-muted-foreground">Loading…</p>
        : !data ? <p role="alert" className="text-xs text-destructive">The answers could not be opened. The owner of the App and people with Edit can read them.</p>
        : <>
          {off && <p className="mb-3 text-xs">Client links are turned off in this workspace, so answers can’t be read now.</p>}
          {data.clients.length === 0 ? <p className="text-xs text-muted-foreground">This App has no clients.</p>
            : <ClientList at={{ workspaceId, slug }} clients={data.clients} may={off ? { ...READ, read: false } : READ} admin={data.standing === "admin"} mail={data.email_configured} onChanged={() => void refetch()} />}
        </>}
    </CreateSurfaceBody>
    <CreateSurfaceFooter hint={null} onCancel={onClose} cancelLabel="Done" />
  </CreateSurface>
}
