/**
 * Page 1 of a PDF as a small PNG (V15 attachment tile), with the pdf.js the
 * document preview already uses (components/features/chat/files/file-preview),
 * loaded only when a thumbnail is drawn. Returns null for anything that is not
 * a PDF or cannot be rendered; the tile then keeps name, type and size.
 */
export async function renderPdfThumbnail(bytes: ArrayBuffer, width: number): Promise<Blob | null> {
  const head = new Uint8Array(bytes.slice(0, 5))
  if (String.fromCharCode(...head) !== "%PDF-") return null
  const lib = await import("pdfjs-dist")
  lib.GlobalWorkerOptions.workerSrc = "/pdfjs/pdf.worker.min.mjs"
  const task = lib.getDocument({ data: new Uint8Array(bytes), cMapUrl: "/pdfjs/cmaps/", cMapPacked: true,
    standardFontDataUrl: "/pdfjs/standard_fonts/", wasmUrl: "/pdfjs/wasm/",
    enableXfa: false, maxImageSize: 4_194_304, canvasMaxAreaInBytes: 16 * 1024 * 1024 })
  // A password-protected PDF gets no thumbnail, never a prompt.
  task.onPassword = () => { void task.destroy() }
  try {
    const pdf = await task.promise
    const page = await pdf.getPage(1)
    const base = page.getViewport({ scale: 1 })
    const ratio = Math.min(window.devicePixelRatio || 1, 2)
    const viewport = page.getViewport({ scale: Math.min(1, width / base.width) })
    const canvas = document.createElement("canvas")
    canvas.width = Math.max(1, Math.floor(viewport.width * ratio))
    canvas.height = Math.max(1, Math.min(Math.floor(viewport.height * ratio), Math.floor(width * 1.5 * ratio)))
    await page.render({ canvas, viewport, transform: [ratio, 0, 0, ratio, 0, 0] }).promise
    return await new Promise<Blob | null>((resolve) => canvas.toBlob((blob) => resolve(blob), "image/png"))
  } catch {
    return null
  } finally {
    void task.destroy()
  }
}
