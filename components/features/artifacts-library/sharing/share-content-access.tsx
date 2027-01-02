"use client"

import { uncertainWrite } from "@/lib/uncertain-write"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Button } from "@/components/ui/button"
import { useSessionSafe } from "@/hooks/use-auth"
import { ContentError, endContentAccess, readContentAccess, type ContentAccess } from "@/lib/pages/artifact-content"

function stopped({ reason, owner, name }: ContentAccess["ended"][number]) {
  switch (reason) {
    case "owner_changed": return `Stopped: ${owner || "The person who allowed it"} no longer owns this page.`
    case "owner_left": return `Stopped: ${owner || "The person who allowed it"} no longer has full access to this workspace.`
    case "agent_removed": return `Stopped: ${name || "The agent"} was removed.`
    case "agent_moved": return `Stopped: ${name || "The agent"} moved to another crew.`
    case "restored": return "Stopped: this workspace was restored from a backup."
    default: return "Removed."
  }
}

/**
 * Agents the owner lets add content to an App. An agent asks for it in the
 * owner's chat; here it can only be seen and ended. Absent until there is one.
 */
export function ShareContentAccess({ workspaceId, slug }: { workspaceId: string; slug: string }) {
  const user = useSessionSafe()?.data?.user?.id
  const client = useQueryClient()
  const key = ["artifact-content-access", user, workspaceId, slug]
  const { data: access } = useQuery({ queryKey: key, queryFn: ({ signal }) => readContentAccess(workspaceId, slug, signal), retry: false, gcTime: 0 })
  const end = useMutation({
    mutationFn: (agentId: string) => endContentAccess(workspaceId, slug, agentId),
    onError: error => { if (uncertainWrite(error)) return client.invalidateQueries({ queryKey: key }) },
    onSuccess: next => client.setQueryData(key, next),
  })
  if (!access || access.agents.length + access.ended.length === 0) return null

  return <section aria-label="Who can add content" className="mt-4 flex flex-col gap-1">
    <h3 className="text-xs font-semibold text-muted-foreground">Who can add content</h3>
    <p className="text-micro text-muted-foreground">They add entries for the owner. They can’t change the design or share the page.</p>
    <ul className="flex flex-col divide-y">
      {access.agents.map(agent => <li key={agent.agentId} className="flex flex-wrap items-center gap-2 py-2">
        <div className="min-w-0 flex-1">
          <p className="truncate text-xs font-medium">{agent.name}</p>
          {agent.blocked && <p className="text-micro text-muted-foreground">Paused: your workspace doesn’t allow this agent’s crew to change pages.</p>}
        </div>
        <Button type="button" size="sm" variant="ghost" className="h-8 text-xs" aria-label={`Stop ${agent.name}`} disabled={end.isPending} onClick={() => end.mutate(agent.agentId)}>
          {end.isPending && end.variables === agent.agentId ? "Removing…" : "Remove"}
        </Button>
      </li>)}
      {access.ended.map(agent => <li key={agent.agentId} className="py-2">
        <p className="truncate text-xs font-medium text-muted-foreground">{agent.name || "Deleted agent"}</p>
        <p className="text-micro text-muted-foreground">{stopped(agent)}</p>
      </li>)}
    </ul>
    {end.error && <p role="alert" className="text-xs text-destructive">{uncertainWrite(end.error) ? "We couldn’t confirm the change. Check current access." : end.error instanceof ContentError && end.error.message || "This was not saved. Try again."}</p>}
  </section>
}
