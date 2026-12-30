"use client"

import { useCallback, useEffect, useMemo, useRef, useState } from "react"
import { useSessionSafe } from "@/hooks/use-auth"
import { apiFetch } from "@/lib/api-fetch"
import { listAnswer } from "@/lib/list-answer"
import { amend, expire, invalidate, readThrough } from "@/lib/stale-cache"
import type { AgentBinding } from "@/components/features/integrations/composio/types"

/** A notification channel this agent may post to. Destination deliberately absent. */
export interface AgentChannel {
  id: string
  type: string
  provider?: string
  enabled: boolean
}

const NO_TOOLS: AgentBinding[] = []
const NO_CHANNELS: AgentChannel[] = []

// Every key names the person it was read for, so an answer that arrives after
// somebody else signed in stays with the one who asked.
const toolsKey = (person: string, workspaceId: string, agentId: string) => `composio:${workspaceId}:bind:${agentId}:${person}`
const channelsKey = (person: string, workspaceId: string, agentId: string) => `notify:${workspaceId}:agent-channels:${agentId}:${person}`
const usePerson = () => useSessionSafe().data?.user?.id ?? ""

/** Every reader on screen: the overview and a card over it show the same agent. */
const readers = new Set<{ scope: string; load: () => Promise<void> }>()
const scopeOf = (person: string, workspaceId: string | null | undefined, agentId: string | null) => `${person}:${workspaceId}:${agentId}`
function readAgain(scope: string, except?: () => Promise<void>) {
  for (const reader of [...readers]) if (reader.scope === scope && reader.load !== except) void reader.load()
}

/** What a write by the person signed in now reports once the server confirmed it. */
export function useConfirmAgentReach() {
  const person = usePerson()
  return useMemo(() => ({
    /** This channel was granted or revoked: show that now, then check it. */
    confirmAgentChannel(workspaceId: string, agentId: string, channel: AgentChannel, granted: boolean) {
      amend<AgentChannel[]>(channelsKey(person, workspaceId, agentId), (known) => {
        const others = known?.filter((c) => c.id !== channel.id)
        return others && granted ? [...others, channel] : others
      })
      readAgain(scopeOf(person, workspaceId, agentId))
    },
    /** This is the agent's whole set of tools; null = changed, but ask what to. */
    confirmAgentTools(workspaceId: string, agentId: string, bindings: AgentBinding[] | null) {
      amend<AgentBinding[]>(toolsKey(person, workspaceId, agentId), () => bindings ?? undefined)
      readAgain(scopeOf(person, workspaceId, agentId))
    },
  }), [person])
}

/** The server says this list is not (or no longer) ours to see. */
class Denied extends Error {}

/** One list. A refusal also drops what was known; any other failure leaves it. */
async function readList<T>(key: string, url: string, what: string, field: string): Promise<T[]> {
  const r = await apiFetch(url)
  if (r.status === 401 || r.status === 403 || r.status === 404) {
    invalidate(key)
    throw new Denied(String(r.status))
  }
  if (!r.ok) throw new Error(String(r.status))
  return listAnswer<T>(await r.json(), what, field)
}

/**
 * Everything this agent can reach outside itself: the app toolkits it may call
 * and the notification channels it may post to.
 *
 * One hook for both because they answer one question — "what can this agent
 * touch?" — that a reviewer asks in one go. Two calls behind it, cached, so
 * opening several agents in a row does not re-fetch what was just shown.
 *
 * Failed requests are reported separately from an empty set of permissions:
 * `toolkitsKnown` / `channelsKnown` are false while the server has not said.
 */
export function useAgentReach(workspaceId: string | null | undefined, agentId: string | null) {
  const person = usePerson()
  const [toolkits, setToolkits] = useState<AgentBinding[] | null>(null)
  const [channels, setChannels] = useState<AgentChannel[] | null>(null)
  const [toolkitsError, setToolkitsError] = useState<string | null>(null)
  const [channelsError, setChannelsError] = useState<string | null>(null)
  const [loading, setLoading] = useState(true)
  const generation = useRef(0)
  // The person, workspace and agent the lists on screen belong to.
  const shown = useRef("")
  const cancelPending = useCallback(() => { generation.current++ }, [])

  const load = useCallback(async () => {
    const request = ++generation.current
    setToolkitsError(null)
    setChannelsError(null)
    setLoading(true)
    // Only another agent starts empty; a refresh keeps the lists until a good answer replaces them.
    const scope = scopeOf(person, workspaceId, agentId)
    if (shown.current !== scope) {
      shown.current = scope
      setToolkits(null)
      setChannels(null)
    }
    if (!workspaceId || !agentId) {
      setLoading(false)
      return
    }
    const ws = encodeURIComponent(workspaceId)
    const id = encodeURIComponent(agentId)

    const tk = toolsKey(person, workspaceId, agentId)
    const ck = channelsKey(person, workspaceId, agentId)
    const bind = readThrough(tk, () =>
      readList<AgentBinding>(tk, `/api/v1/integrations/composio/agents/${id}/bind?workspace_id=${ws}`, "tools", "bindings"))
    const chans = readThrough(ck, () =>
      readList<AgentChannel>(ck, `/api/v1/agents/${id}/notification-channels?workspace_id=${ws}`, "channels", "channels"))

    if (bind.value) setToolkits(bind.value)
    if (chans.value) setChannels(chans.value)
    if (bind.value && chans.value) setLoading(false)

    const [t, c] = await Promise.allSettled([bind.fresh, chans.fresh])
    if (generation.current !== request) return
    if (t.status === "fulfilled") setToolkits(t.value)
    else {
      setToolkitsError("The tools could not be loaded.")
      if (t.reason instanceof Denied) setToolkits(null)
    }
    if (c.status === "fulfilled") setChannels(c.value)
    else {
      setChannelsError("The channels could not be loaded.")
      if (c.reason instanceof Denied) setChannels(null)
    }
    setLoading(false)
  }, [person, workspaceId, agentId])

  const refresh = useCallback(() => {
    if (workspaceId && agentId) {
      expire(toolsKey(person, workspaceId, agentId))
      expire(channelsKey(person, workspaceId, agentId))
    }
    const mine = load()
    readAgain(scopeOf(person, workspaceId, agentId), load)
    return mine
  }, [person, workspaceId, agentId, load])
  useEffect(() => {
    const reader = { scope: scopeOf(person, workspaceId, agentId), load }
    readers.add(reader)
    void load()
    return () => {
      readers.delete(reader)
      cancelPending()
    }
  }, [person, workspaceId, agentId, load, cancelPending])

  return {
    toolkits: toolkits ?? NO_TOOLS,
    channels: channels ?? NO_CHANNELS,
    toolkitsKnown: toolkits !== null,
    channelsKnown: channels !== null,
    toolkitsError,
    channelsError,
    loading,
    error: toolkitsError || channelsError ? "Some tools or channels could not be loaded." : null,
    refresh,
  }
}
