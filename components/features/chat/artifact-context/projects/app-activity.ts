"use client"

import { useEffect, useMemo, useRef, useSyncExternalStore } from "react"
import type { TurnPart } from "@/hooks/use-chat"
import { sha256Hex } from "@/lib/slides/sha256"
import { isTool, toolInputOf, toolOutcomeOf } from "../../v5/cards/tool-part"
import type { ArtifactFile } from "./types"

// Publish sends the entire manifest. Compare screen signatures, never put
// unpublished names, text or file paths into the activity store.
const signature = (value: string) => sha256Hex(new TextEncoder().encode(value))
function screens(files: unknown): Map<string, string> | undefined {
  if (!Array.isArray(files)) return
  const app = files.filter(file => file?.path === "app.json")
  if (app.length !== 1 || typeof app[0].content !== "string") return
  try {
    const list = JSON.parse(app[0].content)?.screens
    if (!Array.isArray(list)) return
    const result = new Map<string, string>()
    for (const screen of list) {
      if (typeof screen?.id !== "string") return
      const id = signature(screen.id)
      if (result.has(id)) return
      result.set(id, signature(JSON.stringify(screen)))
    }
    return result
  } catch { return }
}

type Update = { key: string; screens: Map<string, string> | undefined }
const updates = new Set<Update>()
const listeners = new Set<() => void>()
const notify = () => listeners.forEach(tell => tell())
const subscribe = (tell: () => void) => { listeners.add(tell); return () => { listeners.delete(tell) } }

export function useRunningAppPublish(tools: readonly { call: TurnPart; result?: TurnPart }[], workspaceId: string | undefined, live: boolean) {
  const active = useRef(new Map<string, Update>())
  useEffect(() => {
    const calls = active.current
    return () => {
      if (!calls.size) return
      calls.forEach(update => updates.delete(update))
      calls.clear()
      notify()
    }
  }, [])
  useEffect(() => {
    const calls = active.current
    const keep = new Set<string>()
    let changed = false
    for (const { call, result } of live && workspaceId ? tools : []) {
      const name = call.activity?.name || String(call.metadata?.tool_name ?? call.content)
      if (!isTool(name, "artifact_publish") || toolOutcomeOf(call, result) || (call.activity && call.activity.state !== "running")) continue
      const { slug, base_version: base, files } = toolInputOf(call)
      if (typeof slug !== "string" || !slug || !["number", "string"].includes(typeof base) || !/^[1-9]\d*$/.test(String(base))) continue
      const key = JSON.stringify([workspaceId, slug, String(base)])
      const id = JSON.stringify([call.id, key])
      keep.add(id)
      if (calls.get(id)?.screens) continue
      const next = screens(files)
      const previous = calls.get(id)
      if (previous && !next) continue
      if (previous) updates.delete(previous)
      const update = { key, screens: next }
      calls.set(id, update)
      updates.add(update)
      changed = true
    }
    for (const [id, update] of calls) {
      if (keep.has(id)) continue
      calls.delete(id)
      updates.delete(update)
      changed = true
    }
    if (changed) notify()
  }, [tools, workspaceId, live])
}

export function useAppPublishing(workspaceId: string, slug: string, version: number, files: ArtifactFile[] | undefined, labels: ReadonlyMap<string, string>) {
  const key = JSON.stringify([workspaceId, slug, String(version)])
  const update = useSyncExternalStore(subscribe, () => files && [...updates].findLast(item => item.key === key), () => undefined)
  return useMemo(() => {
    if (!update) return
    const next = update.screens
    const current = screens(files)
    if (!next || !current) return "The agent is saving the app…"
    if (next.size !== current.size || [...current.keys()].some(id => !next.has(id))) return "The agent is changing app screens…"
    const changed = [...labels].filter(([id]) => {
      const key = signature(id)
      return current.has(key) && next.get(key) !== current.get(key)
    })
    if (changed.length > 1) return `The agent is updating ${changed.length} screens…`
    const title = changed[0]?.[1]?.trim()
    if (title && title.length <= 40) return `The agent is updating ${title}…`
    return "The agent is saving app.json…"
  }, [files, labels, update])
}

/** What is different in the App after a save, for a person who may change it. Says nothing when no screen is. */
export function appChange(before: ArtifactFile[], after: ArtifactFile[], agent: boolean): string | undefined {
  const was = screens(before), now = screens(after)
  if (!was || !now) return
  const titles = (JSON.parse(after.find(file => file.path === "app.json")!.content) as { screens: { id: string; title?: unknown }[] }).screens
    .filter(({ id }) => { const key = signature(id); return was.get(key) !== now.get(key) }).map(({ title }) => typeof title === "string" ? title.trim() : "")
  const what = titles.length > 1 ? `${titles.length} screens` : titles.length ? titles[0] && titles[0].length <= 40 ? titles[0] : "a screen"
    : [...was.keys()].some(id => !now.has(id)) ? "app screens" : ""
  return what && (agent ? `The agent updated ${what}` : `Updated ${what}`)
}
