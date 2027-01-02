"use client"

import Link from "next/link"
import { ArrowUpRight, Bell, Bot } from "lucide-react"

import { Skeleton } from "@/components/ui/skeleton"
import {
  useWorkspaceAgentDirectory,
  type WorkspaceAgentIdentity,
} from "@/hooks/use-workspace-agent-directory"
import { RoutineAgentLink } from "./routine-agent-link"
import { cn } from "@/lib/utils"
import { useAgentReach } from "@/hooks/use-agent-reach"
import { ProviderMark } from "@/components/features/integrations/provider-marks"
import { brandLogo } from "@/components/features/integrations/composio/shared"

/**
 * What this routine can reach THROUGH the agents it runs.
 *
 * "What it touches" already lists the routine's own blast radius — its
 * integrations, datastores, tools and the agents it invokes. What it cannot
 * show is the transitive step: the routine runs Riley, Riley is granted Gmail,
 * therefore this routine can send mail. That hop is invisible in the DSL,
 * because the grant lives on the agent, and it is exactly the hop a reviewer
 * needs when asking "what could this actually do if it misbehaved?".
 *
 * Read-only, like the panel above it. Grants belong where they are made.
 */

const MODE_STYLE: Record<string, string> = {
  full: "border-success/25 bg-success/10 text-success",
  read: "border-info/25 bg-info/10 text-info",
  custom: "border-warn/25 bg-warn/10 text-warn",
}

export function RoutineReachCard({
  workspaceId,
  agentSlugs,
  bare = false,
}: {
  /** Undefined while the page is still resolving its workspace. */
  workspaceId: string | undefined
  /** Agent slugs the routine invokes, from its manifest. */
  agentSlugs: string[]
  /**
   * Render the list without its own card shell.
   *
   * The routine detail used to stack this beside Access, which lists the same
   * agents one line higher. Two cards, one question. Access now owns the
   * header and this owns the rows.
   */
  bare?: boolean
}) {
  const { agents, error } = useWorkspaceAgentDirectory(workspaceId)

  // An agentless routine reaches nothing through an agent, and a panel saying
  // so is noise on a page that already says the routine is agentless.
  if (agentSlugs.length === 0 || !workspaceId) return null

  const resolved = agentSlugs.map((slug) => ({
    slug,
    agent: agents?.find((a) => a.slug === slug) ?? null,
  }))

  const body =
    error && !agents ? (
      <p role="status" className="px-4 py-3 text-xs text-muted-foreground">
        Agent details are temporarily unavailable.
      </p>
    ) : agents === null ? (
      <div className="space-y-2 px-4 py-3">
        <Skeleton className="h-4 w-44 rounded" />
        <Skeleton className="h-4 w-32 rounded" />
      </div>
    ) : (
      <ul className="divide-y divide-foreground/[0.04]">
        {resolved.map(({ slug, agent }) => (
          <li key={slug} className={bare ? "py-2 first:pt-0 last:pb-0" : "px-4 py-2.5"}>
            {agent ? (
              <AgentRow workspaceId={workspaceId} agent={agent} />
            ) : (
              <div className="flex flex-wrap items-center gap-2 text-xs">
                <RoutineAgentLink slug={slug} />
                <span className="text-[11px] text-muted-foreground">
                  — no such agent in this workspace; the routine would fail here
                </span>
              </div>
            )}
          </li>
        ))}
      </ul>
    )

  if (bare) return body

  return (
    <div className="overflow-hidden rounded-xl border border-foreground/8 bg-card">
      <div className="flex items-center gap-2 border-b border-foreground/5 px-4 py-2.5">
        <Bot className="h-3 w-3 shrink-0 text-muted-foreground/70" />
        <h3 className="text-[10px] font-semibold uppercase tracking-wider text-foreground/50">
          Reach through its agents
        </h3>
        <span className="flex-1" />
        <Link
          href="/integrations"
          className="inline-flex items-center gap-1 text-[10px] text-muted-foreground transition-colors hover:text-foreground"
        >
          Integrations
          <ArrowUpRight className="h-2.5 w-2.5" />
        </Link>
      </div>

      {body}
    </div>
  )
}

function AgentRow({ workspaceId, agent }: { workspaceId: string; agent: WorkspaceAgentIdentity }) {
  const { toolkits, channels, loading, error, refresh } = useAgentReach(workspaceId, agent.id)

  return (
    <div className="flex flex-wrap items-center gap-x-2 gap-y-1.5">
      <RoutineAgentLink slug={agent.slug} agent={agent} />

      {loading ? (
        <Skeleton className="h-4 w-24 rounded" />
      ) : toolkits.length === 0 && channels.length === 0 && !error ? (
        <span className="text-[11px] text-muted-foreground">
          — reaches nothing outside Crewship
        </span>
      ) : (
        <>
          {toolkits.filter((t) => !t.suspended).map((t) => (
            <span
              key={`${t.toolkit}:${t.user_id}`}
              title={`${t.toolkit} · ${t.mode}`}
              className={cn(
                "inline-flex items-center gap-1 rounded-full border px-1.5 py-0.5 text-[10px]",
                MODE_STYLE[t.mode] ?? "border-foreground/10 bg-foreground/[0.03] text-muted-foreground",
              )}
            >
              <ProviderMark
                provider={t.toolkit}
                label={t.toolkit}
                logoUrl={brandLogo(t.toolkit)}
                className="h-3.5 w-3.5 rounded-[3px]"
              />
              <span className="capitalize">{t.toolkit}</span>
            </span>
          ))}
          {channels.map((c) => (
            <span
              key={c.id}
              title={`May post to a ${c.provider || c.type} channel`}
              className="inline-flex items-center gap-1 rounded-full border border-foreground/10 bg-foreground/[0.03] px-1.5 py-0.5 text-[10px] text-muted-foreground"
            >
              <Bell className="h-2.5 w-2.5" />
              <span className="capitalize">{c.provider || c.type}</span>
            </span>
          ))}
          {error && <p role="alert" className="text-label text-destructive">{error} <button type="button" className="underline" onClick={() => void refresh()}>Retry</button></p>}
        </>
      )}
    </div>
  )
}
