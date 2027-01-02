"use client"

import { createContext, type ReactNode, type RefObject } from "react"
import type { ArtifactKind, ArtifactKindId } from "../../artifact-context/new-artifact/new-artifact-kinds"

/**
 * What ChatComposer hands the v5 tools: its own text, the textarea, and the
 * artifact kinds it may start. The tools render inside ChatComposer (so they
 * sit under its EnsureChatSessionProvider and an upload creates the chat row
 * exactly like the paperclip does) and portal themselves into V5Composer's
 * footer row.
 */
export interface V5ComposerToolsApi {
  agentId: string
  sessionId: string
  input: string
  setInput: (text: string) => void
  textareaRef: RefObject<HTMLTextAreaElement | null>
  /** The connection is not ready for a send. */
  disabled: boolean
  isStreaming: boolean
  /** "New artifact" kinds this chat may start (empty: the entry is hidden). */
  artifactKinds: ArtifactKind[]
  pickArtifactKind: (kind: ArtifactKindId, prompt: string) => void
}

export interface V5ComposerHost {
  /** Replaces ChatComposer's own paperclip and "+ New artifact" button. */
  renderTools: (api: V5ComposerToolsApi) => ReactNode
  placeholder?: string
  /**
   * The agent cannot run here (no model credential, a spent budget): the
   * button stays Send (a send waits) unless a kept message waits, which it
   * then cancels under `cancelLabel` instead of "Stop".
   */
  held?: { cancelLabel: string | null }
}

/** Provided by V5Composer. Absent (every classic chat) means ChatComposer renders as before. */
export const V5ComposerHostContext = createContext<V5ComposerHost | null>(null)
