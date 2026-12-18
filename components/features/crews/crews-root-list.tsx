"use client"

import Link from "next/link"
import { Activity, MessageSquare, SearchX } from "lucide-react"

import { QuietList, QuietRow, useQuietOpen, type QuietTone } from "@/components/layout/quiet-row"
import { AgentAvatar } from "@/components/ui/agent-avatar"
import { Button } from "@/components/ui/button"
import { InlineEmpty } from "@/components/ui/inline-empty"
import { getModelLabel } from "@/lib/cli-adapters"
import { formatRelativeShort } from "@/lib/time"

import { LeadMark } from "./cr-card"
import { CrewTile } from "./crew-tile"
import { activityHrefFor } from "./crews-bar"
import { agentState, tempHireLabel, type CrewState, type PanelModel } from "./crews-panel-model"
import type { CrewsPanelAgent, CrewsPanelCrew } from "./crews-panel"

export interface RootListAgent extends CrewsPanelAgent {
  llm_model?: string | null
  last_active_at?: string | null
}

const TONE: Record<CrewState, QuietTone> = { needs: "attention", working: "running", idle: "neutral" }
const STATE_WORD: Record<CrewState, string> = { needs: "Needs you", working: "Working", idle: "Idle" }

function GroupHead({ label, count }: { label: string; count: number }) {
  return (
    <div className="flex items-center gap-1.5 px-1 pb-1.5 pt-4 first:pt-0">
      <span className="type-group-head text-muted-foreground-soft">{label}</span>
      <span className="type-group-head tabular-nums text-muted-foreground-soft">{count}</span>
    </div>
  )
}

/**
 * The /crews list (Harbor 4): the section's first list, no home page (rule 7).
 * Quiet rows of crews, or of every agent, as the panel's Crews | Agents
 * switch, view and grouping say; the detail opens under the row with the
 * main action in it (rules 4 and 6). The path says the view, so the list
 * has no heading of its own (rule 1).
 */
