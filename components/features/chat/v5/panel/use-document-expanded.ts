"use client"

import { useCallback, useState } from "react"
import { chatCraftApp } from "@/lib/crew-files/chat-document"
import type { V5AttachmentTarget } from "./attachment-preview"

/** Word and Sheet bring their own toolbars, and a document of the agent is one of them: a part of a phone's screen leaves no room to work. */
function wantsWholePhone(target: V5AttachmentTarget | null): boolean {
  if (!target) return false
  if (target.page) return true
  const app = target.craft ? chatCraftApp(target.craft.filename) : null
  return Boolean(app?.opens) && (app?.id === "wordcraft" || app?.id === "gridcraft")
}

/**
 * Whether the document on top of the panel takes the whole width. Each opening starts anew: Word and Sheet over the
 * whole screen of a phone, everything else beside or over the chat, until the person presses Expand or its opposite.
 */
export function useDocumentExpanded(target: V5AttachmentTarget | null, phone: boolean): [boolean, (expanded: boolean) => void] {
  const [choice, setChoice] = useState<{ target: V5AttachmentTarget | null; expanded: boolean } | null>(null)
  const setExpanded = useCallback((expanded: boolean) => setChoice({ target, expanded }), [target])
  return [choice && choice.target === target ? choice.expanded : phone && wantsWholePhone(target), setExpanded]
}
