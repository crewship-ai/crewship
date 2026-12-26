"use client"

import { useCallback, useId, useSyncExternalStore } from "react"
import { askConfirm, confirmHostMounted } from "@/components/ui/confirm-host"
import { useLeaveQuestion } from "@/hooks/use-leave-question"
import { useNavigationGuard, type NavigationGuard } from "@/hooks/use-navigation-guard"
import { useLeaveGuard } from "@/lib/editor-lifecycle/use-leave-guard"
import type { PhotoQueue } from "@/lib/pages/app-kit/photo-queue"

/** Asks before the App is left while photos chosen in it are not on the server. */
export function UnsentPhotos({ queue }: { queue: PhotoQueue }) {
  return useSyncExternalStore(queue.subscribe, () => queue.unsent() > 0) ? <AskBeforeLeaving queue={queue} /> : null
}

function AskBeforeLeaving({ queue }: { queue: PhotoQueue }) {
  useLeaveGuard(true)
  const app = useId()
  const question = useLeaveQuestion(queue)
  const guard = useCallback<NavigationGuard>(leave => {
    const count = queue.unsent()
    // Without the shell nobody could answer, and the App could not be left.
    if (!count || !confirmHostMounted()) return true
    const signal = question.current
    if (!signal) return false
    void askConfirm({
      signal,
      title: "Leave this App?",
      description: count === 1 ? "1 photo is not uploaded yet." : `${count} photos are not uploaded yet.`,
      consequences: [{ tone: "lost", text: "Photos that are not uploaded yet are lost if you leave now." }, { tone: "kept", text: "Photos that are already uploaded stay in the App." }],
      confirmLabel: "Leave without them", cancelLabel: "Stay", destructive: true, replaceKey: `leave-photos:${app}`,
    }).then(yes => { if (yes && !signal.aborted) { queue.stop(); leave() } })
    return false
  }, [queue, app, question])
  useNavigationGuard(guard, true)
  return null
}
