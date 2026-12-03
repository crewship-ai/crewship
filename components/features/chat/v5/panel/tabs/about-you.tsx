"use client"

import { useState } from "react"

import { ConfirmDialog } from "@/components/ui/confirm-dialog"
import { useWorkspaceResource } from "@/components/features/crews/memory-workspace"
import { preferenceLabel } from "@/components/features/crews/preference-categories"
import { useSession } from "@/hooks/use-auth"
import { useAgentPreferences } from "@/hooks/use-feedback-preferences"
import { apiFetch } from "@/lib/api-fetch"

import { preferenceStatusLabel } from "../../../right-panel-tabs/preferences-tab"
import { Group, MemoryRow, plainMemoryText } from "./memory-list"

interface UserModel { exists: boolean; facts?: { key: string; value: string }[] }
interface PeerCards { peers?: { id: string; agent_slug: string; content?: string }[] }

/** One line about the person, from whichever store keeps it. */
export interface V5AboutYouItem { id: string; text: string; meta: string; kind: "preference" | "profile" | "note" }

/** The lines of an agent's notes about working with the person: no headings, rules or fences, markdown stripped. */
export function noteLines(content: string | undefined): string[] {
  if (!content) return []
  let fence = false
  const out: string[] = []
  for (const line of content.split("\n")) {
    if (/^\s*(```|~~~)/.test(line)) { fence = !fence; continue }
    if (fence || /^\s*(#{1,6}\s|---+\s*$|<!--)/.test(line)) continue
    const text = plainMemoryText(line)
    if (text) out.push(text)
  }
  return out
}

/**
 * "About you" (P8): what the agent keeps about the person it is talking with,
 * from the three stores the backend has for that:
 *
 * - preferences from the person's feedback to this agent (`/agents/{id}/peers`), deletable one by one;
 * - profile facts the workspace keeps about the person (`/users/me/user-model`), shared by every agent, deletable
 *   one by one;
 * - this agent's notes about working with the person (`/users/me/peer-cards`, its own card only), read-only here:
 *   the server forgets them only all at once, for every agent (Manage memory).
 *
 * The footer is the person's own switch ("Personal memory on · Turn off and forget"), workspace-wide.
 */
export function V5AboutYou({ agentId, workspaceId, agentName, agentSlug, query, refresh = 0 }: { agentId: string; workspaceId: string; agentName: string; agentSlug: string | null; query: string; refresh?: number }) {
  const session = useSession()
  const userId = session.data?.user.id ?? ""
  const { entries, consent, change, setConsent } = useAgentPreferences(workspaceId, userId, agentId)
  const [revision, setRevision] = useState(0)
  const ws = `workspace_id=${encodeURIComponent(workspaceId)}`
  // `refresh` moves when the chat's Remember card saved or undid something (memory-tab.tsx).
  const model = useWorkspaceResource<UserModel>(userId ? `/api/v1/users/me/user-model?${ws}` : "", revision + refresh)
  const cards = useWorkspaceResource<PeerCards>(userId ? `/api/v1/users/me/peer-cards?${ws}` : "", revision + refresh)
  const [confirmOff, setConfirmOff] = useState(false)
  const [switchError, setSwitchError] = useState<string | null>(null)

  if (!userId) return null
  const optedOut = consent.data?.opted_out === true

  const preferences = (entries.data ?? []).filter((entry) => entry.status !== "withdrawn")
  const facts = model.data?.exists ? model.data.facts ?? [] : []
  const card = agentSlug ? cards.data?.peers?.find((peer) => peer.agent_slug === agentSlug) : undefined
  const notes = noteLines(card?.content)

  const forgetFact = async (key: string) => {
    const response = await apiFetch(`/api/v1/users/me/user-model/facts/${encodeURIComponent(key)}?${ws}`, { method: "DELETE" })
    if (!response.ok && response.status !== 404) throw new Error("This couldn't be forgotten. Try again.")
    setRevision((n) => n + 1)
  }

  const rows = [
    ...preferences.map((entry) => ({ id: `p:${entry.id}`, text: entry.reason || entry.value, meta: `Preference from your feedback · ${preferenceStatusLabel(entry.status)}`,
      onDelete: () => change.mutateAsync({ entry }).then(() => undefined) })),
    ...facts.map((fact) => ({ id: `f:${fact.key}`, text: `${preferenceLabel(fact.key)}: ${fact.value}`, meta: "Your profile · every agent in this workspace uses it",
      onDelete: () => forgetFact(fact.key) })),
    ...notes.map((text, i) => ({ id: `n:${i}`, text, meta: `${agentName}’s notes about working with you · forget them in Manage memory`, onDelete: undefined })),
  ]
  const q = query.trim().toLowerCase()
  const shown = q ? rows.filter((row) => row.text.toLowerCase().includes(q)) : rows
  const loading = entries.isPending || (!model.data && !model.error)

  return <Group id="you" title="About you" count={shown.length} defaultOpen forceOpen={!!q && shown.length > 0}>
    {shown.length > 0 ? <ul>{shown.map((row) => <MemoryRow key={row.id} text={row.text} meta={row.meta} onDelete={row.onDelete} confirmText="Forget this?" />)}</ul>
      : <p className="px-1.5 py-1 text-xs text-muted-foreground">{q ? "Nothing matches." : loading ? "Loading…" : optedOut ? `${agentName} doesn’t keep anything about you while personal memory is off.` : `${agentName} hasn’t kept anything about you yet. Preferences you give in feedback show up here.`}</p>}
    {consent.data && <p data-testid="v5-personal-memory" className="flex flex-wrap items-center gap-1 px-1.5 pt-1.5 text-micro text-muted-foreground">
      <span>Personal memory {optedOut ? "off" : "on"}</span><span aria-hidden>·</span>
      <button type="button" disabled={setConsent.isPending} onClick={() => {
        setSwitchError(null)
        if (optedOut) setConsent.mutateAsync(false).catch(() => setSwitchError("The setting wasn’t changed. Try again."))
        else setConfirmOff(true)
      }} className="text-primary hover:underline disabled:opacity-60 coarse:min-h-[44px]">{optedOut ? "Turn on" : "Turn off and forget"}</button>
    </p>}
    {switchError && <p role="alert" className="px-1.5 text-micro text-destructive">{switchError}</p>}
    <ConfirmDialog open={confirmOff} onOpenChange={setConfirmOff} title="Turn off personal memory?"
      description="This forgets your existing personal preferences and profiles throughout this workspace. Your feedback remains."
      confirmLabel="Turn off and forget" destructive
      onConfirm={() => setConsent.mutateAsync(true).then(() => setRevision((n) => n + 1)).catch(() => setSwitchError("The setting wasn’t changed. Try again."))} />
  </Group>
}
