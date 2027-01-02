"use client"

import { Lock, MessageSquare, Trash2 } from "lucide-react"

import { AgentAvatar } from "@/components/ui/agent-avatar"
import { CrewIcon } from "@/components/ui/crew-icon"
import { cn } from "@/lib/utils"

import type { Place } from "./places"

/**
 * What stands for a place in the explorer: the agent's own avatar, the
 * crew's own icon, or a plain glyph for This chat, Run records and Trash.
 * The same faces the rest of the app shows, so a place is recognised at a
 * glance.
 */
export function PlaceFace({ place, size = 18, className }: { place: Place; size?: 16 | 18 | 20; className?: string }) {
  const box = size === 16 ? "size-4" : size === 18 ? "size-[18px]" : "size-5"
  const face = place.face
  if (face?.kind === "agent") {
    return <AgentAvatar seed={face.seed} style={face.style} avatarUrl={face.url} className={cn(box, "shrink-0 rounded", className)} />
  }
  if (face?.kind === "crew") {
    return <CrewIcon icon={face.icon || "users"} color={face.color} size="sm" className={cn("!rounded shrink-0", size === 16 ? "!h-4 !w-4" : size === 18 ? "!h-[18px] !w-[18px]" : "!h-5 !w-5", className)} />
  }
  const Icon = place.id === "trash" ? Trash2 : place.id === "chat" ? MessageSquare : Lock
  return <span className={cn(box, "grid shrink-0 place-items-center text-muted-foreground", className)}><Icon className="size-3.5" aria-hidden /></span>
}
