"use client"
import { useCallback, useEffect, useState } from "react"
import { apiFetch } from "@/lib/api-fetch"
import { Button } from "@/components/ui/button"
import type { TurnPart } from "@/hooks/use-chat"
import {
  craftAgentConfirmationFromToolResult,
  craftAgentConfirmationPath,
  parseCraftAgentConfirmationState,
  type CraftAgentConfirmation,
  type CraftAgentConfirmationState,
} from "@/lib/mooring/craft-agent-tools"

const toolName = (p: TurnPart): string => p.activity?.name || (typeof p.metadata?.tool_name === "string" ? p.metadata.tool_name : "") || p.content || ""

/** The question a craft_call step put to the person (needs_confirmation), or undefined. */
export function craftConfirmationOfTool(call: TurnPart, result?: TurnPart): CraftAgentConfirmation | undefined {
  if (!/(^|__)craft_call$/.test(toolName(call))) return undefined
  const content = result ? result.content : call.activity?.output
  return content === undefined ? undefined : craftAgentConfirmationFromToolResult(content)
}

const STATE_TEXT: Record<Exclude<CraftAgentConfirmationState, "pending">, string> = {
  confirmed: "Confirmed. The agent can make this change once.",
  used: "Confirmed and done.",
  declined: "Cancelled. Nothing was changed.",
  expired: "This question expired. Nothing was changed.",
}

/**
 * Asks the person to confirm an agent change that alters a document's original
 * content. The server decides who may answer (only the person whose message
 * started the run); the card reads the current state first, so a reload shows
 * the answer that was given.
 */
export function CraftConfirmationCard({ confirmation, workspaceId, agentId, chatId }: { confirmation: CraftAgentConfirmation; workspaceId: string; agentId: string; chatId: string }) {
  const path = craftAgentConfirmationPath({ workspaceId, agentId, chatId, id: confirmation.id })
  const [state, setState] = useState<CraftAgentConfirmationState | "unavailable" | undefined>()
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string>()
  useEffect(() => {
    const ctl = new AbortController()
    apiFetch(path, { cache: "no-store", signal: ctl.signal })
      .then(async res => setState(res.ok ? parseCraftAgentConfirmationState(await res.json().catch(() => undefined)) ?? "unavailable" : "unavailable"))
      .catch(() => { if (!ctl.signal.aborted) setState("unavailable") })
    return () => ctl.abort()
  }, [path])
  const answer = useCallback(async (decision: "confirm" | "cancel") => {
    setBusy(true); setError(undefined)
    try {
      const res = await apiFetch(path, { method: "POST", cache: "no-store", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ decision }) })
      const body = await res.json().catch(() => undefined)
      const next = parseCraftAgentConfirmationState(body)
      if (res.ok && next) setState(next)
      else if (res.status === 409 && body && typeof body === "object" && (body as Record<string, unknown>).code === "confirmation_expired") setState("expired")
      else setError("Your answer could not be saved. Try again.")
    } catch {
      setError("Your answer could not be saved. Try again.")
    } finally {
      setBusy(false)
    }
  }, [path])
  // Not the person asked, or no longer in the chat: nothing to show.
  if (state === "unavailable") return null
  const pending = state === "pending" && Date.now() < confirmation.expiresAt
  return (
    <div role="group" aria-label="Confirm agent change" className="my-2 rounded-md border bg-card p-3 text-sm">
      <p className="font-medium">The agent wants to change the original document</p>
      <p className="mt-1 text-muted-foreground">{confirmation.summary}</p>
      {pending ? (
        <div className="mt-3 flex gap-2">
          <Button size="sm" disabled={busy} onClick={() => answer("confirm")}>Confirm</Button>
          <Button size="sm" variant="outline" disabled={busy} onClick={() => answer("cancel")}>Cancel</Button>
        </div>
      ) : state && state !== "pending" ? (
        <p role="status" className="mt-2 text-muted-foreground">{STATE_TEXT[state]}</p>
      ) : state === "pending" ? (
        <p role="status" className="mt-2 text-muted-foreground">{STATE_TEXT.expired}</p>
      ) : null}
      {error && <p role="alert" className="mt-2 text-destructive">{error}</p>}
    </div>
  )
}
