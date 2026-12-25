"use client"

import { useEffect, useSyncExternalStore } from "react"
import type { TurnPart } from "@/hooks/use-chat"
import { isTool, toolInputOf, toolOutcomeOf } from "../../v5/cards/tool-part"

const turns = new Set<Set<string>>()
const listeners = new Set<() => void>()
const notify = () => listeners.forEach(tell => tell())
const subscribe = (tell: () => void) => { listeners.add(tell); return () => { listeners.delete(tell) } }

// Keep only the identity and base version, never a draft manifest or tool output.
export function useRunningAppPublish(tools: readonly { call: TurnPart; result?: TurnPart }[], workspaceId: string | undefined, live: boolean) {
  const keys = live && workspaceId ? tools.flatMap(({ call, result }) => {
    const name = call.activity?.name || String(call.metadata?.tool_name ?? call.content)
    if (!isTool(name, "artifact_publish") || toolOutcomeOf(call, result) || (call.activity && call.activity.state !== "running")) return []
    const { slug, base_version: base } = toolInputOf(call)
    if (typeof slug !== "string" || !slug || !["number", "string"].includes(typeof base) || !/^[1-9]\d*$/.test(String(base))) return []
    return [JSON.stringify([workspaceId, slug, String(base)])]
  }).join("\n") : ""
  useEffect(() => {
    if (!keys) return
    const turn = new Set(keys.split("\n"))
    turns.add(turn)
    notify()
    return () => { turns.delete(turn); notify() }
  }, [keys])
}

export function useAppPublishing(workspaceId: string, slug: string, version: number, enabled: boolean) {
  const key = JSON.stringify([workspaceId, slug, String(version)])
  return useSyncExternalStore(subscribe, () => enabled && [...turns].some(turn => turn.has(key)), () => false)
}
