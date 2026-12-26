"use client"

import type { Ref } from "react"
import { ChatAttachmentOpen, ChatPageDocument } from "@/components/features/crew-files/chat-attachment-open"
import { V5AttachmentPreview, type V5AttachmentTarget } from "./attachment-preview"

/** The viewer of the document on top of the panel, whether it was opened from the thread or from Files. */
export function V5TopDocument({ target, workspaceId, agentId, onClose, onHandedOver, onStayed, requestCloseRef, expanded, onExpandedChange }: {
  target: V5AttachmentTarget
  workspaceId?: string | null
  agentId: string
  onClose: () => void
  onHandedOver?: () => void
  onStayed?: () => void
  requestCloseRef?: Ref<(afterClose: () => void) => void>
  expanded?: boolean
  onExpandedChange?: (expanded: boolean) => void
}) {
  if (target.craft && workspaceId && agentId) return <ChatAttachmentOpen requestCloseRef={requestCloseRef} key={target.craft.id} att={target.craft} workspaceId={workspaceId} agentId={agentId} onClose={onClose} onHandedOver={onHandedOver} onStayed={onStayed}
    expanded={expanded} onExpandedChange={onExpandedChange} />
  if (target.page && workspaceId && agentId) return <ChatPageDocument requestCloseRef={requestCloseRef} key={target.page.id} pageId={target.page.id} chatId={target.page.chatId} workspaceId={workspaceId} agentId={agentId} onClose={onClose} onStayed={onStayed}
    expanded={expanded} onExpandedChange={onExpandedChange} />
  return <V5AttachmentPreview target={target} onClose={onClose} />
}
