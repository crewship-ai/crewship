// Call only for errors or non-OK responses. A 2xx error means the headers
// arrived but the body could not confirm what the server committed.
export function uncertainWrite(error: unknown): boolean {
  const status = error && typeof error === "object" && "status" in error ? error.status : undefined
  return typeof status !== "number" || status === 0 || (status >= 200 && status < 300) || status === 408 || status >= 500
}

export async function writeResponse(request: Promise<Response>): Promise<Response | null> {
  const response = await request.catch(() => null)
  return response && (response.ok || !uncertainWrite(response)) ? response : null
}

export class UnconfirmedWrite extends Error {}

/** The body of a 2xx answer, or null when it broke off: the write is done, only its answer is lost. */
export async function readAnswer<T>(response: Response): Promise<T | null> {
  return (await response.json().catch(() => null)) as T | null
}

/** A change went through and its answer broke off: saving the same thing again is safe. */
export function savedUnseen(): UnconfirmedWrite {
  return new UnconfirmedWrite("We couldn’t confirm the save: the server’s answer broke off. Save again to be sure.")
}

/** Something was created and its id is not known. It is not looked up: whatever has
 *  its name by now may be somebody else's. The form keeps its text and creates no more. */
export function createdUnseen(what: string, list: string): UnconfirmedWrite {
  return new UnconfirmedWrite(`We don’t know how creating the ${what} ended: the server’s answer broke off. Check ${list} before creating it again.`)
}
