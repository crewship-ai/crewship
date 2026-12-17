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

/**
 * Asks, in the app's own dialog, whether to put changes kept in this browser back into the editor
 * although someone saved the document since they were made (they were made on `draftVersion`, the
 * document is now at `currentVersion`). Yes saves them as a new version on top; the other changes stay
 * in the version history. Without the shell's confirmation host nothing is restored.
 */
export function confirmRestoreOverNewer(draftVersion: string, currentVersion: string): Promise<boolean> {
  if (confirmHostMounted()) {
    return askConfirm({
      title: "Restore your changes over a newer version?",
      description: `Your changes were made on version ${draftVersion}. Someone saved version ${currentVersion} since.`,
      consequences: [
        { tone: "kept", text: "Your changes are saved as a new version on top." },
        { tone: "warn", text: `What changed in version ${currentVersion} is not in that new version; it stays in the version history.` },
      ],
      confirmLabel: "Restore my changes",
      cancelLabel: "Keep the current version",
    })
  }
  return Promise.resolve(false)
}
