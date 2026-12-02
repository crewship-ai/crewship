import type { ReactNode } from "react"

/** The right panel's tabs as the panel work names them (PRD P1–P5). */
export type V5RightPanelTab = string

/**
 * What ChatPanel hands the right panel under v5 (the PANEL work owns the
 * component). ChatPanel owns `open` and `activeTab` so the header toggle and
 * an attachment click can drive it.
 */
export interface V5RightPanelSlotProps {
  sessionId: string
  agentId: string
  executionProfile: "trusted" | "restricted" | "pending"
  open: boolean
  onOpenChange: (open: boolean) => void
  activeTab: V5RightPanelTab | null
  onTabChange: (tab: V5RightPanelTab) => void
  /** A file to show (an attachment clicked in the thread), by path. */
  openFile?: string | null
}

export type V5RightPanelRenderer = (props: V5RightPanelSlotProps) => ReactNode

/** The model-retry line's input (B3 `model_retry`), drawn by V5ModelRetry. */
export type { ModelRetryInfo } from "./states/v5-run-states"
