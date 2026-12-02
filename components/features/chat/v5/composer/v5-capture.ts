/**
 * Browser capabilities behind the composer's "+" menu and microphone (PRD
 * C2, C4, C5). Each is read when the menu renders, never assumed: an entry
 * the browser cannot honour is not shown.
 */

/** PRD C4: the one sentence when the browser or the person refuses a capture. */
export const SCREEN_CAPTURE_REFUSED = "Screen capture not allowed here · paste a screenshot with ⌘V instead"

export function screenCaptureSupported(): boolean {
  if (typeof navigator === "undefined") return false
  return typeof navigator.mediaDevices?.getDisplayMedia === "function"
}

/** A touch device, where "Take a photo" opens the camera. */
export function coarsePointer(): boolean {
  if (typeof window === "undefined" || typeof window.matchMedia !== "function") return false
  try {
    return window.matchMedia("(pointer: coarse)").matches
  } catch {
    return false
  }
}

/**
 * One frame of a screen, window or tab the person picks, as a PNG file.
 * Starts only from a click (getDisplayMedia needs the user gesture) and stops
 * every track before it returns, so the browser's sharing indicator goes away
 * at once. Throws when the person cancels or the browser refuses.
 */
export async function captureScreenshot(now: Date = new Date()): Promise<File> {
  const stream = await navigator.mediaDevices.getDisplayMedia({ video: true, audio: false })
  try {
    const video = document.createElement("video")
    video.muted = true
    video.playsInline = true
    video.srcObject = stream
    await video.play()
    const canvas = document.createElement("canvas")
    canvas.width = video.videoWidth
    canvas.height = video.videoHeight
    const ctx = canvas.getContext("2d")
    if (!ctx || !canvas.width || !canvas.height) throw new Error("no frame")
    ctx.drawImage(video, 0, 0)
    const blob = await new Promise<Blob | null>((resolve) => canvas.toBlob(resolve, "image/png"))
    if (!blob) throw new Error("no frame")
    return new File([blob], screenshotName(now), { type: "image/png" })
  } finally {
    stream.getTracks().forEach((track) => track.stop())
  }
}

/** "Screenshot 2026-12-02 at 14.05.09.png": sortable and unique per second. */
export function screenshotName(at: Date): string {
  const p = (n: number) => String(n).padStart(2, "0")
  return `Screenshot ${at.getFullYear()}-${p(at.getMonth() + 1)}-${p(at.getDate())} at ${p(at.getHours())}.${p(at.getMinutes())}.${p(at.getSeconds())}.png`
}
