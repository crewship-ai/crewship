import type { UploadOutcome } from "@/lib/crew-files/upload"

/** What the last drop or folder read did, said once in the tab (no toasts). */
export type FilesStatus =
  | { kind: "uploading"; text: string }
  | { kind: "done"; text: string }
  | { kind: "failed"; text: string; failures?: { name: string; message: string }[] }
  | { kind: "hint"; text: string }
  | null

/** The one line a finished drop leaves: every file in, some refused, or none. */
export function dropStatus(names: string[], failed: number, cause?: string, place = "the crew folder"): FilesStatus {
  const total = names.length
  if (!failed) return { kind: "done", text: total === 1 ? `${names[0]} is in ${place}.` : `${total} files are in ${place}.` }
  const why = cause ? ` ${cause}` : ""
  if (failed === total) return { kind: "failed", text: (total === 1 ? `${names[0]} wasn’t uploaded.` : `None of the ${total} files were uploaded.`) + why }
  return { kind: "failed", text: `${failed} of ${total} files weren’t uploaded.` + why }
}

/** Files the server holds because the crew is idle; the agent sees them only when the crew starts. */
export function stagedNote(staged: File[], accepted: number, agent = "the agent"): string {
  if (!staged.length) return ""
  const which = staged.length === 1 && accepted === 1 ? "it" : staged.length === accepted ? "them" : staged.map(f => f.name).join(", ")
  return ` The crew is idle, so ${agent} sees ${which} when the crew next starts.`
}

/**
 * The status after an upload, per file: which landed and which did not, with
 * each refusal's reason when they differ, so a retry resends only the failures.
 */
export function uploadStatus(outcome: UploadOutcome, place: string, agent = "the agent"): FilesStatus {
  const names = [...outcome.succeeded, ...outcome.failed.map(f => f.file)].map(f => f.name)
  const causes = [...new Set(outcome.failed.map(f => f.message))]
  const base = dropStatus(names, outcome.failed.length, causes.length === 1 ? causes[0] : undefined, place)
  const waiting = stagedNote(outcome.staged, outcome.succeeded.length, agent)
  if (base?.kind === "done") return { kind: "done", text: base.text + waiting }
  if (base?.kind !== "failed") return base
  const landed = outcome.succeeded.length ? ` In ${place}: ${outcome.succeeded.map(f => f.name).join(", ")}.` : ""
  return { kind: "failed", text: base.text + landed + waiting, failures: causes.length > 1 ? outcome.failed.map(f => ({ name: f.file.name, message: f.message })) : undefined }
}

