"use client"

import { useCallback, useRef, useState, type MutableRefObject, type ReactNode } from "react"
import { confirmLeaveUnsavedSheet } from "@/components/features/chat/artifact-context/sheet/confirm-unsaved-sheet"
import { useUnsavedNavigationGuard } from "@/hooks/use-unsaved-navigation-guard"
import { nativeLeaveCloses, type NativeCraftHostStatus, type NativeLeaveOutcome } from "./native-craft-editor-host"

export type LeaveRoutine = () => Promise<NativeLeaveOutcome>
type LeaveRef = MutableRefObject<LeaveRoutine | null>

/**
 * Leaving an open Craft document for another place in Crewship: a link, Back or
 * Forward, a search result, another workspace. None of these reloads the page,
 * so the browser's own question never comes. The editor's leave routine runs
 * first (Word and Sheet save and give the edit access back); when work would
 * still be lost, the person is asked and stays unless they choose to leave.
 *
 * `off`: the surface around the editor guards leaving itself (the Sheet panel
 * beside a chat).
 */
export function DocumentLeaveGuard({ leaveRef, off = false, children }: {
  leaveRef?: LeaveRef
  off?: boolean
  children: (guard: { leaveRef: LeaveRef; onStatus: (status: NativeCraftHostStatus) => void }) => ReactNode
}) {
  const own = useRef<LeaveRoutine | null>(null)
  const routine = leaveRef ?? own
  const [unsaved, setUnsaved] = useState(false)
  const onStatus = useCallback((status: NativeCraftHostStatus) => setUnsaved(status.dirty || status.phase === "saving"), [])
  return <>
    {children({ leaveRef: routine, onStatus })}
    {unsaved && !off && <SaveOrAsk leaveRef={routine} />}
  </>
}

function SaveOrAsk({ leaveRef }: { leaveRef: LeaveRef }) {
  const prepare = useCallback(async () => {
    const outcome = await leaveRef.current?.().catch(() => null)
    if (outcome && nativeLeaveCloses(outcome)) return true
    return confirmLeaveUnsavedSheet("document", outcome?.state === "unsaved" && outcome.reason === "save-unconfirmed")
  }, [leaveRef])
  useUnsavedNavigationGuard(true, "", prepare)
  return null
}

/** The same question for an editor that cannot be asked to save. Render it only while work would be lost. */
export function AskBeforeLosingWork() {
  useUnsavedNavigationGuard(true, "Leave without saving? Changes not saved yet are lost if you leave now.")
  return null
}
