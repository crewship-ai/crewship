"use client"

import { create } from "zustand"
import { useShallow } from "zustand/react/shallow"

/** How a question of the agent ended, told by its card to the end of the same reply. */
interface Outcome { group: string; summary: string; text: string }

const useOutcomes = create<{ byId: Record<string, Outcome> }>(() => ({ byId: {} }))

/** The card says how its question ended; undefined takes it back. */
export function tellCraftOutcome(id: string, outcome: Outcome | undefined) {
  useOutcomes.setState(({ byId }) => {
    const next = { ...byId }
    if (outcome) next[id] = outcome
    else delete next[id]
    return { byId: next }
  })
}

/**
 * The last word on a change the person was asked about. The agent finishes its
 * reply before the person answers, so the reply may still say that nothing is
 * saved. It is not rewritten; this line under it says what happened since.
 */
export function CraftConfirmationOutcomes({ group }: { group?: string }) {
  const outcomes = useOutcomes(useShallow(({ byId }) => group ? Object.values(byId).filter(o => o.group === group) : []))
  if (outcomes.length === 0) return null
  return <div data-testid="craft-confirmation-outcomes" className="my-2 flex flex-col gap-1 border-l-2 pl-3 text-sm">
    {outcomes.map((o, i) => <p key={i}>
      {outcomes.length > 1 && <span className="text-muted-foreground">{o.summary}: </span>}
      <span className="font-medium">{o.text}</span>
      <span className="text-muted-foreground"> The agent wrote its reply before it could know this.</span>
    </p>)}
  </div>
}
