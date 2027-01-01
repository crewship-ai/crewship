"use client"

import { CrewFiles } from "@/components/features/crew-files/crew-files"

import { PanelEmptyText } from "./shared"
import type { BottomPanelContext } from "./types"

type FilesContext = Extract<BottomPanelContext, { kind: "agent" } | { kind: "crew" }> | null

/**
 * The dock's Files tab (D4): the crew file explorer in its wide layout, on
 * the selected agent's home or on the crew's shared folder. It is the one
 * place for files in Crews; the chat panel shows the same explorer, narrow.
 */
export function FilesTab({ workspaceId, context, onDirtyChange }: { workspaceId: string; context: FilesContext; onDirtyChange?: (dirty: boolean) => void }) {
  if (!context) return <PanelEmptyText>Select an agent or a crew to see its files.</PanelEmptyText>
  if (context.kind === "agent") {
    if (!context.crewId) return <PanelEmptyText>{context.agentName} is not in a crew, so it has no crew files.</PanelEmptyText>
    return <CrewFiles key={`agent:${context.agentId}`} layout="wide" workspaceId={workspaceId} crewId={context.crewId} crewSlug={context.crewSlug} crewName={context.crewName} people={context.people}
      agentId={context.agentId} agentSlug={context.agentSlug} agentName={context.agentName} onDirtyChange={onDirtyChange} />
  }
  return <CrewFiles key={`crew:${context.crewId}`} layout="wide" workspaceId={workspaceId} crewId={context.crewId} crewSlug={context.crewSlug} crewName={context.crewName} people={context.people} initialPlace="shared" onDirtyChange={onDirtyChange} />
}
