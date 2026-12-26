/**
 * The list in a server's answer. Any other shape is a failed read and throws, so
 * a page shows its error instead of telling the reader there is nothing.
 *
 * Without `keys` the endpoint answers with a bare list: an array, or null for no
 * rows. With `keys` it answers with an object that holds the list under one of
 * them: there null counts only under the key, and a body without it is no answer.
 */
export function listAnswer<T>(body: unknown, what: string, ...keys: string[]): T[] {
  let list = body
  if (keys.length > 0) {
    const envelope = body !== null && typeof body === "object" && !Array.isArray(body) ? (body as Record<string, unknown>) : {}
    const key = keys.find((k) => k in envelope)
    list = key ? envelope[key] : undefined
  }
  if (list === null) return []
  if (!Array.isArray(list)) throw new Error(`${what}: unexpected response`)
  return list as T[]
}

/** For a reader that meets both kinds of endpoint: a bare list, or one under `keys`. */
export function bareOrKeyedListAnswer<T>(body: unknown, what: string, ...keys: string[]): T[] {
  return body === null || Array.isArray(body) ? listAnswer<T>(body, what) : listAnswer<T>(body, what, ...keys)
}
