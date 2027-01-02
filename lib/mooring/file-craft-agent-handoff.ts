// How the editor of a Craft file application (PDF, CAD, FigCraft) takes a version an agent saved
// (docs/specs/craft-native.md, mode lease_handoff). The app cannot merge another writer's file into
// its own unsaved work, so the editor only ever shows a newer saved version whole, and never while
// the person has changes the app has not saved or a save is on its way.

export type FileCraftAgentStep = "reload" | "defer" | "ignore"

export interface FileCraftEditorState {
  /** The saved version the editor shows. */
  shownVersion?: string
  /** The app reported changes no confirmed save holds yet. */
  dirty: boolean
  /** A save is on its way to the server. */
  saving: boolean
}

const VERSION = /^[1-9][0-9]{0,18}$/

/**
 * reload: open the newer saved version in place of the shown one (nothing unsaved is lost).
 * defer: the person has unsaved work; keep it, and show the version once their work is saved or given up.
 * ignore: not a version, or not newer than the one shown.
 */
export function fileCraftAgentStep(version: string, state: FileCraftEditorState): FileCraftAgentStep {
  if (!VERSION.test(version)) return "ignore"
  if (state.shownVersion && VERSION.test(state.shownVersion) && BigInt(version) <= BigInt(state.shownVersion)) return "ignore"
  return state.dirty || state.saving ? "defer" : "reload"
}
