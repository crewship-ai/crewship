"use client"

import Link from "next/link"
import { AgentAvatar } from "@/components/ui/agent-avatar"
import { Button } from "@/components/ui/button"
import { entityHref } from "@/lib/entity-links"
import { getAdapterConfig, getModelLabel } from "@/lib/cli-adapters"
import type { AgentStripAgent } from "../../agent-strip"

/**
 * The roster row as the agent card reads it. Every field past the strip's is
 * optional: the card shows what the row carries and leaves the rest out
 * rather than inventing it.
 */
export interface V5AgentCardAgent extends AgentStripAgent {
  description?: string | null
  /** `agents.cli_adapter`: CLAUDE_CODE, CODEX_CLI, OPENCODE … */
  cli_adapter?: string | null
  /** The runtime version, when the server reports it. */
  cli_version?: string | null
  skills?: { name: string }[] | null
  tools?: string[] | null
  /** How many things the agent remembers, when known. */
  memory_count?: number | null
}

function Chips({ items }: { items: string[] }) {
  return (
    <span className="flex flex-wrap gap-1">
      {items.map((x) => <span key={x} className="rounded-md border bg-muted/50 px-1.5 py-0.5 text-micro text-foreground">{x}</span>)}
    </span>
  )
}

/**
 * Who you are talking to (PRD V3), opened from the agent's name in the thread
 * header: model, runtime and version, skills, tools, memory, then "Open in
 * Crews" and "New session".
 */
export function V5AgentCard({ agent, onNewSession, onOpenMemory }: {
  agent: V5AgentCardAgent
  onNewSession?: () => void
  /** Opens Memory in the right panel, when the panel exists (trusted). */
  onOpenMemory?: () => void
}) {
  const model = agent.llm_model ? getModelLabel(agent.llm_model) : null
  const runtime = agent.cli_adapter ? getAdapterConfig(agent.cli_adapter)?.label ?? agent.cli_adapter : null
  const runsOn = runtime ? [runtime, agent.cli_version].filter(Boolean).join(" ") : null
  const skillNames = agent.skills?.map((s) => s.name).filter(Boolean) ?? []
  const skillCount = agent._count?.skills
  const tools = agent.tools?.filter(Boolean) ?? []
  const memory = agent.memory_count
  const rows: [string, React.ReactNode][] = []
  if (model) rows.push(["Model", model])
  if (runsOn) rows.push(["Runs on", runsOn])
  if (skillNames.length) rows.push(["Skills", <Chips key="s" items={skillNames} />])
  else if (typeof skillCount === "number") rows.push(["Skills", <Link key="s" className="hover:underline" href={entityHref({ kind: "agent", slug: agent.slug, tab: "skills" })}>{skillCount} {skillCount === 1 ? "skill" : "skills"}</Link>])
  if (tools.length) rows.push(["Tools", <Chips key="t" items={tools} />])
  if (typeof memory === "number") {
    const text = `${memory} ${memory === 1 ? "thing" : "things"} ${agent.name} remembers`
    rows.push(["Memory", onOpenMemory ? <button key="m" type="button" className="text-left hover:underline" onClick={onOpenMemory}>{text}</button> : text])
  }
  return (
    <div data-testid="v5-agent-card" className="flex w-80 max-w-[calc(100vw-2rem)] flex-col gap-3">
      <div className="flex items-center gap-3">
        <AgentAvatar seed={agent.avatar_seed || agent.slug} style={agent.avatar_style} avatarUrl={agent.avatar_url} className="size-10 rounded-lg" />
        <span className="flex min-w-0 flex-col">
          <span className="truncate text-body font-semibold text-foreground">{agent.name}</span>
          {(agent.crew?.name || agent.role_title) && <span className="truncate text-label text-muted-foreground">{agent.crew?.name ?? agent.role_title}</span>}
        </span>
      </div>
      {agent.description?.trim() && <p className="text-body text-muted-foreground">{agent.description.trim()}</p>}
      {rows.length > 0 && (
        <dl className="grid grid-cols-[5.5rem_minmax(0,1fr)] gap-x-3 gap-y-2 text-label">
          {rows.map(([k, v]) => (
            <div key={k} className="contents">
              <dt className="text-muted-foreground">{k}</dt>
              <dd className="min-w-0 text-foreground">{v}</dd>
            </div>
          ))}
        </dl>
      )}
      <div className="flex justify-end gap-2 border-t pt-3">
        <Button size="sm" variant="outline" asChild className="coarse:min-h-[44px]">
          <Link href={entityHref({ kind: "agent", slug: agent.slug })}>Open in Crews</Link>
        </Button>
        {onNewSession && <Button size="sm" className="coarse:min-h-[44px]" onClick={onNewSession}>New session</Button>}
      </div>
    </div>
  )
}
