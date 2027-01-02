"use client"

import { Globe } from "lucide-react"
import type { ChatTurn } from "@/hooks/use-chat"
import { isNetworkContinuation } from "@/lib/network-continuation"
import { useChatAgent } from "./chat-agent-context"

/** True for the message Crewship queued after an approved site went live. */
export function isNetworkContinuationTurn(turn: ChatTurn): boolean {
  if (turn.role !== "user") return false
  const text = turn.parts.find((p) => p.type === "text")?.content ?? ""
  return isNetworkContinuation(text, [turn.id, turn.originalMessageId])
}

/** That message, shown as a notice in the thread instead of a bubble the person never typed. */
export function NetworkContinuationNotice({ turnId, agentName }: { turnId: string; agentName?: string }) {
  const agent = useChatAgent()
  return (
    <div
      data-turn-id={turnId}
      data-testid="network-continuation"
      className="flex items-center justify-center gap-1.5 px-4 py-2 text-label text-muted-foreground"
    >
      <Globe className="size-3.5 shrink-0" aria-hidden />
      <span>The approved site is available. {agentName || agent?.name || "The agent"} continues the work that waited for it.</span>
    </div>
  )
}
