import { entryPhotos, type DashboardCollection, type DashboardDocument } from "@/lib/pages/artifact-dashboard"
import type { ClientData } from "./api"

/**
 * The data as blocks read it. The server names most rows only by their order,
 * so such a name also gets its collection: two lists of tasks may share the
 * collection that says what is done.
 */
export function clientCollections({ collections }: ClientData): ReadonlyMap<string, DashboardCollection> {
  const out = new Map<string, DashboardCollection>()
  const document = (id: string, value: Record<string, unknown>, author?: DashboardDocument["author"], photos: DashboardDocument["photos"] = []): DashboardDocument =>
    ({ id, version: 0, value, updated_at: "", source_label: "", source_kind: "unknown", author, ...(photos.length > 0 && { photos }) })
  const done = new Map<string, DashboardDocument[]>()
  for (const { collection, documents } of collections) {
    out.set(collection, { collection, code_version: 0, documents: documents.map(({ id, value, done_in, author, photos }) => {
      const name = /^#\d+$/.test(id) ? `#${id.slice(1).padStart(8, "0")} ${collection}` : id
      for (const list of done_in ?? []) done.set(list, [...done.get(list) ?? [], document(name, { done: true })])
      return document(name, value, author, entryPhotos(photos))
    }) })
  }
  for (const [collection, documents] of done) if (!out.has(collection)) out.set(collection, { collection, code_version: 0, documents })
  return out
}

/** Addresses the server gave for the parts of its answers that name a digest: { sha256, url }. */
export function addressesIn(parts: readonly unknown[]): ReadonlyMap<string, string> {
  const out = new Map<string, string>()
  for (const part of parts) {
    const { sha256, url } = (part ?? {}) as { sha256?: unknown; url?: unknown }
    if (typeof sha256 === "string" && typeof url === "string") out.set(sha256, url)
  }
  return out
}
export const photoAddresses = ({ collections }: ClientData) => addressesIn(collections.flatMap(({ documents }) => documents.flatMap(({ photos }) =>
  Array.isArray(photos) ? photos.flatMap((photo: { large?: unknown; small?: unknown } | null) => [photo?.large, photo?.small]) : [])))
