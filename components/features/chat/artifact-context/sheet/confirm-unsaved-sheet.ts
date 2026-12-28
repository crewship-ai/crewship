import { askConfirm, confirmHostMounted } from "@/components/ui/confirm-host"
import { shortFileName } from "@/lib/short-file-name"
import { keptVersionText, type VersionHistoryState } from "@/lib/mooring/version-history-text"

export interface SheetNames {
  /** The Sheet that is left. */
  leaves?: string
  /** The Sheet that opens in its place; null when it has no name yet, undefined when none does. */
  opens?: string | null
  /** What lies over it without replacing it. */
  over?: string
  /** Why it is asked, where that is not plain: another document the person keeps can be seen only once this one is closed. */
  returning?: string
}

function named({ leaves, opens, over }: SheetNames, unconfirmed: boolean) {
  const left = shortFileName(leaves), next = shortFileName(opens)
  // Compared as they are shown: two long names may differ only where they are cut.
  const same = Boolean(left) && (left === next || left === shortFileName(over))
  const which = left && !same ? "" : ` This warning is about ${unconfirmed ? "" : "unsaved "}changes in the previous Sheet.`
  const instead = opens === undefined ? "" : next && !same ? ` “${next}” opens instead.` : " The Sheet you’re opening will replace it."
  return { title: left && !same ? `Leave “${left}”?` : "Leave the previous Sheet?", about: which + instead }
}

/**
 * Where a question takes a `signal`, it is withdrawn, as a no, when that aborts: its editor is gone.
 *
 * `unconfirmed`: a save was sent or may have been, and nobody knows yet how it ended: it is not called unsaved.
 *
 * `names`: for a Sheet that something else may cover just then, so the question says which one it means. When its name
 * is not known, or what covers or replaces it is called the same, it is "the previous Sheet".
 *
 * Asks, in the app's own dialog, whether to leave a Sheet (or another Craft
 * document, named by `what`) that has changes not saved yet. Without the shell's confirmation host (a standalone root, a test)
 * the Sheet stays open: nothing is lost, and no native dialog is used.
 * Resolves true only on a clear yes.
 */
export function confirmLeaveUnsavedSheet(what = "Sheet", unconfirmed = false, signal?: AbortSignal, names?: SheetNames): Promise<boolean> {
  if (confirmHostMounted()) {
    const { title, about } = names && !(names.returning && !shortFileName(names.leaves)) ? named(names, unconfirmed) : { title: `Leave this ${what}?`, about: "" }
    return askConfirm({
      title,
      description: `${unconfirmed ? "We couldn't confirm the save. It may still finish." : "It has changes that are not saved yet."}${about}${names?.returning ? ` ${names.returning}` : ""}`,
      consequences: [{ tone: "lost", text: unconfirmed ? "If you leave now, you may lose changes." : "Changes not saved yet are lost if you leave now." }],
      signal,
      confirmLabel: unconfirmed ? "Leave anyway" : "Leave without saving",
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
export function confirmStopEditingUnsaved(signal?: AbortSignal): Promise<boolean> {
  if (confirmHostMounted()) {
    return askConfirm({
      title: "Stop editing without saving?",
      description: "Some changes are not saved in the app yet.",
      consequences: [{ tone: "lost", text: "Changes not saved yet are lost if you stop editing now." }],
      signal,
      confirmLabel: "Stop editing without saving",
      cancelLabel: "Keep editing",
      destructive: true,
    })
  }
  return Promise.resolve(false)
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
 * in their own version, which can be opened only when `history` is on. `own`: the server named this person as the
 * author of `currentVersion`. Without the shell's confirmation host nothing is restored.
 */
export function confirmRestoreOverNewer(draftVersion: string, currentVersion: string, history: VersionHistoryState = "unknown", own = false): Promise<boolean> {
  if (confirmHostMounted()) {
    return askConfirm({
      title: "Restore your changes over a newer version?",
      description: `Your changes were made on version ${draftVersion}. ${own ? "You" : "Someone"} saved version ${currentVersion} since.`,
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
export function confirmFirstFileSave(what: string, { description, lost }: { description: string; lost: string }, signal?: AbortSignal): Promise<boolean> {
  if (confirmHostMounted()) {
    return askConfirm({
      title: `Save changes to this ${what.toLowerCase()}?`,
      description,
      consequences: [
        { tone: "warn", text: lost },
        { tone: "kept", text: "The uploaded file stays unchanged as version 1. Your changes become version 2." },
      ],
      signal,
      confirmLabel: "Save as version 2",
      cancelLabel: "Not now",
    })
  }
  return Promise.resolve(false)
}