export function CrewsRootList({
  model,
  list,
  crews,
  onOpenCrew,
  onOpenAgent,
  onClear,
  filtered,
}: {
  model: PanelModel<CrewsPanelCrew, RootListAgent>
  list: "crews" | "agents"
  crews: CrewsPanelCrew[]
  onOpenCrew: (slug: string) => void
  onOpenAgent: (agent: { slug: string; crewSlug: string | null }) => void
  onClear: () => void
  /** A search or a view narrows the list: an empty one then offers Clear. */
  filtered: boolean
}) {
  const { toggle, isOpen } = useQuietOpen()
  const crewById = new Map(crews.map((c) => [c.id, c]))

  const agentRow = (a: RootListAgent) => {
    const st = agentState(a)
    const crew = a.crew_id ? crewById.get(a.crew_id) ?? null : null
    const temp = tempHireLabel(a)
    const lead = a.agent_role === "LEAD"
    return (
      <QuietRow
        key={a.id}
        id={`agent-${a.id}`}
        tone={TONE[st]}
        open={isOpen(`agent-${a.id}`)}
        onToggle={() => toggle(`agent-${a.id}`)}
        title={
          <span className="inline-flex items-center gap-2">
            <AgentAvatar seed={a.avatar_seed || a.name} style={a.avatar_style || a.crew?.avatar_style} avatarUrl={a.avatar_url} className="size-5 rounded-md" />
            {a.name}
            {lead && <LeadMark />}
          </span>
        }
        reason={[a.role_title, temp ? `temporary · ${temp.label}` : null].filter(Boolean).join(" · ") || undefined}
        who={crew?.name ?? "Without a crew"}
        time={a.last_active_at ? formatRelativeShort(a.last_active_at) : undefined}
      >
        <dl className="grid grid-cols-[7rem_1fr] gap-x-3 gap-y-1 text-label">
          <dt className="text-muted-foreground">Status</dt><dd>{STATE_WORD[st]}{a.status && st !== "idle" ? ` · ${a.status.toLowerCase().replace(/_/g, " ")}` : ""}</dd>
          {a.llm_model && <><dt className="text-muted-foreground">Model</dt><dd>{getModelLabel(a.llm_model)}</dd></>}
          <dt className="text-muted-foreground">Crew</dt>
          <dd>{crew ? <button type="button" className="text-primary-hover hover:underline" onClick={() => onOpenCrew(crew.slug)}>{crew.name}</button> : "Without a crew · chat only"}</dd>
        </dl>
        <div className="mt-2.5 flex flex-wrap gap-2">
          <Button size="sm" onClick={() => onOpenAgent({ slug: a.slug, crewSlug: crew?.slug ?? null })}>Open {a.name}</Button>
          <Button size="sm" variant="outline" asChild><Link href={`/chat/${encodeURIComponent(a.slug)}`}><MessageSquare className="size-3.5" aria-hidden /> Chat</Link></Button>
          <Button size="sm" variant="ghost" asChild><Link href={activityHrefFor("agent", a.id, a.name)}><Activity className="size-3.5" aria-hidden /> Activity</Link></Button>
        </div>
      </QuietRow>
    )
  }

  const empty = list === "agents" ? model.agentsShown === 0 : model.shown === 0 && model.unassigned.length === 0
  if (empty) {
    return (
      <InlineEmpty
        icon={SearchX}
        className="my-6"
        text={list === "agents" ? "No agents match" : "No crews match"}
        action={filtered ? <button type="button" className="text-primary-hover hover:underline" onClick={onClear}>Clear</button> : undefined}
      />
    )
  }

  if (list === "agents") {
    return (
      <div data-testid="crews-root-list" data-list="agents">
        {model.agentSections.map((s) => (
          <section key={s.key} aria-label={s.label || "Agents"} data-group={s.key}>
            {s.label && <GroupHead label={s.label} count={s.agents.length} />}
            <QuietList label={s.label ? `${s.label} agents` : "Agents"}>{s.agents.map(agentRow)}</QuietList>
          </section>
        ))}
      </div>
    )
  }

  return (
    <div data-testid="crews-root-list" data-list="crews">
      {model.sections.map((s) => (
        <section key={s.key} aria-label={s.label || "Crews"} data-group={s.key}>
          {s.label && <GroupHead label={s.label} count={s.rows.length} />}
          <QuietList label={s.label ? `${s.label} crews` : "Crews"}>
            {s.rows.map(({ crew, status, agents }) => {
              const live = agents.filter((a) => !a.expired_at)
              const lead = live.find((a) => a.agent_role === "LEAD") ?? null
              const working = live.filter((a) => a.status === "RUNNING")
              const reason = status.needs > 0
                ? `${status.needs} ${status.needs === 1 ? "thing needs" : "things need"} you`
                : working.length > 0 ? `${working.map((a) => a.name).join(", ")} working` : crew.description || undefined
              return (
                <QuietRow
                  key={crew.id}
                  id={`crew-${crew.id}`}
                  tone={TONE[status.state]}
                  open={isOpen(`crew-${crew.id}`)}
                  onToggle={() => toggle(`crew-${crew.id}`)}
                  title={<span className="inline-flex items-center gap-2" data-crew-row={crew.slug}><CrewTile icon={crew.icon} color={crew.color} size={20} />{crew.name}</span>}
                  reason={reason}
                  who={lead ? `Lead · ${lead.name}` : undefined}
                  time={`${live.length} ${live.length === 1 ? "agent" : "agents"}`}
                >
                  {crew.description && reason !== crew.description && <p className="text-label text-muted-foreground">{crew.description}</p>}
                  <ul className="mt-2 flex flex-wrap gap-1.5" aria-label={`${crew.name} agents`}>
                    {live.map((a) => (
                      <li key={a.id}>
                        <button
                          type="button"
                          onClick={() => onOpenAgent({ slug: a.slug, crewSlug: crew.slug })}
                          className="kit-tap inline-flex h-7 items-center gap-1.5 rounded-md border border-border px-2 text-label hover:bg-foreground/[0.04]"
                        >
                          <AgentAvatar seed={a.avatar_seed || a.name} style={a.avatar_style || a.crew?.avatar_style} avatarUrl={a.avatar_url} className="size-4 rounded" />
                          {a.name}
                          {a.agent_role === "LEAD" && <LeadMark />}
                        </button>
                      </li>
                    ))}
                    {live.length === 0 && <li className="text-label text-muted-foreground">No agents yet.</li>}
                  </ul>
                  <div className="mt-2.5 flex flex-wrap gap-2">
                    <Button size="sm" onClick={() => onOpenCrew(crew.slug)}>Open {crew.name}</Button>
                    {lead && <Button size="sm" variant="outline" asChild><Link href={`/chat/${encodeURIComponent(lead.slug)}`}><MessageSquare className="size-3.5" aria-hidden /> Chat with {lead.name}</Link></Button>}
                    <Button size="sm" variant="ghost" asChild><Link href={activityHrefFor("crew", crew.id, crew.name)}><Activity className="size-3.5" aria-hidden /> Activity</Link></Button>
                  </div>
                </QuietRow>
              )
            })}
          </QuietList>
        </section>
      ))}
      {model.unassigned.length > 0 && (
        <section aria-label="Without a crew" data-group="unassigned">
          <GroupHead label="Without a crew" count={model.unassigned.length} />
          <QuietList label="Agents without a crew">{model.unassigned.map(agentRow)}</QuietList>
        </section>
      )}
    </div>
  )
}
