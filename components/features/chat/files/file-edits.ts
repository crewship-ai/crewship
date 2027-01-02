import { askConfirm } from "@/components/ui/confirm-host"

/** Asked when the person leaves the page, its chat or its agent with unsaved text. */
export const LEAVE_FILE_EDITS = "Discard unsaved file changes? What you typed since the last save will be lost."

/**
 * Every step that takes an open file editor away (another file, another
 * folder, closing it) goes through here: it runs at once when nothing is
 * unsaved, otherwise only after the person agreed to lose the text.
 */
export function leaveFileEdits(dirty: boolean, proceed: () => void): void {
  if (!dirty) { proceed(); return }
  void askConfirm({
    title: "Discard unsaved file changes?",
    confirmLabel: "Discard",
    cancelLabel: "Keep editing",
    destructive: true,
  }).then(ok => { if (ok) proceed() })
}

/** The file is no longer what the person started from: theirs or the one that is there now. */
export function askOverwriteChanged(name: string): Promise<boolean> {
  return askConfirm({
    title: `${name} changed while you were editing`,
    description: "An agent or another person saved or removed it. Saving now replaces their version with yours.",
    confirmLabel: "Save mine",
    cancelLabel: "Keep editing",
    destructive: true,
  })
}

export function sameBytes(a: Uint8Array, b: Uint8Array): boolean {
  if (a.length !== b.length) return false
  for (let i = 0; i < a.length; i++) if (a[i] !== b[i]) return false
  return true
}
