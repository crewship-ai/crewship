// Types shared between the BottomPanel router and its tab components.
// Kept in a .ts (no JSX) so they can be imported anywhere — including
// hooks and helpers — without dragging React in.

import type { CrewFilesPeople } from "@/components/features/crew-files/places"

// Crew/agent tabs (the original set) + the context-aware tabs added for
// the Issues / Routines / Activity docks. A page passes only the subset
// that makes sense for its entity via BottomPanelProps.tabs.
export type BottomTab =
  // crew / agent
  | "exec" | "files" | "terminal"
  // issue / mission
  | "activity" | "runs" | "changes" | "comments"
  // routine
  | "schedule"
  // run / activity
  | "logs" | "trace"

// One row of GET /api/v1/crews/{crewId}/containers — mirror of
// internal/api/crew_container_inventory.go crewContainerEntry.
//
// Every metric is nullable and NULL MEANS UNMEASURED, not zero: a stopped
// container has no CPU reading, and a runtime that cannot report stats
// (apple-container) has none either. The tab renders those as "—"; rendering
// them as 0 would draw an idle container where nothing was measured.
export interface ContainerStatus {
  name: string
  image: string
  /** "running" | "stopped" | "creating" | "error" — the server's live state. */
  status: string
  /** "crew" (the agent runtime) or "sidecar" (a declared service). */
  kind?: string
  cpu_percent?: number | null
  memory_mb?: number | null
  /** Agents that run in this container — set on the crew runtime row only. */
  agent_count?: number | null
}

// Real API shape from internal/api/agent_inbox.go (verified 2026-04-28):
// peer_messages: { id, from_agent_name, from_agent_slug, to_agent_name?,
//                  question, status, created_at, direction }
// escalations are NOT in the response — only escalations_open (count).
export interface PeerMessage {
  id: string
  from_agent_name: string
  from_agent_slug: string
  to_agent_name?: string | null
  to_agent_slug?: string | null
  question: string
  response?: string | null
  status: string
  created_at: string
  direction: "incoming" | "outgoing"
  escalated?: boolean
  duration_ms?: number | null
}

export interface FileEntry {
  name: string
  /** Storage key returned by the list endpoint — `<crewID>/<slug>/<rest>`
   *  or `crews/<crewID>/shared/<rest>`. It is the entry's identity. Turn it
   *  into a request path with lib/crew-files/paths: the content routes and
   *  the listing's `subdir` take different shapes. */
  path?: string
  size?: number
  is_dir?: boolean
  modified?: string
  mod_time?: string
  /** Accepted while the crew was idle; the agent sees it when the crew next starts. */
  pending?: boolean
}

export interface LogEntry {
  // The actual shape is sidecar-defined; we render whatever string fields
  // we recognise. Most rows will have at minimum a timestamp + message.
  ts?: string
  timestamp?: string
  level?: string
  message?: string
  msg?: string
  text?: string
  [k: string]: unknown
}

export type BottomPanelContext =
  | { kind: "agent"; agentId: string; agentSlug: string; agentName: string; crewId: string | null; crewSlug: string | null; crewName?: string | null; people?: CrewFilesPeople | null }
  | { kind: "crew"; crewId: string; crewSlug: string; crewName?: string | null; people?: CrewFilesPeople | null }
  // An issue/mission in focus on the Issues page. crewId/crewSlug are the
  // owning crew (needed because issue routes are nested under the crew).
  | { kind: "mission"; missionId: string; identifier: string; title?: string; crewId: string; crewSlug: string }
  // A routine (pipeline + schedule) in focus on the Routines page.
  | { kind: "routine"; slug: string; pipelineId?: string | null; scheduleId?: string | null; name?: string }
  // A single run in focus on the Activity page.
  | { kind: "run"; runId: string; pipelineId?: string | null; pipelineSlug?: string | null }
  | null

export interface BottomPanelProps {
  workspaceId: string
  /** Currently selected entity context. Null when no selection — panel
   *  shows workspace-wide data. */
  context: BottomPanelContext
  /** Per-page tab set. When omitted the panel falls back to the original
   *  crew/agent tab list, so the Crews page keeps its exact behaviour.
   *  Issues / Routines / Activity pass their own context-relevant subset. */
  tabs?: BottomTab[]
  /** Optional initial tab + open state — lets parent (e.g. crew Files
   *  button) jump directly to a tab and expand. */
  initialTab?: BottomTab
  initialOpen?: boolean
  /** Notified when panel open state changes so parent can persist if desired. */
  onOpenChange?: (open: boolean) => void
  /** Open the panel on this tab; a new `at` opens it again (the Terminal button). */
  request?: { tab: BottomTab; at: number } | null
}
