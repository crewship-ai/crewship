"use client"

import { useCallback, useEffect, useRef, useState } from "react"
import { useMutation } from "@tanstack/react-query"
import { APPROVED_QUEUE_PAUSED } from "@/lib/approval-outcome"
import { apiFetch } from "@/lib/api-fetch"
import { toast } from "@/lib/toast"
import { DecisionRefSchema, E2CommandSchemas, type DecisionRef } from "@/lib/chat-e2-cards"
import type { DecisionSubmitResult } from "@/components/features/chat/decision-entity-card"

export type DecisionAnswerIntent = { answer: ReturnType<typeof E2CommandSchemas.decision_answer.parse>; key: string; uncertain?: boolean }
type DecisionAnswerOutcome = { result: DecisionSubmitResult; message?: string }
type StoredDecisionAnswer = { intent: DecisionAnswerIntent | null; rejection?: string }
/**
 * Answers still on the wire in this page, by storage key. A card can remount
 * while its answer is in flight (the run it approved starts and the card moves
 * under the new turn); the new copy waits for that request instead of calling
 * the stored intent unconfirmed. A reload empties it, so a reload still shows
 * the intent as unconfirmed and resends it only on an explicit retry.
 */
const inFlight = new Map<string, Promise<DecisionAnswerOutcome>>()
/** Call in a viewer/source-keyed child; restored intents are never auto-sent. */
export function useChatDecisionAnswer({ workspaceId, userId, chatId, reference, onChanged, onUnauthorized }: {
  workspaceId: string; userId: string; chatId: string; reference: DecisionRef; onChanged: () => void; onUnauthorized: () => void
}) {
  const source = reference.decision.source
  const storageKey = `chat-decision:${JSON.stringify([workspaceId, userId, chatId, source.type, source.id])}`
  const [initial] = useState<StoredDecisionAnswer>(() => {
    try {
      const stored = JSON.parse(sessionStorage.getItem(storageKey) ?? "null")
      if (typeof stored?.rejection === "string" && stored.version === source.version) {
        return { intent: null, rejection: stored.rejection }
      }
      if (!stored || typeof stored.key !== "string" || !stored.key) return { intent: null }
      const answer = E2CommandSchemas.decision_answer.parse(stored.answer)
      return { intent: answer.source_id === source.id ? { answer, key: stored.key, uncertain: true } : null }
    } catch { return { intent: null } }
  })
  const [recovery, setRecovery] = useState(initial.intent)
  const [message, setMessage] = useState(initial.rejection ?? "")
  const pending = useRef(recovery)
  // The request an earlier mount of this card still has on the wire, if any.
  const [handoff] = useState(() => recovery ? inFlight.get(storageKey) ?? null : null)
  const [handoffResult, setHandoffResult] = useState<DecisionSubmitResult | "waiting" | null>(handoff ? "waiting" : null)
  const mounted = useRef(true)
  useEffect(() => { mounted.current = true; return () => { mounted.current = false } }, [])
  const mutation = useMutation({ retry: false, mutationFn: async (intent: DecisionAnswerIntent): Promise<DecisionAnswerOutcome> => {
    const response = await apiFetch(`/api/v1/chats/${encodeURIComponent(chatId)}/decisions/${source.type}/${encodeURIComponent(source.id)}/answer?${new URLSearchParams({ workspace_id: workspaceId })}`, {
      method: "POST", headers: { "Content-Type": "application/json", "Idempotency-Key": intent.key }, body: JSON.stringify(intent.answer),
    })
    if (response.ok) {
      const receipt = DecisionRefSchema.parse(await response.json())
      if (receipt.decision.source.id !== source.id || receipt.decision.source.type !== source.type || receipt.entity.workspace_id !== workspaceId || receipt.anchor.run_id !== reference.anchor.run_id || receipt.anchor.trigger_message_id !== reference.anchor.trigger_message_id || receipt.decision.status === "pending" || !receipt.decision.resolution || receipt.decision.resolution.answered_by !== userId) throw new Error("Invalid source receipt")
      // The card itself says that it is approved; only the wait is news.
      if (response.headers?.get("X-Crewship-Queue-Paused") === "true" && receipt.decision.status === "approved") toast.success(APPROVED_QUEUE_PAUSED)
      return { result: "saved" }
    }
    if ([401, 403, 404].includes(response.status)) return { result: "refused" }
    if (response.status === 409) return { result: "conflict" }
    if ([400, 422].includes(response.status)) {
      const body = await response.json().catch(() => null)
      return { result: "invalid", message: typeof body?.error === "string" ? body.error : "Review the fields and try again." }
    }
    throw new Error("Unknown outcome")
  } })
  const applyOutcome = useCallback(({ result, message }: DecisionAnswerOutcome) => {
    if (result === "saved" || result === "refused" || result === "invalid") {
      pending.current = null
      setRecovery(null)
    }
    if (message) setMessage(message)
    if (result === "saved") onChanged()
    if (result === "refused") onUnauthorized()
  }, [onChanged, onUnauthorized])
  const answer = useCallback(async (body: DecisionAnswerIntent["answer"], key: string): Promise<DecisionSubmitResult> => {
    setMessage("")
    const captured: DecisionAnswerIntent = { answer: body, key }
    if (!mounted.current) return "refused"
    const previous = pending.current
    if (previous && (previous.key !== key || JSON.stringify(previous.answer) !== JSON.stringify(body))) return "conflict"
    const intent = previous ?? captured
    try {
      const stored = JSON.parse(sessionStorage.getItem(storageKey) ?? "null")
      if (stored?.key && (stored.key !== key || JSON.stringify(stored.answer) !== JSON.stringify(body))) return "conflict"
    } catch { setMessage("Your browser could not save the reply. No response was sent."); return "invalid" }
    try { sessionStorage.setItem(storageKey, JSON.stringify(intent)) } catch { setMessage("Your browser could not save the reply. No response was sent."); return "invalid" }
    pending.current = intent
    const request = (async (): Promise<DecisionAnswerOutcome> => {
      try {
        const outcome = await mutation.mutateAsync(intent)
        const { result, message } = outcome
        if (result === "saved" || result === "refused" || result === "invalid" && !intent.uncertain) {
          pending.current = null
          try {
            sessionStorage.removeItem(storageKey)
            if (result === "invalid") sessionStorage.setItem(storageKey, JSON.stringify({ rejection: message, version: source.version }))
          } catch { /* The settled outcome still reaches the mounted card. */ }
        }
        if (result === "invalid" && intent.uncertain) return { result: "unknown", message }
        return outcome
      } catch {
        intent.uncertain = true
        try { sessionStorage.setItem(storageKey, JSON.stringify(intent)) } catch { /* Keep the original durable key conservatively. */ }
        return { result: "unknown" }
      }
    })()
    inFlight.set(storageKey, request)
    try {
      const outcome = await request
      if (mounted.current) applyOutcome(outcome)
      return outcome.result
    } finally {
      if (inFlight.get(storageKey) === request) inFlight.delete(storageKey)
    }
  }, [mutation, applyOutcome, source.version, storageKey])
  // A remount during an earlier mount's request receives the same result and
  // validation feedback as the original mount.
  useEffect(() => {
    if (!handoff) return
    let live = true
    void handoff.then((outcome) => {
      if (!live) return
      applyOutcome(outcome)
      setHandoffResult(outcome.result)
    })
    return () => { live = false }
    // Once per mount: the hand-off is fixed when the card mounts.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [handoff])
  const reviewConflict = useCallback(() => {
    pending.current = null
    try { sessionStorage.removeItem(storageKey) } catch { /* A retained intent blocks a later fresh mount conservatively. */ }
  }, [storageKey])
  return { answer, recovery, reviewConflict, message, rejected: initial.rejection !== undefined, handoff: handoffResult }
}
