"use client"

import { useCallback, useEffect, useRef } from "react"
import { usePathname } from "next/navigation"
import { useGuardedRouter as useRouter } from "@/hooks/use-navigation-guard"
import { toast } from "@/lib/toast"
import { useRealtimeEvent } from "@/hooks/use-realtime"
import { useWorkspace } from "@/hooks/use-workspace"
import { apiFetch } from "@/lib/api-fetch"
import { onChatRunCompleted } from "@/lib/chat-run-completed"
import { isViewingAgentChat } from "@/lib/chat-viewing"

function asString(v: unknown): string | undefined {
  return typeof v === "string" ? v : undefined
}

/** "@scout" → "Scout": a toast names the agent the way a person would. */
function agentName(slug: string | undefined): string {
  const s = (slug ?? "").trim().replace(/^@/, "")
  if (!s) return "An agent"
  return s.charAt(0).toUpperCase() + s.slice(1)
}

/**
 * The agent's display name from a run event. The server sends `agent_id` and
 * `agent_name` (internal/api/internal_runs.go); the ID is never shown — a run
 * without a name is "An agent", not "Cmwmhev…".
 */
function runAgent(payload: Record<string, unknown>): string {
  const name = asString(payload.agent_name)?.trim() || asString(payload.agent_slug)
  return agentName(name)
}

/** "overdue-invoice-reminders" → "Overdue invoice reminders", until the name arrives. */
export function routineLabel(slug: string): string {
  const s = slug.replace(/[-_]+/g, " ").trim()
  return s ? s.charAt(0).toUpperCase() + s.slice(1) : "routine"
}

/** A wait step the person denied: the run stopped because they said no. */
const DENIED = /\(approval\) denied\s*$/i

// Routine names by workspace and slug, read once per session.
const routineNames = new Map<string, string>()
async function routineName(workspaceId: string | null | undefined, slug: string): Promise<string | null> {
  if (!workspaceId) return null
  const key = `${workspaceId}:${slug}`
  const known = routineNames.get(key)
  if (known) return known
  try {
    const res = await apiFetch(`/api/v1/workspaces/${encodeURIComponent(workspaceId)}/pipelines/${encodeURIComponent(slug)}`)
    if (!res.ok) return null
    const name = ((await res.json()) as { name?: unknown }).name
    if (typeof name !== "string" || name.trim() === "") return null
    routineNames.set(key, name)
    return name
  } catch {
    return null
  }
}

/**
 * Realtime toasts (Harbor 2 G16 / v67 feedback rules): a failure stays until
 * it is closed; the same failure again folds into one toast with "×N" instead
 * of stacking; an escalation is an Inbox matter — on /inbox it is already on
 * screen, so it does not toast there. A mission start is visible in Activity
 * and no longer interrupts.
 */
