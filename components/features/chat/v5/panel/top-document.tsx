"use client"

import type { Ref } from "react"
import { ChatAttachmentOpen, ChatPageDocument } from "@/components/features/crew-files/chat-attachment-open"
import { V5AttachmentPreview, type V5AttachmentTarget } from "./attachment-preview"

/** The viewer of the document on top of the panel, whether it was opened from the thread or from Files. */
export function V5TopDocument({ target, workspaceId, agentId, onClose, onHandedOver, onStayed, onLeaving, opensNext, onCancelNext, opening = 0, requestCloseRef, lookingRef, expanded, onExpandedChange }: {
  target: V5AttachmentTarget
  workspaceId?: string | null
  agentId: string
  onClose: () => void
  onHandedOver?: () => void
  onStayed?: () => void
  onLeaving?: (leaving: boolean) => void
  opensNext?: boolean
  onCancelNext?: () => void
  /** Which opening of the document this is: opened again after it closed, it gets a fresh editor. */
  opening?: number
  requestCloseRef?: Ref<() => void>
  /** True while a workbook for the Sheet panel is still being looked up. */
  lookingRef?: Ref<boolean>
  expanded?: boolean
  onExpandedChange?: (expanded: boolean) => void
}) {
  if (target.craft && workspaceId && agentId) return <ChatAttachmentOpen requestCloseRef={requestCloseRef} lookingRef={lookingRef} onLeaving={onLeaving} opensNext={opensNext} onCancelNext={onCancelNext} key={`${target.craft.id}:${opening}`} att={target.craft} workspaceId={workspaceId} agentId={agentId} onClose={onClose} onHandedOver={onHandedOver} onStayed={onStayed}
    expanded={expanded} onExpandedChange={onExpandedChange} />
  if (target.page && workspaceId && agentId) return <ChatPageDocument requestCloseRef={requestCloseRef} onLeaving={onLeaving} opensNext={opensNext} onCancelNext={onCancelNext} key={`${target.page.id}:${opening}`} pageId={target.page.id} chatId={target.page.chatId} workspaceId={workspaceId} agentId={agentId} onClose={onClose} onStayed={onStayed}
    expanded={expanded} onExpandedChange={onExpandedChange} />
  return <V5AttachmentPreview target={target} onClose={onClose} />
}
