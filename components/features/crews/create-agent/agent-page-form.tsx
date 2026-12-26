"use client"

import { useState } from "react"

import type { AgentRecord } from "../agent-canvas-tabs/types"
import { CreateAgentDialog, type CreateAgentDialogProps } from "./create-agent-dialog"

/**
 * The agent form on the agent's page. A newer read of the agent (its own save,
 * a status change, someone else's edit) shows the form anew from it, but never
 * under unsaved edits: those stay until they are saved or thrown away. A save
 * sends only the changed fields, so waiting overwrites nothing.
 *
 * Mount it with a key per agent and section.
 */
export function AgentPageForm({ agent, onCreated, ...props }: Omit<CreateAgentDialogProps, "open" | "onOpenChange" | "onPendingChange" | "agent"> & { agent: AgentRecord }) {
  const version = String(agent.updated_at)
  const [shown, setShown] = useState(version)
  const [pending, setPending] = useState(false)
  // The version a save has just made old: the form knows better than it does.
  const [outdated, setOutdated] = useState<string | null>(null)
  if (!pending && shown !== version && outdated !== version) setShown(version)

  return (
    <CreateAgentDialog
      key={shown}
      {...props}
      agent={agent}
      open
      onOpenChange={() => {}}
      onPendingChange={setPending}
      onCreated={(slug) => { setOutdated(version); onCreated(slug) }}
    />
  )
}
