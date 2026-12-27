import { randomUUIDv4 } from "@/lib/random-id"
import { MAX_DRAFT_STORE_BYTES, openDocumentDrafts, purgeDocumentDrafts, captureDocumentDrafts, removeCapturedDocumentDrafts, type DocumentDraft, type DocumentDraftStore } from "./document-queue"
import { createLocalDraftCipher, isSealedLocalDraft, LocalDraftProtectionError, LocalDraftReadRevoked, sealedWorkbookSize } from "./local-draft-seal"

/** The raw IDB layer keeps its locking and strict transactions; only encrypted
 * document payloads cross that boundary in production. */
export async function openProtectedDocumentDrafts(human: string, workspace: string, page: string, options?: { maxDraftBytes?: number; requireExclusive?: boolean; signal?: AbortSignal }): Promise<DocumentDraftStore> {
  const scope = { human, workspace, page }
  const limit = options?.maxDraftBytes ?? 4 * 1024 * 1024
  // Acquire custody before checking/erasing recovery data. No content leaves
  // the store until the separate current-human read admission succeeds.
  const raw = await openDocumentDrafts(human, workspace, page, { ...options, maxDraftBytes: Math.min(MAX_DRAFT_STORE_BYTES, Math.ceil(limit * 4 / 3) + 8192) })
  let rawClosed = false
  const closeRaw = () => { if (!rawClosed) { rawClosed = true; raw.close() } }
  const captured = raw.exclusive ? undefined : await captureDocumentDrafts(human, workspace, page).catch(error => { closeRaw(); throw error })
  async function purgeAndDeny(error: LocalDraftReadRevoked): Promise<never> {
    try { if (captured) await removeCapturedDocumentDrafts(captured); else await purgeDocumentDrafts(human, workspace, page) }
    catch { throw new LocalDraftReadRevoked("Page read was removed; local deletion could not be confirmed.") }
    finally { closeRaw() }
    throw error
  }
  const cipher = await createLocalDraftCipher(scope, { signal: options?.signal }).catch(async error => {
    if (error instanceof LocalDraftReadRevoked) return purgeAndDeny(error)
    closeRaw(); throw error
  })
  if (options?.signal?.aborted) { cipher.close(); closeRaw(); throw new LocalDraftProtectionError("Private draft storage open was abandoned.") }
  const purpose = (draft: DocumentDraft) => JSON.stringify(["document", draft.id, draft.schema, draft.epoch])
  const close = () => { cipher.close(); closeRaw() }
  const protect = async (draft: DocumentDraft) => {
    const { workbook, workbookSize: _size, proven: _proven, ...metadata } = draft
    const attachment = workbook ? { id: randomUUIDv4(), size: workbook.size } : undefined
    const text = JSON.stringify({ ...metadata, attachment })
    if (new TextEncoder().encode(text).length > limit) throw new LocalDraftProtectionError("Private draft exceeds its storage limit.")
    return { id: draft.id, schema: draft.schema, epoch: draft.epoch, attempted: false, update: "", snapshot: await cipher.seal(text, purpose(draft)),
      ...(attachment && workbook ? { workbook: await cipher.sealWorkbook(workbook, attachment.id) } : {}) }
  }
  return {
    async load(options) {
      const rows = await raw.load(options), drafts: DocumentDraft[] = []
      try {
        for (const row of rows) {
          if (isSealedLocalDraft(row.snapshot)) {
            const { attachment, ...draft }: DocumentDraft & { attachment?: { id: string; size: number } } = JSON.parse(await cipher.open(row.snapshot, purpose(row)))
            // What the sealed text says about itself is no proof.
            delete draft.proven
            if (!draft || draft.id !== row.id || draft.schema !== row.schema || draft.epoch !== row.epoch) throw new LocalDraftProtectionError("Draft scope changed.")
            if (attachment || row.workbook) {
              if (!attachment || typeof attachment.id !== "string" || !(row.workbook instanceof Blob) || row.epoch !== "native-v1" || row.workbook.size !== sealedWorkbookSize(attachment.size)) throw new LocalDraftProtectionError("Incomplete workbook draft.")
              if (options?.metadataOnly) draft.workbookSize = attachment.size
              else draft.workbook = await cipher.openWorkbook(row.workbook, attachment.id, JSON.parse(row.snapshot).envelope, attachment.size)
            }
            drafts.push(row.proven === undefined ? draft : { ...draft, proven: row.proven })
          } else {
            // A legacy row is exposed only after current server admission and
            // after its encrypted replacement has durably overwritten it.
            await raw.put(await protect(row)); drafts.push(row)
          }
        }
        return drafts
      } catch (error) {
        if (error instanceof LocalDraftReadRevoked) { cipher.close(); return purgeAndDeny(error) }
        throw error
      }
    },
    async put(draft, options) { return raw.put(await protect(draft), options) },
    prove: async (id, revision, proven) => raw.prove ? raw.prove(id, revision, proven) : false,
    remove: id => raw.remove(id),
    close,
    exclusive: raw.exclusive,
  }
}
