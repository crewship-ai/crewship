import { GRIDCRAFT_MAX_FILE_BYTES } from "./gridcraft-draft-file"

export const WORKBOOK_MEDIA = "application/octet-stream"
const metadataLimit = 1024 * 1024

export function workbookHeaders(metadata: object) {
  const bytes = new TextEncoder().encode(JSON.stringify(metadata))
  let binary = ""
  for (let i = 0; i < bytes.length; i += 8192) binary += String.fromCharCode(...bytes.subarray(i, i + 8192))
  return { "Content-Type": WORKBOOK_MEDIA, "X-Craft-Metadata": btoa(binary).replaceAll("+", "-").replaceAll("/", "_").replace(/=+$/, "") }
}

/** Older servers and non-workbook responses still use JSON. The byte view
 * shares the response buffer, including when a proxy uses chunked transfer. */
export async function readCraftResponse(response: Response): Promise<unknown> {
  if (response.headers.get("content-type")?.split(";")[0].trim().toLowerCase() !== WORKBOOK_MEDIA) return response.json()
  const invalid = () => new Error("invalid_native_document")
  const limit = 4 + metadataLimit + GRIDCRAFT_MAX_FILE_BYTES
  if (Number(response.headers.get("content-length")) > limit || !response.body) throw invalid()
  let size = 0
  const bounded = response.body.pipeThrough(new TransformStream<Uint8Array, Uint8Array>({
    transform(chunk, controller) {
      size += chunk.length
      if (size > limit) throw invalid()
      controller.enqueue(chunk)
    },
  }))
  const buffer = await new Response(bounded).arrayBuffer()
  if (buffer.byteLength < 5) throw invalid()
  const length = new DataView(buffer).getUint32(0)
  if (!length || length > metadataLimit || 4 + length >= buffer.byteLength || buffer.byteLength - 4 - length > GRIDCRAFT_MAX_FILE_BYTES) throw invalid()
  const metadata = JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(new Uint8Array(buffer, 4, length)))
  if (!metadata || typeof metadata !== "object" || Array.isArray(metadata) || metadata.bytes != null && metadata.bytes !== "") throw invalid()
  const bytes = new Uint8Array(buffer, 4 + length)
  if (bytes[0] !== 0x50 || bytes[1] !== 0x4b) throw invalid()
  return { ...metadata, bytes }
}

export function decodeBytes(value: unknown, limit: number, canonical = false): Uint8Array<ArrayBuffer> {
  if (value instanceof Uint8Array && value.buffer instanceof ArrayBuffer && value.length && value.length <= limit) return value as Uint8Array<ArrayBuffer>
  if (typeof value !== "string" || !value.length || value.length > Math.ceil(limit / 3) * 4 || (canonical && value.length % 4)) throw Error("invalid_base64")
  const bytes = new Uint8Array(Math.min(limit, Math.ceil(value.length / 4) * 3))
  let offset = 0
  for (let i = 0; i < value.length; i += 65536) {
    const part = value.slice(i, i + 65536)
    const decoded = atob(part)
    if (offset + decoded.length > limit || (canonical && btoa(decoded) !== part) || (i + part.length < value.length && part.includes("="))) throw Error("invalid_base64")
    for (let j = 0; j < decoded.length; j++) bytes[offset++] = decoded.charCodeAt(j)
  }
  if (!offset) throw Error("invalid_base64")
  return bytes.subarray(0, offset)
}

export function documentBytes(raw: Record<string, unknown>, canonical = false) {
  const workbook = raw.applicationId === "gridcraft" && (raw.format === "xlsx" || raw.format === "xlsm")
  if (!workbook && typeof raw.bytes !== "string") throw Error("invalid_native_document")
  return decodeBytes(raw.bytes, workbook ? GRIDCRAFT_MAX_FILE_BYTES : 32 * 1024 * 1024, canonical)
}
