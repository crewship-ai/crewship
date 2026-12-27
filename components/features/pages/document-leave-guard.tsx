"use client"

import { useCallback, useRef, useState, type MutableRefObject, type ReactNode } from "react"
import { confirmLeaveUnsavedSheet } from "@/components/features/chat/artifact-context/sheet/confirm-unsaved-sheet"
import { useUnsavedNavigationGuard } from "@/hooks/use-unsaved-navigation-guard"
import { askEditorToLeave, keepTyping, mayHoldWork, useLeaving } from "./ask-editor-to-leave"
import { nativeLeaveCloses, type NativeCraftHostStatus, type NativeLeave } from "./native-craft-editor-host"

export type LeaveRoutine = NativeLeave
type LeaveRef = MutableRefObject<LeaveRoutine | null>

/**
 * Leaving an open Craft document for another place in Crewship: a link, Back or
 * Forward, a search result, another workspace. None of these reloads the page,
 * so the browser's own question never comes. The editor's leave routine runs
 * first (Word and Sheet save and give the edit access back); when work would
 * still be lost, the person is asked and stays unless they choose to leave.
 * It runs whenever the document can be typed in, not only once the editor has
 * reported a change: with nothing new it saves and asks nothing.
 *
 * `off`: the surface around the editor guards leaving itself (the Sheet panel
 * beside a chat).
 */
export function DocumentLeaveGuard({ leaveRef, off = false, onStayed, children }: {
  leaveRef?: LeaveRef
  off?: boolean
  /** Asked whether to leave, the person chose to stay: the document has to be seen, also where something covered it. */
  onStayed?: () => void
  children: (guard: { leaveRef: LeaveRef; onStatus: (status: NativeCraftHostStatus) => void }) => ReactNode
}) {
  const own = useRef<LeaveRoutine | null>(null)
  const routine = leaveRef ?? own
  const [guarded, setGuarded] = useState(false)
  const stayed = useRef(onStayed)
  stayed.current = onStayed
  const latest = useRef<NativeCraftHostStatus | undefined>(undefined)
  const onStatus = useCallback((status: NativeCraftHostStatus) => {
    latest.current = status
    setGuarded(mayHoldWork(status))
  }, [])
  const [saveOrAsk, leaving] = useLeaving(useCallback(async () => {
    const ask = async (unconfirmed: boolean) => {
      const leaves = await confirmLeaveUnsavedSheet("document", unconfirmed)
      if (!leaves) { stayed.current?.(); keepTyping(routine.current?.focusEditor) }
      return leaves
    }
    const outcome = await askEditorToLeave((kept, staying) => routine.current?.(kept, staying), () => latest.current, answer => !answer || !nativeLeaveCloses(answer))
    if (outcome === "kept") return { leaves: true, ask: async () => true }
    if (outcome === "late") return { leaves: false, ask: () => ask(true) }
    return { leaves: Boolean(outcome && nativeLeaveCloses(outcome)),
      ask: () => ask(outcome?.state === "unsaved" && outcome.reason === "save-unconfirmed") }
  }, [routine]))
  useUnsavedNavigationGuard((guarded || leaving) && !off, "", saveOrAsk)
  return <>{children({ leaveRef: routine, onStatus })}</>
}

/** The same question for an editor that cannot be asked to save. Render it only while work would be lost. */
export function AskBeforeLosingWork() {
  useUnsavedNavigationGuard(true, "Leave without saving? Changes not saved yet are lost if you leave now.")
  return null
}
