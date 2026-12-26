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
