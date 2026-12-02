"use client"

import type { ReactNode } from "react"
import { AgentWorkTab } from "../../../right-panel-tabs/agent-work-tab"

/**
 * P7: the run's steps and what waits for you (header, from the thread), then the agent's routines, tasks and runs
 * from today's Work tab. An open decision, proposal or issue takes the whole tab, as in the old drawer.
 */
export function V5WorkTab({ agentId, workspaceId, header, takeover }: { agentId: string; workspaceId: string | null; header?: ReactNode; takeover?: ReactNode }) {
  if (takeover) return <>{takeover}</>
  return <>
    {header && <div className="p-3 pb-0">{header}</div>}
    <AgentWorkTab agentId={agentId} workspaceId={workspaceId} />
  </>
}
