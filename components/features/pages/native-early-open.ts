import { createNativeDocumentClient, type NativeDocumentAdmission, type NativeDocumentClient, type NativeDocumentSnapshot } from "@/lib/mooring/native-document-client"
import { subscribeAgentVersions } from "@/lib/mooring/native-agent-version"

/** What an editor host continues from: the same client, its admission and the document it already reads. */
export interface EarlyOpened {
  client: NativeDocumentClient
  admission: Promise<NativeDocumentAdmission>
  snapshot: Promise<NativeDocumentSnapshot>
}
export interface EarlyOpen {
  /** Once, and only for the document and chat it was started for; from then on the host closes the client and `signal` ends the requests. */
  take(target: { workspaceId: string; pageId: string; chatId?: string }, signal: AbortSignal): EarlyOpened | undefined
  /** Stops the requests and drops what they brought. Nothing to do once a host took it. */
  discard(): void
}

/**
 * Opens and reads a native document while the page still asks whether its editor may open, so the
 * two answers are not waited for one after the other. The server decides each of them on its own.
 * Nothing here is shown: a host takes it after the editor was confirmed, any other answer discards it.
 */
export function startEarlyOpen({ workspaceId, pageId, chatId }: { workspaceId: string; pageId: string; chatId?: string }): EarlyOpen {
  const abort = new AbortController()
  const client = createNativeDocumentClient({ workspaceId, pageId, ...(chatId ? { chatId } : {}) })
  // A version an agent saved before a host listens would be missed: then the document is read again.
  let moved = false
  const unsubscribe = subscribeAgentVersions(pageId, () => { moved = true })
  let held: Omit<EarlyOpened, "client"> | undefined
  const admission = client.open(abort.signal)
  const snapshot = admission.then(() => client.read(abort.signal))
  held = { admission, snapshot }
  // A failure belongs to the host that takes this; without one nobody waits for it.
  admission.catch(() => {})
  snapshot.catch(() => {})
  const discard = () => {
    if (!held) return
    held = undefined
    unsubscribe()
    abort.abort()
    client.close()
  }
  return {
    take(target, signal) {
      if (!held) return undefined
      if (target.workspaceId !== workspaceId || target.pageId !== pageId || (target.chatId || undefined) !== (chatId || undefined)) { discard(); return undefined }
      const taken = held
      if (signal.aborted) abort.abort()
      else signal.addEventListener("abort", () => abort.abort(), { once: true })
      held = undefined
      unsubscribe()
      return { client, admission: taken.admission, snapshot: moved ? taken.admission.then(() => client.read(abort.signal)) : taken.snapshot }
    },
    discard,
  }
}
