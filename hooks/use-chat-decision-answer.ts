"use client"

import { useCallback, useEffect, useRef, useState } from "react"
import { useMutation } from "@tanstack/react-query"
import { apiFetch } from "@/lib/api-fetch"
import { DecisionRefSchema, E2CommandSchemas, type DecisionRef } from "@/lib/chat-e2-cards"
import type { DecisionSubmitResult } from "@/components/features/chat/decision-entity-card"

export type DecisionAnswerIntent = { answer: ReturnType<typeof E2CommandSchemas.decision_answer.parse>; key: string; uncertain?: boolean }
/**
 * Answers still on the wire in this page, by storage key. A card can remount
 * while its answer is in flight (the run it approved starts and the card moves
 * under the new turn); the new copy waits for that request instead of calling
 * the stored intent unconfirmed. A reload empties it, so a reload still shows
 * the intent as unconfirmed and resends it only on an explicit retry.
 */
const inFlight = new Map<string, Promise<DecisionSubmitResult>>()
/** Call in a viewer/source-keyed child; restored intents are never auto-sent. */
export function useChatDecisionAnswer({ workspaceId, userId, chatId, reference, onChanged, onUnauthorized }: {
  workspaceId: string; userId: string; chatId: string; reference: DecisionRef; onChanged: () => void; onUnauthorized: () => void
}) {
  const source = reference.decision.source
  const storageKey = `chat-decision:${JSON.stringify([workspaceId, userId, chatId, source.type, source.id])}`
  const [recovery] = useState<DecisionAnswerIntent | null>(() => {
    try {
      const stored = JSON.parse(sessionStorage.getItem(storageKey) ?? "null")
      if (!stored || typeof stored.key !== "string" || !stored.key) return null
      const answer = E2CommandSchemas.decision_answer.parse(stored.answer)
      return answer.source_id === source.id ? { answer, key: stored.key, uncertain: true } : null
    } catch { return null }
  })
  const [message, setMessage] = useState("")
  const pending = useRef(recovery)
  // The request an earlier mount of this card still has on the wire, if any.
  const [handoff] = useState(() => recovery ? inFlight.get(storageKey) ?? null : null)
  const [handoffResult, setHandoffResult] = useState<DecisionSubmitResult | "waiting" | null>(handoff ? "waiting" : null)
  const mounted = useRef(true)
  useEffect(() => { mounted.current = true; return () => { mounted.current = false } }, [])
  const mutation = useMutation({ retry: false, mutationFn: async (intent: DecisionAnswerIntent): Promise<DecisionSubmitResult> => {
    const response = await apiFetch(`/api/v1/chats/${encodeURIComponent(chatId)}/decisions/${source.type}/${encodeURIComponent(source.id)}/answer?${new URLSearchParams({ workspace_id: workspaceId })}`, {
      method: "POST", headers: { "Content-Type": "application/json", "Idempotency-Key": intent.key }, body: JSON.stringify(intent.answer),
    })
    if (response.ok) {
      const receipt = DecisionRefSchema.parse(await response.json())
      if (receipt.decision.source.id !== source.id || receipt.decision.source.type !== source.type || receipt.entity.workspace_id !== workspaceId || receipt.anchor.run_id !== reference.anchor.run_id || receipt.anchor.trigger_message_id !== reference.anchor.trigger_message_id || receipt.decision.status === "pending" || !receipt.decision.resolution || receipt.decision.resolution.answered_by !== userId) throw new Error("Invalid source receipt")
      return "saved"
    }
    if ([401, 403, 404].includes(response.status)) { try { sessionStorage.removeItem(storageKey) } catch { /* The source remains unavailable. */ }
      pending.current = null
      if (mounted.current) onUnauthorized(); return "refused" }
    if (response.status === 409) return "conflict"
    if ([400, 422].includes(response.status)) {
      const body = await response.json().catch(() => null)
      setMessage(typeof body?.error === "string" ? body.error : "Review the fields and try again.")
      return "invalid"
    }
    throw new Error("Unknown outcome")
  } })
  const answer = useCallback(async (body: DecisionAnswerIntent["answer"], key: string): Promise<DecisionSubmitResult> => {
    setMessage("")
    const captured: DecisionAnswerIntent = { answer: body, key }
    if (!mounted.current) return "refused"
    const previous = pending.current
    if (previous && (previous.key !== key || JSON.stringify(previous.answer) !== JSON.stringify(body))) return "conflict"
    const intent = previous ?? captured
    try {
      const stored = JSON.parse(sessionStorage.getItem(storageKey) ?? "null")
      if (stored && (stored.key !== key || JSON.stringify(stored.answer) !== JSON.stringify(body))) return "conflict"
    } catch { setMessage("Your browser could not save the reply. No response was sent."); return "invalid" }
    try { sessionStorage.setItem(storageKey, JSON.stringify(intent)) } catch { setMessage("Your browser could not save the reply. No response was sent."); return "invalid" }
    pending.current = intent
    const request = (async (): Promise<DecisionSubmitResult> => {
      try {
        const result = await mutation.mutateAsync(intent)
        if (result === "saved" || result === "invalid" && !intent.uncertain || result === "refused") { pending.current = null; sessionStorage.removeItem(storageKey) }
        if (result === "saved" && mounted.current) onChanged()
        if (result === "invalid" && intent.uncertain) return "unknown"
        return result
      } catch {
        intent.uncertain = true
        if (mounted.current) { try { sessionStorage.setItem(storageKey, JSON.stringify(intent)) } catch { /* Keep the original durable key conservatively. */ } }
        return "unknown"
      }
    })()
    inFlight.set(storageKey, request)
    try { return await request } finally { if (inFlight.get(storageKey) === request) inFlight.delete(storageKey) }
  }, [mutation, onChanged, storageKey])
  // A remount during an earlier mount's request takes over its outcome: saved
  // reconciles here (the earlier mount is gone), anything else stays a
  // recovery with its explicit retry.
  useEffect(() => {
    if (!handoff) return
    let live = true
    void handoff.then((result) => {
      if (!live) return
      if (result === "saved" || result === "refused") pending.current = null
      if (result === "saved") onChanged()
      if (result === "refused") onUnauthorized()
      setHandoffResult(result)
    })
    return () => { live = false }
    // Once per mount: the hand-off is fixed when the card mounts.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [handoff])
  const reviewConflict = useCallback(() => {
    pending.current = null
    try { sessionStorage.removeItem(storageKey) } catch { /* A retained intent blocks a later fresh mount conservatively. */ }
  }, [storageKey])
  return { answer, recovery, reviewConflict, message, handoff: handoffResult }
}
