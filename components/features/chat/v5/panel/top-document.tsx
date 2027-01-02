"use client"

import type { Ref } from "react"
import { DocumentArrived } from "@/components/features/pages/document-handover"
import { ChatAttachmentOpen, ChatPageDocument } from "@/components/features/crew-files/chat-attachment-open"
import { V5AttachmentPreview, type V5AttachmentTarget } from "./attachment-preview"

/** The viewer of the document on top of the panel, whether it was opened from the thread or from Files. */
export function V5TopDocument({ target, workspaceId, agentId, onClose, onHandedOver, onStayed, onReveal, onLeaving, opensNext, onCancelNext, toSheet, opening = 0, requestCloseRef, waitingRef, unseen, expanded, onExpandedChange }: {
  target: V5AttachmentTarget
  workspaceId?: string | null
  agentId: string
  onClose: () => void
  onHandedOver?: () => void
  onStayed?: () => void
  /** Brings the panel with this document in sight. */
  onReveal?: () => void
  onLeaving?: (leaving: boolean) => AbortSignal | undefined
  opensNext?: boolean
  onCancelNext?: (late?: boolean) => void
  toSheet?: () => boolean
  /** Which opening of the document this is: opened again after it closed, it gets a fresh editor. */
  opening?: number
  requestCloseRef?: Ref<() => void>
  /** True while a workbook only waits here, with nothing of it open. */
  waitingRef?: Ref<boolean>
  /** The panel is closed, or shows another tab. */
  unseen?: boolean
  expanded?: boolean
  onExpandedChange?: (expanded: boolean) => void
}) {
  if (target.craft && workspaceId && agentId) return <ChatAttachmentOpen requestCloseRef={requestCloseRef} waitingRef={waitingRef} unseen={unseen} onReveal={onReveal} onLeaving={onLeaving} opensNext={opensNext} onCancelNext={onCancelNext} toSheet={toSheet} key={`${target.craft.id}:${opening}`} att={target.craft} workspaceId={workspaceId} agentId={agentId} onClose={onClose} onHandedOver={onHandedOver} onStayed={onStayed}
    expanded={expanded} onExpandedChange={onExpandedChange} />
  if (target.page && workspaceId && agentId) return <ChatPageDocument requestCloseRef={requestCloseRef} unseen={unseen} onReveal={onReveal} onLeaving={onLeaving} opensNext={opensNext} onCancelNext={onCancelNext} toSheet={toSheet} key={`${target.page.id}:${opening}`} pageId={target.page.id} chatId={target.page.chatId} workspaceId={workspaceId} agentId={agentId} onClose={onClose} onStayed={onStayed}
    expanded={expanded} onExpandedChange={onExpandedChange} />
  return <><DocumentArrived /><V5AttachmentPreview target={target} onClose={onClose} /></>
}
