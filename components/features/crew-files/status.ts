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

/**
 * The status after an upload, per file: which landed and which did not, with
 * each refusal's reason when they differ, so a retry resends only the failures.
 */
export function uploadStatus(outcome: UploadOutcome, place: string, agent = "the agent"): FilesStatus {
  const names = [...outcome.succeeded, ...outcome.failed.map(f => f.file)].map(f => f.name)
  const causes = [...new Set(outcome.failed.map(f => f.message))]
  const base = dropStatus(names, outcome.failed.length, causes.length === 1 ? causes[0] : undefined, place)
  const waiting = outcome.staged.length
    ? ` The crew is idle, so ${agent} sees ${outcome.staged.length === 1 && outcome.succeeded.length === 1 ? "it" : outcome.staged.length === outcome.succeeded.length ? "them" : outcome.staged.map(f => f.name).join(", ")} when the crew next starts.`
    : ""
  if (base?.kind === "done") return { kind: "done", text: base.text + waiting }
  if (base?.kind !== "failed") return base
  const landed = outcome.succeeded.length ? ` In ${place}: ${outcome.succeeded.map(f => f.name).join(", ")}.` : ""
  return { kind: "failed", text: base.text + landed + waiting, failures: causes.length > 1 ? outcome.failed.map(f => ({ name: f.file.name, message: f.message })) : undefined }
}

