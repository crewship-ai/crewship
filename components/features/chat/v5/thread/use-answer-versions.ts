"use client"

import { useEffect, useMemo, useRef, useState } from "react"
import { apiFetch } from "@/lib/api-fetch"
import { encodeApiPathSegment } from "@/lib/api-path-segment"
import { messagesToTurns, type ChatTurn } from "@/hooks/use-chat"
import type { HistoryMessage } from "@/hooks/use-chat-history"
import type { SupersededInfo } from "@/lib/chat-v5-api"

export type VersionedMessage = HistoryMessage & { superseded?: SupersededInfo }

/**
 * The earlier answers of each live answer (PRD V8), oldest first, keyed by
 * the live answer's run id. An answer-again record names the run that
 * replaced the answer (`by_run_id`), so the chain is followed back run by
 * run. Answers replaced by an edit are left out: their question is gone, so
 * showing them under the new question would misstate what they answered.
 */
export function answerVersionChains(messages: VersionedMessage[], live: Iterable<string> = []): Map<string, VersionedMessage[]> {
  const replacedBy = new Map<string, VersionedMessage>()
  // The live answers' runs: from the messages themselves (a ?versions=1 read)
  // and from `live`, the runs of the thread already shown (a
  // ?versions=superseded read carries only the replaced answers).
  const liveRuns = new Set(live)
  for (const m of messages) {
    if (m.role !== "assistant" || !m.run_id) continue
    const by = m.superseded?.by_run_id
    if (!m.superseded) { liveRuns.add(m.run_id); continue }
    if (by && m.superseded.reason === "answer_again") replacedBy.set(by, m) // the last answer of that run wins
  }
  const chains = new Map<string, VersionedMessage[]>()
  for (const run of liveRuns) {
    const chain: VersionedMessage[] = []
    const seen = new Set<string>([run])
    let cursor = replacedBy.get(run)
    while (cursor && cursor.run_id && !seen.has(cursor.run_id)) {
      chain.unshift(cursor)
      seen.add(cursor.run_id)
      cursor = replacedBy.get(cursor.run_id)
    }
    if (chain.length > 0) chains.set(run, chain)
  }
  return chains
}

function versionTurn(m: VersionedMessage): ChatTurn | undefined {
  return messagesToTurns([{
    id: m.id,
    role: "assistant",
    content: m.content,
    parts: m.parts,
    runId: m.run_id,
    timestamp: new Date(m.ts),
    metadata: m.metadata,
  }])[0]
}

/**
 * What makes a fresh versions read worth it: the chat was opened, or the
 * newest answer was replaced without a new question (answer again, edit).
 * A plain new exchange adds a question too, so it does not re-read.
 */
export function versionsReadKey(turns: ChatTurn[]): { questions: number; lastRun?: string } {
  let questions = 0
  let lastRun: string | undefined
  for (const t of turns) {
    if (t.role === "user") questions++
    else if (t.role === "assistant" && t.runId) lastRun = t.runId
  }
  return { questions, lastRun }
}

/**
 * Reads the chat's earlier answers (`GET …/messages?versions=superseded`, only
 * the replaced messages: the thread already holds the live transcript) when
 * the chat opens and after a rerun replaced its newest answer, never during a
 * stream. The chains hang off the live answers of `turns`.
 */
export function useAnswerVersions({ sessionId, workspaceId, turns, isStreaming, enabled }: {
  sessionId: string
  workspaceId?: string
  turns: ChatTurn[]
  isStreaming: boolean
  enabled: boolean
}): Map<string, ChatTurn[]> {
  const [versions, setVersions] = useState<{ sid: string; replaced: VersionedMessage[] }>({ sid: "", replaced: [] })
  const read = useRef<{ sid: string; questions: number; lastRun?: string } | null>(null)
  const { questions, lastRun } = versionsReadKey(turns)
  // The live answers' runs, as one string so the chains are rebuilt only when
  // they change (not on every streamed token).
  const liveKey = turns.flatMap((t) => (t.role === "assistant" && t.runId ? [t.runId] : [])).join("\n")

  useEffect(() => {
    if (!enabled || isStreaming || !workspaceId || !lastRun) return
    const segment = encodeApiPathSegment(sessionId)
    if (!segment) return
    const before = read.current
    const opened = !before || before.sid !== sessionId
    const replaced = !!before && before.sid === sessionId && before.questions === questions && before.lastRun !== lastRun
    const key = { sid: sessionId, questions, lastRun }
    // A read that is cancelled (a send started) leaves the key, so it runs again.
    if (!opened && !replaced) { read.current = key; return }
    let cancelled = false
    void (async () => {
      try {
        const r = await apiFetch(`/api/v1/chats/${segment}/messages?workspace_id=${encodeURIComponent(workspaceId)}&versions=superseded`)
        if (!r.ok || cancelled) return
        const data = await r.json() as { messages?: VersionedMessage[] } | null
        if (cancelled || !Array.isArray(data?.messages)) return
        read.current = key
        setVersions({ sid: sessionId, replaced: data.messages.filter((m) => !!m?.superseded) })
      } catch { /* versions are an extra: the thread works without them */ }
    })()
    return () => { cancelled = true }
  }, [enabled, isStreaming, sessionId, workspaceId, questions, lastRun])

  const replaced = versions.sid === sessionId ? versions.replaced : null
  return useMemo(() => {
    if (!replaced?.length) return EMPTY
    const chains = new Map<string, ChatTurn[]>()
    for (const [run, chain] of answerVersionChains(replaced, liveKey ? liveKey.split("\n") : [])) {
      const turns = chain.map(versionTurn).filter((t): t is ChatTurn => !!t)
      if (turns.length) chains.set(run, turns)
    }
    return chains
  }, [replaced, liveKey])
}

const EMPTY = new Map<string, ChatTurn[]>()
