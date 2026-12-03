"use client"

import { AgentAvatar } from "@/components/ui/agent-avatar"

export interface V5EmptySessionAgent {
  name: string
  slug: string
  avatar_seed?: string | null
  avatar_style?: string | null
  avatar_url?: string | null
  /** A sentence about what the agent does, when the roster carries one. */
  description?: string | null
}

/**
 * A confirmed new, empty session (state "Nová prázdná relace"): the agent's
 * face, a greeting, what it does, and up to three suggestions. A suggestion
 * sends like a typed message; writing in the composer works the same.
 */
export function V5EmptySession({ agent, suggestions, disabled = false, onPick }: {
  agent: V5EmptySessionAgent
  suggestions: string[]
  disabled?: boolean
  onPick: (prompt: string) => void
}) {
  const chips = suggestions.map((s) => s.trim()).filter(Boolean).slice(0, 3)
  return (
    <div data-testid="v5-empty-session" className="flex flex-col items-center gap-3 px-4 py-12 text-center">
      <AgentAvatar seed={agent.avatar_seed ?? agent.slug} style={agent.avatar_style} avatarUrl={agent.avatar_url} className="size-11 rounded-xl" />
      <h2 className="text-heading font-semibold text-foreground">What should {agent.name} work on?</h2>
      {agent.description?.trim() && <p className="max-w-md text-body text-muted-foreground">{agent.description.trim()}</p>}
      {chips.length > 0 && (
        <div className="mt-2 flex flex-wrap justify-center gap-2">
          {chips.map((chip) => (
            <button
              key={chip}
              type="button"
              disabled={disabled}
              onClick={() => onPick(chip)}
              className="rounded-full border bg-background px-3 py-1.5 text-body text-foreground transition-colors hover:bg-accent disabled:opacity-50 coarse:min-h-[44px]"
            >
              {chip}
            </button>
          ))}
        </div>
      )}
    </div>
  )
}
