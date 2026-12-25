import { askConfirm, confirmHostMounted } from "@/components/ui/confirm-host"
import { keptVersionText, type VersionHistoryState } from "@/lib/mooring/version-history-text"

/**
 * `unconfirmed`: the server has not confirmed the last changes, and the editor may hold them as a draft in this browser.
 *
 * Asks, in the app's own dialog, whether to leave a Sheet (or another Craft
 * document, named by `what`) that has changes not saved yet. Without the shell's confirmation host (a standalone root, a test)
 * the Sheet stays open: nothing is lost, and no native dialog is used.
 * Resolves true only on a clear yes.
 */
export function confirmLeaveUnsavedSheet(what = "Sheet", unconfirmed = false): Promise<boolean> {
  if (confirmHostMounted()) {
    return askConfirm({
      title: `Leave this ${what}?`,
      description: "It has changes that are not saved yet.",
      consequences: [{ tone: "lost", text: unconfirmed ? "The server has not confirmed your last changes. If you leave now, they are at most a draft in this browser." : "Changes not saved yet are lost if you leave now." }],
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
 * Asks, in the app's own dialog, whether to reload a page whose Craft file has changes no saved
 * version holds; `copy`: the editor offers them as a download. Null without the shell's
 * confirmation host: the browser's own question is then the only one.
 */
export function confirmReloadUnsaved(copy: boolean): Promise<boolean> | null {
  if (!confirmHostMounted()) return null
  return askConfirm({
    title: "Reload and lose your changes?",
    description: "Your changes that are not saved yet are only in this window.",
    consequences: [{ tone: "lost", text: `They are lost if you reload now.${copy ? " To keep them, go back and choose Download my version first." : ""}` }],
    confirmLabel: "Reload without saving",
    cancelLabel: "Keep my changes",
    destructive: true,
  })
}

/**
 * Asks, in the app's own dialog, whether taking over editing of a Craft file (PDF, CAD, FigCraft)
 * may open the newer saved `version` in place of changes the app holds but no save does (typed while
 * the edit access went to an agent). Without the shell's confirmation host nothing is replaced.
 * Resolves true only on a clear yes.
 */
export function confirmTakeOverUnsaved(version: string): Promise<boolean> {
  if (confirmHostMounted()) {
    return askConfirm({
      title: "Open the newer version?",
      description: `Version ${version} was saved while you had changes that are not saved yet.`,
      consequences: [{ tone: "lost", text: "Your changes that are not saved yet are lost if you open the newer version now." }],
      confirmLabel: "Open the newer version",
      cancelLabel: "Keep my changes",
      destructive: true,
    })
  }
  return Promise.resolve(false)
}

/**
 * Asks, in the app's own dialog, whether to share a Sheet with formulas Crewship cannot
 * calculate; `message` names them. Without the shell's confirmation host nothing is shared.
 */
export function confirmShareUncalculated(message: string): Promise<boolean> {
  if (confirmHostMounted()) {
    return askConfirm({ title: "Share this Sheet anyway?", description: message, confirmLabel: "Share anyway", cancelLabel: "Cancel" })
  }
  return Promise.resolve(false)
}

/**
 * Asks, in the app's own dialog, whether to put changes kept in this browser back into the editor
 * although someone saved the document since they were made (they were made on `draftVersion`, the
 * document is now at `currentVersion`). Yes saves them as a new version on top; the other changes stay
 * in their own version, which can be opened only when `history` is on. Without the shell's confirmation host nothing is restored.
 */
export function confirmRestoreOverNewer(draftVersion: string, currentVersion: string, history: VersionHistoryState = "unknown"): Promise<boolean> {
  if (confirmHostMounted()) {
    return askConfirm({
      title: "Restore your changes over a newer version?",
      description: `Your changes were made on version ${draftVersion}. Someone saved version ${currentVersion} since.`,
      consequences: [
        { tone: "kept", text: "Your changes are saved as a new version on top." },
        { tone: "warn", text: `What changed in version ${currentVersion} is not in that new version. ${keptVersionText(currentVersion, history)}` },
      ],
      confirmLabel: "Restore my changes",
      cancelLabel: "Keep the current version",
    })
  }
  return Promise.resolve(false)
}

/**
 * Asks, in the app's own dialog, before the first save over a file somebody uploaded in an application that
 * rewrites it (`what` names the document, `description` and `lost` say what may not survive). Without the shell's
 * confirmation host nothing is saved. Resolves true only on a clear yes.
 */
export function confirmFirstFileSave(what: string, { description, lost }: { description: string; lost: string }): Promise<boolean> {
  if (confirmHostMounted()) {
    return askConfirm({
      title: `Save changes to this ${what.toLowerCase()}?`,
      description,
      consequences: [
        { tone: "warn", text: lost },
        { tone: "kept", text: "The uploaded file stays unchanged as version 1. Your changes become version 2." },
      ],
      confirmLabel: "Save as version 2",
      cancelLabel: "Not now",
    })
  }
  return Promise.resolve(false)
}