export function RealtimeToasts() {
  const { workspaceId } = useWorkspace()
  const pathname = usePathname()
  const router = useRouter()
  const onInbox = pathname === "/inbox" || (pathname?.startsWith("/inbox/") ?? false)
  const onInboxRef = useRef(onInbox)
  onInboxRef.current = onInbox
  // Repeat counts per toast id, so "Scout couldn't finish the run" ×3 is one toast.
  const repeats = useRef(new Map<string, number>())
  const counted = (id: string, title: string) => {
    const n = (repeats.current.get(id) ?? 0) + 1
    repeats.current.set(id, n)
    return n > 1 ? `${title} ×${n}` : title
  }
  // An agent toast may group failures from several conversations. Only a
  // single identified failure can be retired by a confirmed chat result.
  const failedRun = useRef(new Map<string, string>())
  const onDismiss = (id: string) => () => {
    repeats.current.delete(id)
    failedRun.current.delete(id)
  }
  useEffect(() => onChatRunCompleted((agentId, runId) => {
    const id = `run-failed:${agentId}`
    if (failedRun.current.get(id) !== runId || repeats.current.get(id) !== 1) return
    failedRun.current.delete(id)
    repeats.current.delete(id)
    toast.dismiss(id)
  }), [])

  // The current workspace was deleted out from under this tab (#890). The
  // deleting tab redirects itself via onDelete; this catches every OTHER
  // connected tab/user still sitting in it. Guard by id — the provider only
  // subscribes to the current workspace channel, but stay defensive. Toast
  // first, then hard-redirect to "/" (mirrors settings-layout's onDelete) so
  // the app re-resolves to a live workspace instead of hammering dead routes.
  useRealtimeEvent(
    "workspace.deleted",
    useCallback((event) => {
      const deletedId = asString(event.payload.id)
      if (!workspaceId || deletedId !== workspaceId) return
      toast.error("This workspace was deleted", {
        description: "Redirecting you out…",
        duration: 3000,
      })
      window.setTimeout(() => { window.location.href = "/" }, 1200)
    }, [workspaceId]),
  )

  useRealtimeEvent(
    "escalation.created",
    useCallback((event) => {
      // Already on screen in the Inbox; the bell's dot carries it elsewhere too.
      if (onInboxRef.current) return
      // The server names the asking agent `from_slug` (escalation_handler.go).
      const agent = agentName(asString(event.payload.from_slug) ?? asString(event.payload.agent_slug))
      toast.info(`${agent} needs your decision`, {
        description: "It is waiting in your Inbox.",
        action: { label: "Open", onClick: () => router.push("/inbox") },
      })
    }, [router]),
  )

  useRealtimeEvent(
    "run.failed",
    useCallback((event) => {
      // Backend uses the same `run.failed` event for both FAILED and
      // CANCELLED runs. CANCELLED happens when the user navigates away
      // mid-stream (the WS drops, the orchestrator stops the agent) —
      // that's an expected user action, not a failure to surface.
      if (asString(event.payload.status) === "CANCELLED") return
      const agent = runAgent(event.payload)
      const id = `run-failed:${asString(event.payload.agent_id) ?? agent}`
      const runId = asString(event.payload.run_id)
      if (runId && asString(event.payload.agent_id)) failedRun.current.set(id, runId)
      const timedOut = asString(event.payload.status) === "TIMEOUT"
      // No duration: a failure stays until it is closed (lib/toast). The
      // reason is not repeated here: raw errors belong to the run's own
      // diagnostics, which only the people allowed to read them can open.
      toast.error(counted(id, timedOut ? `${agent} ran out of time` : `${agent} couldn’t finish the run`), {
        id,
        // A task handed over from a document keeps its answer there, for the
        // person who asked; Activity has no reason to show.
        description: asString(event.payload.document_task) === "true"
          ? "The document shows the reason to the person who asked."
          : "Details are in Activity.",
        onDismiss: onDismiss(id),
      })
    }, []),
  )

  useRealtimeEvent(
    "run.completed",
    useCallback((event) => {
      // The reply is already on screen in the open conversation.
      if (isViewingAgentChat(asString(event.payload.agent_id))) return
      toast.success(`${runAgent(event.payload)} finished a run`, {
        duration: 4000,
      })
    }, []),
  )

  // Routine (pipeline) failures get the same workspace-wide surfacing as
  // agent run.failed above — previously they were only visible inside the
  // /routines and /activity views.
  useRealtimeEvent(
    "pipeline.run.failed",
    useCallback((event) => {
      if (asString(event.payload.status) === "CANCELLED") return
      const slug = asString(event.payload.pipeline_slug) ?? "routine"
      const known = workspaceId ? routineNames.get(`${workspaceId}:${slug}`) : undefined
      const message = asString(event.payload.error_message)
      // A deliberate deny stops the run on purpose: say so, plainly, for the
      // usual 4 s — not a sticky red failure (owner, 19. 10.).
      if (message && DENIED.test(message)) {
        const id = `routine-denied:${slug}`
        const say = (name: string) => toast.info(`Denied · ${name} stopped`, { id })
        say(known ?? routineLabel(slug))
        if (!known) void routineName(workspaceId, slug).then((name) => { if (name) say(name) })
        return
      }
      const id = `routine-failed:${slug}`
      const title = counted(id, `Routine ${known ?? routineLabel(slug)} couldn’t finish`)
      const show = (t: string) => toast.error(t, {
        id,
        description: message ?? "The routine run stopped with an error.",
        onDismiss: onDismiss(id),
      })
      show(title)
      if (!known) {
        void routineName(workspaceId, slug).then((name) => {
          if (name) show(title.replace(`Routine ${routineLabel(slug)} `, `Routine ${name} `))
        })
      }
    }, [workspaceId]),
  )

  useRealtimeEvent(
    "mission.updated",
    useCallback((event) => {
      // A mission start shows in Activity; it does not need to interrupt.
      if (event.payload.status === "COMPLETED") {
        toast.success("Mission completed", {
          description: asString(event.payload.title) ?? "A mission has been completed successfully.",
          duration: 6000,
        })
      } else if (event.payload.status === "FAILED") {
        toast.error("Mission failed", {
          description: asString(event.payload.title) ?? "A mission has failed.",
        })
      }
    }, []),
  )

  useRealtimeEvent(
    "escalation.resolved",
    useCallback(() => {
      toast.success("Escalation resolved", { duration: 4000 })
    }, []),
  )

  useRealtimeEvent(
    "agent.created",
    useCallback((event) => {
      const name = asString(event.payload.name) ?? "Agent"
      toast.info(`New agent: @${name}`, { duration: 4000 })
    }, []),
  )

  useRealtimeEvent(
    "crew.created",
    useCallback((event) => {
      const name = asString(event.payload.name) ?? "Crew"
      toast.info(`New crew: ${name}`, { duration: 4000 })
    }, []),
  )

  return null
}
