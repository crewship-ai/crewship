export type NativePresenceKind = "read" | "write"

export interface NativeAgentPresence<Location> {
  actorId: string
  label: string
  activityId: string
  ranges: Location[]
  ttlMs: number
}

interface NativePresenceUpdate<Location> {
  phase: "started" | "updated" | "ended"
  presence: NativeAgentPresence<Location>
  kind?: NativePresenceKind
  truncated?: boolean
}

interface NativePresenceEntry<Location> {
  actor: NativeAgentPresence<Location>
  expires: number
  kind?: NativePresenceKind
  truncated?: boolean
  /** A write the server ended, still shown for the linger: the cells it wrote stay marked a moment after they changed. */
  ended?: boolean
}

const record = (value: unknown): value is Record<string, unknown> => value !== null && typeof value === "object" && !Array.isArray(value)
const id = (value: unknown): value is string => typeof value === "string" && /^[A-Za-z0-9_.:-]{1,128}$/.test(value)
const actorLabel = (value: unknown): value is string => typeof value === "string" && value.length > 0 && value.length <= 128 && !/[\x00-\x1f\x7f]/.test(value)

/** Mooring owns the actor and lifecycle fields. The application validates its own locations. */
export function readNativeAgentPresence<Location>(value: unknown, readLocations: (value: unknown) => Location[] | undefined): NativePresenceUpdate<Location> | undefined {
  if (!record(value) || !id(value.op_id) || !id(value.run_id) || !record(value.agent) ||
    !id(value.agent.id) || !actorLabel(value.agent.name)) return
  const { phase, ttl_ms: ttl, truncated } = value
  if (truncated !== undefined && typeof truncated !== "boolean") return
  if (phase !== "started" && phase !== "updated" && phase !== "ended") return
  const ranges = readLocations(value.ranges)
  if (!ranges || typeof ttl !== "number" || !Number.isInteger(ttl) || ttl < 0 || ttl > 120_000) return
  const kind = value.kind === "read" || value.kind === "write" ? value.kind : undefined
  return {
    phase, ...(kind ? { kind } : {}), ...(truncated === true ? { truncated } : {}),
    presence: { actorId: value.agent.id, label: value.agent.name, activityId: value.op_id, ranges, ttlMs: ttl },
  }
}

/**
 * One bounded projection per editor admission. Malformed snapshots leave the current projection intact.
 * `writeLingerMs`: a write operation ends on the server the moment it commits, before the editor shows the new
 * values, so its cells stay marked that much longer (an ended write with ranges, until then; a snapshot keeps it).
 */
export function createNativeAgentPresence<Location>(
  limit: number,
  readUpdate: (value: unknown) => NativePresenceUpdate<Location> | undefined,
  writeLingerMs = 0,
) {
  const entries = new Map<string, NativePresenceEntry<Location>>()
  return {
    clear: () => entries.clear(),
    update(values: unknown, snapshot: boolean, now: number): boolean {
      if (!Array.isArray(values) || values.length > limit) return false
      const updates = values.map(readUpdate)
      if (updates.some(update => !update)) return false
      if (snapshot) for (const [id, item] of entries) if (!item.ended) entries.delete(id)
      for (const update of updates) {
        if (!update) continue
        const { phase, presence: actor, kind, truncated } = update
        const known = entries.get(actor.activityId)
        if (phase === "ended" || actor.ttlMs === 0) {
          if (writeLingerMs > 0 && known && !known.ended && (known.kind ?? kind) === "write" && known.actor.ranges.length > 0) {
            entries.set(actor.activityId, { ...known, ended: true, expires: now + writeLingerMs })
          } else entries.delete(actor.activityId)
        } else if (entries.size < limit || entries.has(actor.activityId)) {
          entries.set(actor.activityId, { actor, expires: now + actor.ttlMs, kind, truncated })
        }
      }
      return true
    },
    active(now: number): { entries: NativePresenceEntry<Location>[]; nextExpiry: number } {
      const active: NativePresenceEntry<Location>[] = []
      let nextExpiry = Infinity
      for (const [id, item] of entries) {
        if (item.expires <= now) {
          entries.delete(id)
          continue
        }
        active.push(item)
        nextExpiry = Math.min(nextExpiry, item.expires)
      }
      return { entries: active, nextExpiry }
    },
  }
}
