// GridCraft's side of the Craft agent tools hand-off (craft-native/KONTRAKT.md §8,
// Go: internal/api/craft_native_gridcraft_structural.go). A cell change of the
// agent is replayed over the person's work (mode replay, the existing realtime
// catch-up). A structural change (a chart, a column width, a row height) comes as
// adopt_bytes: the editor takes the saved version's bytes as its saved base and
// keeps the person's unsaved cells on top (gridcraft:adopt-version,
// realtime::adopt_version). Whatever the editor cannot take safely ends as
// reload_required: the person's work stays where it is, nothing is dropped.

import type { CraftAgentAdoptOutcome, CraftAgentEditorTarget, CraftAgentVersionEvent } from "./craft-agent-tools"

export interface GridCraftAgentHost {
  pageId: string
  /** The version the open editor's saved base is (its last acknowledged save or open). */
  savedVersion(): string | undefined
  /** A save of the person is in flight: its outcome decides the next base. */
  saving(): boolean
  /** Reads the saved version's bytes through the editor's own authorised client; checks contentHash when given. */
  readVersion(version: string, contentHash: string | undefined, signal: AbortSignal): Promise<Uint8Array>
  /** gridcraft-port adoptVersion: rejects with the editor's code when it kept what it had. */
  adoptVersion(version: string, bytes: Uint8Array, signal: AbortSignal): Promise<{ revision: string; savedRevision: string; dirty: boolean }>
  /** The host's own catch-up for replayed cell versions (the realtime coordinator). */
  catchUp(version: string, signal: AbortSignal): Promise<CraftAgentAdoptOutcome>
  /** The editor now has version (with that content hash, when the event named one) as its saved base. */
  adopted(version: string, savedRevision: string, contentHash: string | undefined): void
}

/** Said in the open editor after it took an agent's structural version under the person's work. */
export const GRID_AGENT_ADOPTED = "The agent changed the layout. Its version is shown here; your unsaved cells are kept."

const newer = (version: string, shown?: string) => shown === undefined || BigInt(version) > BigInt(shown)

/** The CraftAgentEditorTarget of one open GridCraft workbook. */
export function createGridCraftAgentTarget(host: GridCraftAgentHost): CraftAgentEditorTarget {
  let chain: Promise<unknown> = Promise.resolve()
  const serial = <T>(work: () => Promise<T>): Promise<T> => {
    const next = chain.then(work, work)
    chain = next.catch(() => undefined)
    return next
  }

  const take = async (event: CraftAgentVersionEvent, signal: AbortSignal): Promise<CraftAgentAdoptOutcome> => {
    const saved = host.savedVersion()
    if (!newer(event.version, saved)) return "ignored"
    if (signal.aborted) return "reload_required"
    switch (event.mode) {
      case "replay":
        return host.catchUp(event.version, signal).catch(() => "reload_required" as const)
      case "adopt_bytes": {
        // Only the very next version of the editor's base can be adopted: the
        // structure was made from exactly that base. Anything else is a reload.
        if (saved === undefined || event.baseVersion !== saved || host.saving()) return "reload_required"
        try {
          const bytes = await host.readVersion(event.version, event.contentHash, signal)
          if (signal.aborted || host.savedVersion() !== saved) return "reload_required"
          const done = await host.adoptVersion(event.version, bytes, signal)
          host.adopted(event.version, done.savedRevision, event.contentHash)
          return "adopted"
        } catch {
          return "reload_required"
        }
      }
      default:
        return "reload_required"
    }
  }

  return {
    app: "gridcraft",
    pageId: host.pageId,
    modes: ["adopt_bytes", "replay", "reload"],
    take(event, signal) {
      if (event.app !== "gridcraft" || event.pageId !== host.pageId) return Promise.resolve("ignored")
      return serial(() => take(event, signal))
    },
  }
}
