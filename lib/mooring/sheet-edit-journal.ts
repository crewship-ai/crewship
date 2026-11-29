import { purgeDocumentDrafts } from "../document-queue"
import { LocalDraftReadRevoked } from "../local-draft-seal"
import { type NativeDraft, type NativeDraftJournal, type NativeRecovery, validNativeDraft } from "./native-draft"
import { JournalOpenAbandoned, openJournalWithRetry } from "./native-journal-open"

export type SheetJournalStage = "journal" | "recovery"
type Scope = { human: string; workspace: string; page: string }
export type SheetEditJournal = { journal: NativeDraftJournal; recoveries: NativeRecovery[]; unavailable?: SheetJournalStage }

const OPEN_MS = 2400
const RECOVERY_MS = 1800

// Local recovery never grants edit access. The host has to confirm the live
// server generation and open its snapshot before it uses either journal.
export async function openSheetEditJournal(scope: Scope, options: {
  signal: AbortSignal
  alive: () => boolean
  open: (signal: AbortSignal) => Promise<NativeDraftJournal>
  recover: (journal: NativeDraftJournal, signal: AbortSignal) => Promise<NativeRecovery[]>
  onFailure: (stage: SheetJournalStage, cause: unknown) => void
}): Promise<SheetEditJournal> {
  let journal: NativeDraftJournal | undefined
  let stage: SheetJournalStage = "journal"
  try {
    journal = await openJournalWithRetry(options.open, { ...options, attempts: 1, attemptMs: OPEN_MS })
    stage = "recovery"
    const signal = AbortSignal.any([options.signal, AbortSignal.timeout(RECOVERY_MS)])
    const recoveries = await new Promise<NativeRecovery[]>((resolve, reject) => {
      const cancel = () => reject(signal.reason)
      if (signal.aborted) { cancel(); return }
      signal.addEventListener("abort", cancel, { once: true })
      void options.recover(journal!, signal).then(resolve, reject).finally(() => signal.removeEventListener("abort", cancel))
    })
    if (!options.alive() || options.signal.aborted) throw new JournalOpenAbandoned()
    return { journal, recoveries }
  } catch (cause) {
    void journal?.close().catch(() => {})
    if (cause instanceof LocalDraftReadRevoked || cause instanceof JournalOpenAbandoned || !options.alive() || options.signal.aborted) throw cause
    options.onFailure(stage, cause)
    return { journal: keepInTab(scope), recoveries: [], unavailable: stage }
  }
}

// Holds only this mount's new snapshot. Opening it never reads, overwrites or
// removes a row that belongs to the failed journal or to another tab.
function keepInTab(scope: Scope): NativeDraftJournal {
  let active = true
  const retire = () => { active = false }
  const check = (draft: NativeDraft) => {
    if (!active || draft.applicationId !== "gridcraft" || !draft.format || !validNativeDraft(draft)) throw Error("sheet_tab_copy_unavailable")
  }
  return {
    async persist(draft) { check(draft) }, // the host owns the bytes in its open runtime
    async confirm(draft) { check(draft) },
    async recovery() { return [] },
    async archiveConflict(draft, overlap) {
      check(draft)
      return { draft, overlap, actions: ["compare", "copy"], tabOnly: true }
    },
    async discardRecovered() {},
    onRetire: () => () => {},
    async close() { retire() },
    async revokeRead() {
      if (!active) throw Error("sheet_tab_copy_closed")
      retire()
      await purgeDocumentDrafts(scope.human, scope.workspace, scope.page)
    },
    async eraseOwnRow() {},
  }
}
