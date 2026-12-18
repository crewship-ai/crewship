"use client"

import { useCallback, useEffect, useRef } from "react"
import { CHAT_ATTACHMENTS_CHANGED, FILES_LIVE_DEBOUNCE_MS } from "@/lib/crew-files/live-events"
import { useRealtimeChannelSafe, useRealtimeEventSafe, type RealtimeEvent } from "@/hooks/use-realtime"

/**
 * Keeps a Files view current without a reload. The pushes that exist drive it:
 * run.started / run.completed / run.failed for the agent (workspace channel),
 * file.event for the agent's tree (crew channel), and a window event the
 * composer fires once an attachment is stored, which no push announces for a
 * file kept outside every container. A chat file saved in its Craft
 * application announces chat.attachments_changed on chat-hints:{chatId}, which
 * reaches exactly the chat's audience; the saver's own editor also fires the
 * window event at once. Window focus is the fallback for what nothing pushes
 * (someone else attaching to a shared chat); nothing polls.
 */
export function useFilesLive({ crewId, agentId, agentSlug, chatId, onChange }: {
  crewId?: string | null
  /** Refresh on this agent's runs and file writes; without it only attachments and focus count. */
  agentId?: string | null
  agentSlug?: string | null
  /** Only this chat's attachments count; without it any chat's do (the crew strip). */
  chatId?: string | null
  onChange: () => void
}): void {
  const changeRef = useRef(onChange)
  useEffect(() => { changeRef.current = onChange }, [onChange])
  const timer = useRef<ReturnType<typeof setTimeout> | null>(null)
  const soon = useCallback(() => {
    if (timer.current) clearTimeout(timer.current)
    timer.current = setTimeout(() => { timer.current = null; changeRef.current() }, FILES_LIVE_DEBOUNCE_MS)
  }, [])
  useEffect(() => () => { if (timer.current) clearTimeout(timer.current) }, [])

  useRealtimeChannelSafe(crewId && agentSlug ? `crew:${crewId}` : null)
  const onFile = useCallback((event: RealtimeEvent) => { if (agentSlug && event.payload?.agent === agentSlug) soon() }, [agentSlug, soon])
  const onRun = useCallback((event: RealtimeEvent) => { if (agentId && event.payload?.agent_id === agentId) soon() }, [agentId, soon])
  useRealtimeEventSafe("file.event", onFile)
  useRealtimeEventSafe("run.started", onRun)
  useRealtimeEventSafe("run.completed", onRun)
  useRealtimeEventSafe("run.failed", onRun)
  useRealtimeEventSafe("realtime.reconnected", soon)
  useRealtimeChannelSafe(chatId ? `chat-hints:${chatId}` : null)
  const onSaved = useCallback((event: RealtimeEvent) => { if (chatId && event.channel === `chat-hints:${chatId}`) soon() }, [chatId, soon])
  useRealtimeEventSafe("chat.attachments_changed", onSaved)

  useEffect(() => {
    const onAttach = (event: Event) => {
      const changed = (event as CustomEvent<{ chatId?: string }>).detail?.chatId
      if (!chatId || changed === chatId) soon()
    }
    window.addEventListener(CHAT_ATTACHMENTS_CHANGED, onAttach)
    window.addEventListener("focus", soon)
    return () => { window.removeEventListener(CHAT_ATTACHMENTS_CHANGED, onAttach); window.removeEventListener("focus", soon) }
  }, [chatId, soon])
}

export { announceChatAttachments } from "@/lib/crew-files/live-events"
