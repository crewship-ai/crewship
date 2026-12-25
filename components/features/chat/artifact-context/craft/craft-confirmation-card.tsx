"use client"
import { useCallback, useEffect, useRef, useState } from "react"
import { apiFetch } from "@/lib/api-fetch"
import { Button } from "@/components/ui/button"
import type { TurnPart } from "@/hooks/use-chat"
import { useSheetPanel } from "../sheet/sheet-panel-context"
import {
  craftAgentConfirmationFromToolResult,
  craftAgentConfirmationPath,
  parseCraftAgentConfirmationState,
  type CraftAgentConfirmation,
  type CraftAgentConfirmationState,
} from "@/lib/mooring/craft-agent-tools"
import { isTool } from "../../v5/cards/tool-part"
import { tellCraftOutcome } from "./craft-confirmation-outcome"

const toolName = (p: TurnPart): string => p.activity?.name || (typeof p.metadata?.tool_name === "string" ? p.metadata.tool_name : "") || p.content || ""

/** The question a craft_call step put to the person (needs_confirmation), or undefined. */
export function craftConfirmationOfTool(call: TurnPart, result?: TurnPart): CraftAgentConfirmation | undefined {
  if (!isTool(toolName(call), "craft_call")) return undefined
  const content = result ? result.content : call.activity?.output
  return content === undefined ? undefined : craftAgentConfirmationFromToolResult(content)
}

const STATE_TEXT: Record<Exclude<CraftAgentConfirmationState, "pending"> | "answered", string> = {
  confirmed: "Confirmed. The change is being made.",
  used: "Confirmed and done.",
  declined: "Cancelled. Nothing was changed.",
  expired: "This question expired. Nothing was changed.",
  answered: "This question was already answered in another window.",
}

const POLL_MS = 3000

/** What the server says beside the state: the saved version, or why there is none. */
function resultOf(raw: unknown): { version?: number; message?: string } {
  const r = (raw ?? {}) as Record<string, unknown>
  return {
    version: Number.isSafeInteger(r.version) && (r.version as number) > 0 ? r.version as number : undefined,
    message: typeof r.message === "string" && r.message.length <= 500 && r.message ? r.message : undefined,
  }
}

/**
 * Asks the person to confirm an agent change that alters a document's original
 * content. The server decides who may answer (only the person whose message
 * started the run); the card reads the current state first, so a reload shows
 * the answer that was given. On Confirm the server makes the change itself, so
 * the card shows the saved version or why nothing was changed.
 */
