import { askConfirm, confirmHostMounted } from "@/components/ui/confirm-host"

/**
 * Asks, in the app's own dialog, whether to leave a Sheet (or another Craft
 * document, named by `what`) that has changes not saved yet. Without the shell's confirmation host (a standalone root, a test)
 * the Sheet stays open: nothing is lost, and no native dialog is used.
 * Resolves true only on a clear yes.
 */
export function confirmLeaveUnsavedSheet(what = "Sheet"): Promise<boolean> {
  if (confirmHostMounted()) {
    return askConfirm({
      title: `Leave this ${what}?`,
      description: "It has changes that are not saved yet.",
      consequences: [{ tone: "lost", text: "Changes not saved yet are lost if you leave now." }],
      confirmLabel: "Leave without saving",
      cancelLabel: "Keep editing",
      destructive: true,
    })
  }
  return Promise.resolve(false)
}

/**
 * Asks, in the app's own dialog, whether to stop editing a Craft file (PDF,
 * CAD, FigCraft) whose changes are not saved in the app: stopping gives the
 * edit access back and the editor shows the saved version again. Without the
 * shell's confirmation host editing goes on. Resolves true only on a clear yes.
 */
export function confirmStopEditingUnsaved(): Promise<boolean> {
  if (confirmHostMounted()) {
    return askConfirm({
      title: "Stop editing without saving?",
      description: "Some changes are not saved in the app yet.",
      consequences: [{ tone: "lost", text: "Changes not saved yet are lost if you stop editing now." }],
      confirmLabel: "Stop editing without saving",
      cancelLabel: "Keep editing",
      destructive: true,
    })
  }
  return Promise.resolve(false)
}
