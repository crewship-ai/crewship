const mib = 1024 * 1024
const maximum = 32
let current = maximum

/** A browser learns the server's policy on ordinary API responses. The server
 * still checks every upload, including a change while a file was queued. */
export function observeUploadLimit(response: Response) {
  if (typeof window === "undefined") return
  const value = Number(response.headers?.get?.("X-Crewship-Upload-Limit-MiB"))
  if (Number.isInteger(value) && value >= 1 && value <= maximum) current = value
}

export function uploadLimitBytes() {
  return current * mib
}