export function CraftConfirmationCard({ confirmation, workspaceId, agentId, chatId, group }: {
  confirmation: CraftAgentConfirmation; workspaceId: string; agentId: string; chatId: string
  /** The reply this card belongs to; CraftConfirmationOutcomes with the same group repeats the result under it. */
  group?: string
}) {
  const path = craftAgentConfirmationPath({ workspaceId, agentId, chatId, id: confirmation.id })
  const [state, setState] = useState<CraftAgentConfirmationState | "answered" | "unavailable" | undefined>()
  const [result, setResult] = useState<{ version?: number; message?: string }>({})
  const [busy, setBusy] = useState<"confirm" | "cancel" | null>(null)
  const panel = useSheetPanel()
  const noteDocument = panel?.noteDocument
  // Only a change confirmed here opens the document, not an old card.
  const answered = useRef(false)
  const [error, setError] = useState<string>()
  useEffect(() => {
    const ctl = new AbortController()
    apiFetch(path, { cache: "no-store", signal: ctl.signal })
      .then(async res => {
        const body = res.ok ? await res.json().catch(() => undefined) : undefined
        if (ctl.signal.aborted) return
        setState(parseCraftAgentConfirmationState(body) ?? "unavailable")
        setResult(resultOf(body))
      })
      .catch(() => { if (!ctl.signal.aborted) setState("unavailable") })
    return () => ctl.abort()
  }, [path])
  // Confirmed in another window, or a change still under way.
  const waiting = state === "confirmed" && !result.message && !busy
  useEffect(() => {
    if (!waiting) return
    const ctl = new AbortController()
    const timer = setInterval(() => {
      apiFetch(path, { cache: "no-store", signal: ctl.signal })
        .then(async res => {
          const body = res.ok ? await res.json().catch(() => undefined) : undefined
          const next = parseCraftAgentConfirmationState(body)
          if (ctl.signal.aborted || !next) return
          setState(next)
          setResult(resultOf(body))
        })
        .catch(() => {})
    }, POLL_MS)
    return () => { ctl.abort(); clearInterval(timer) }
  }, [path, waiting])
  useEffect(() => {
    if (state !== "used" || !result.version || !answered.current) return
    answered.current = false
    noteDocument?.(confirmation.pageId)
  }, [state, result.version, noteDocument, confirmation.pageId])
  const answer = useCallback(async (decision: "confirm" | "cancel") => {
    setBusy(decision); setError(undefined); setResult({})
    answered.current = decision === "confirm"
    try {
      const res = await apiFetch(path, { method: "POST", cache: "no-store", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ decision }) })
      const body = await res.json().catch(() => undefined)
      const next = parseCraftAgentConfirmationState(body)
      const code = res.status === 409 && body && typeof body === "object" ? (body as Record<string, unknown>).code : undefined
      if (res.ok && next) { setState(next); setResult(resultOf(body)) }
      else if (code === "confirmation_expired") setState("expired")
      else if (code === "confirmation_answered") {
        // Another window gave the other answer: that one counts, so the card shows it and asks no more.
        answered.current = false
        setState("answered")
        const now = await apiFetch(path, { cache: "no-store" }).then(r => r.ok ? r.json() : undefined).catch(() => undefined)
        const given = parseCraftAgentConfirmationState(now)
        if (given && given !== "pending") { setState(given); setResult(resultOf(now)) }
      }
      else setError("Your answer could not be saved. Try again.")
    } catch {
      setError("Your answer could not be saved. Try again.")
    } finally {
      setBusy(null)
    }
  }, [path])
  // An open card expires by itself, without a reload.
  const [late, setLate] = useState(false)
  useEffect(() => {
    if (state !== "pending") return
    const timer = setTimeout(() => setLate(true), Math.min(Math.max(0, confirmation.expiresAt - Date.now()), 2 ** 31 - 1))
    return () => clearTimeout(timer)
  }, [state, confirmation.expiresAt])
  // An answer on its way is not expired, however long the change takes.
  const pending = state === "pending" && (busy !== null || !late && Date.now() < confirmation.expiresAt)
  const text = !state || state === "unavailable" || pending ? undefined
    : state === "pending" ? STATE_TEXT.expired
    : result.message ?? (state === "used" && result.version ? `Confirmed and saved as version ${result.version}.` : STATE_TEXT[state])
  const { id, summary } = confirmation
  useEffect(() => {
    if (!group || !text) return
    tellCraftOutcome(id, { group, summary, text })
    return () => tellCraftOutcome(id, undefined)
  }, [group, id, summary, text])
  // Not the person asked, or no longer in the chat: nothing to show.
  if (state === "unavailable") return null
  return (
    <div role="group" aria-label="Confirm agent change" className="my-2 rounded-md border bg-card p-3 text-sm">
      <p className="font-medium">The agent wants to change the original document</p>
      <p className="mt-1 text-muted-foreground">{confirmation.summary}</p>
      {pending ? (
        <div className="mt-3 flex gap-2">
          <Button size="sm" disabled={busy !== null} onClick={() => answer("confirm")}>{busy === "confirm" ? "Saving…" : "Confirm"}</Button>
          <Button size="sm" variant="outline" disabled={busy !== null} onClick={() => answer("cancel")}>Cancel</Button>
        </div>
      ) : state && state !== "pending" ? (
        <>
          <p role="status" className="mt-2 text-muted-foreground">{text}</p>
          {state === "confirmed" && result.message && <Button size="sm" variant="outline" className="mt-2" disabled={busy !== null} onClick={() => answer("confirm")}>Try again</Button>}
        </>
      ) : state === "pending" ? (
        <p role="status" className="mt-2 text-muted-foreground">{text}</p>
      ) : null}
      {error && <p role="alert" className="mt-2 text-destructive">{error}</p>}
    </div>
  )
}
