import { isPicture } from "./is-picture"

/** The longer side of the largest copy the server keeps. */
const LONGEST = 2560

/**
 * A photo as it is sent: no larger than the server keeps it, and drawn anew,
 * so that less goes over a weak signal and where it was taken stays on the
 * device. What this browser cannot read goes as it is; the server decides.
 */
export async function shrinkPhoto(file: File): Promise<Blob> {
  try {
    const bitmap = await createImageBitmap(file, { imageOrientation: "from-image" })
    try {
      const scale = Math.min(1, LONGEST / Math.max(bitmap.width, bitmap.height))
      const lossless = file.type === "image/png" || file.type === "image/webp"
      if (lossless && scale === 1) return file
      const canvas = document.createElement("canvas")
      canvas.width = Math.max(1, Math.round(bitmap.width * scale)); canvas.height = Math.max(1, Math.round(bitmap.height * scale))
      const context = canvas.getContext("2d")
      if (!context) return file
      context.imageSmoothingQuality = "high"
      context.drawImage(bitmap, 0, 0, canvas.width, canvas.height)
      const drawn = await new Promise<Blob | null>(done => canvas.toBlob(done, lossless ? "image/png" : "image/jpeg", 0.9))
      // iPhones count the memory of a canvas until it is empty.
      canvas.width = canvas.height = 0
      return drawn ?? file
    } finally { bitmap.close() }
  } catch { return file }
}

const bodies = new WeakMap<File, Promise<Blob>>()
/** A file as it is sent. The same file always gives the same bytes, so that one sent again is not saved twice. A GIF would stop moving, so it goes as it is. */
export function bodyOf(file: File): Promise<Blob> {
  let body = bodies.get(file)
  if (!body) bodies.set(file, body = isPicture(file) && !/gif$/i.test(file.type || file.name) ? shrinkPhoto(file) : Promise.resolve(file))
  return body
}
