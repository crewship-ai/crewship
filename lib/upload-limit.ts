import { GRIDCRAFT_MAX_FILE_BYTES } from "./mooring/gridcraft-draft-file"

const mib = 1024 * 1024
const defaultMiB = 80
let current = defaultMiB

/** A browser learns the server's policy on ordinary API responses. The server
 * still checks every upload, including a change while a file was queued. */
export function observeUploadLimit(response: Response) {
  if (typeof window === "undefined") return
  const value = Number(response.headers?.get?.("X-Crewship-Upload-Limit-MiB"))
  if (Number.isInteger(value) && value >= 1 && value * mib <= GRIDCRAFT_MAX_FILE_BYTES) current = value
}

export function uploadLimitBytes(name = "") {
  if (/^.+\.xls[mx]$/i.test(name)) return workbookUploadLimitBytes()
  return Math.min(current, defaultMiB) * mib
}

export function workbookUploadLimitBytes() {
  return current * mib
}
