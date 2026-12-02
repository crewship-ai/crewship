"use client"

import Link from "next/link"
import { useQuery } from "@tanstack/react-query"
import { AgentAvatar } from "@/components/ui/agent-avatar"
import { Button } from "@/components/ui/button"
import { entityHref } from "@/lib/entity-links"
import { getAdapterConfig, getModelLabel } from "@/lib/cli-adapters"
import { fetchAgentCard, type AgentCard } from "@/lib/chat-v5-api"
import { timeAgo } from "@/lib/time"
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

function Chips({ items }: { items: (string | { label: string; title?: string })[] }) {
  return (
    <span className="flex flex-wrap gap-1">
      {items.map((x) => {
        const item = typeof x === "string" ? { label: x } : x
        return <span key={item.label} title={item.title} className="rounded-md border bg-muted/50 px-1.5 py-0.5 text-micro text-foreground">{item.label}</span>
      })}
    </span>
  )
}

const PROFILE_LABEL: Record<string, string> = { MINIMAL: "Minimal", CODING: "Coding", FULL: "Full" }

/** The card's server read (V3): loading, loaded, or could not be read. */
export type V5AgentCardDetails = { state: "loading" } | { state: "error" } | { state: "ready"; card: AgentCard }

/**
 * Who you are talking to (PRD V3), opened from the agent's name in the thread
 * header: model, runtime and version, skills, tools, memory, then "Open in
 * Crews" and "New session".
 */
export function V5AgentCard({ agent, details, onNewSession, onOpenMemory }: {
  agent: V5AgentCardAgent
  /** The server's card (GET /agents/{id}/card); without it the card shows what the roster row carries. */
  details?: V5AgentCardDetails
  onNewSession?: () => void
  /** Opens Memory in the right panel, when the panel exists (trusted). */
  onOpenMemory?: () => void
}) {
  const card = details?.state === "ready" ? details.card : null
  const modelId = card?.model || agent.llm_model
  const model = modelId ? getModelLabel(modelId) : null
  const adapter = card?.adapter || agent.cli_adapter
  const runtime = adapter ? getAdapterConfig(adapter)?.label ?? adapter : null
  // A version the server has not seen (null) is left out, never shown as "unknown".
  const version = card ? card.runtime_version : agent.cli_version
  const runsOn = runtime ? [runtime, version].filter(Boolean).join(" ") : null
  const runsOnTitle = card?.runtime_version && card.runtime_version_at ? `Reported by the last run, ${timeAgo(card.runtime_version_at)}` : undefined
  const skills = card
    ? card.skills.filter((s) => s.enabled).map((s) => ({ label: s.display_name || s.name }))
    : (agent.skills?.map((s) => s.name).filter(Boolean) ?? []).map((label) => ({ label }))
  const skillCount = agent._count?.skills
  const tools = card
    ? card.tools.map((t) => ({ label: t.display_name || t.name, title: t.scope ? `Set up for the ${t.scope}` : undefined }))
    : (agent.tools?.filter(Boolean) ?? []).map((label) => ({ label }))
  const profile = card?.tool_profile ? PROFILE_LABEL[card.tool_profile] ?? card.tool_profile : null
  const rows: [string, React.ReactNode][] = []
  if (model) rows.push(["Model", model])
  if (runsOn) rows.push(["Runs on", <span key="r" title={runsOnTitle}>{runsOn}</span>])
  if (skills.length) rows.push(["Skills", <Chips key="s" items={skills} />])
  else if (card) rows.push(["Skills", card.skills.length ? "None turned on" : "None"])
  else if (typeof skillCount === "number") rows.push(["Skills", <Link key="s" className="hover:underline" href={entityHref({ kind: "agent", slug: agent.slug, tab: "skills" })}>{skillCount} {skillCount === 1 ? "skill" : "skills"}</Link>])
  if (profile) rows.push(["Access", `${profile} tools`])
  if (tools.length) rows.push(["Tools", <Chips key="t" items={tools} />])
  const memoryText = memoryLine(agent, card)
  if (memoryText) {
    const openable = onOpenMemory && (!card || card.memory.state === "available")
    rows.push(["Memory", openable ? <button key="m" type="button" className="text-left hover:underline" onClick={onOpenMemory}>{memoryText}</button> : memoryText])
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
      {details?.state === "loading" && <p role="status" className="text-label text-muted-foreground">Loading details…</p>}
      {details?.state === "error" && <p className="text-label text-muted-foreground">More details could not be loaded.</p>}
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

function memoryLine(agent: V5AgentCardAgent, card: AgentCard | null): string | null {
  if (!card) {
    const count = agent.memory_count
    return typeof count === "number" ? `${count} ${count === 1 ? "thing" : "things"} ${agent.name} remembers` : null
  }
  const memory = card.memory
  if (memory.state === "empty") return "Nothing remembered yet"
  if (memory.state !== "available") return "Memory can't be read right now"
  const updated = memory.last_updated_at ? ` · updated ${timeAgo(memory.last_updated_at)}` : ""
  return `${memory.count} ${memory.count === 1 ? "thing" : "things"} ${agent.name} remembers${updated}`
}

/** The card with the server's details, read when the card opens (V3). */
export function V5AgentCardLive(props: Omit<Parameters<typeof V5AgentCard>[0], "details">) {
  const query = useQuery({ queryKey: ["chat-v5", "agent-card", props.agent.id], queryFn: () => fetchAgentCard(props.agent.id), staleTime: 60_000, retry: false, enabled: !!props.agent.id })
  const details: V5AgentCardDetails = query.data ? { state: "ready", card: query.data } : query.isError ? { state: "error" } : { state: "loading" }
  return <V5AgentCard {...props} details={details} />
}
