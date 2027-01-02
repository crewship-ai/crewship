import { afterEach, expect, it, vi } from "vitest"
import { isPicture } from "../is-picture"
import { bodyOf, shrinkPhoto } from "../shrink-photo"

const close = vi.fn(), draw = vi.fn()
const small = new Blob(["small"])
const jpeg = new File(["photo"], "a.jpg", { type: "image/jpeg" })
function browser(width: number, height: number, drawn: Blob | null = small) {
  const canvas = { width: 0, height: 0, getContext: () => ({ drawImage: draw }), toBlob: vi.fn((done: (blob: Blob | null) => void) => done(drawn)) }
  vi.stubGlobal("createImageBitmap", vi.fn(async () => ({ width, height, close })))
  vi.spyOn(document, "createElement").mockReturnValue(canvas as unknown as HTMLElement)
  return canvas
}
afterEach(() => { vi.unstubAllGlobals(); vi.restoreAllMocks(); close.mockReset(); draw.mockReset() })

it("draws a photo no larger than the server keeps it", async () => {
  const canvas = browser(4032, 3024)
  expect(await shrinkPhoto(jpeg)).toBe(small)
  expect(draw.mock.calls[0].slice(1)).toEqual([0, 0, 2560, 1920])
  expect(canvas.toBlob.mock.calls[0].slice(1)).toEqual(["image/jpeg", 0.9])
  expect(close).toHaveBeenCalledTimes(1)
})

it("draws even a small JPEG, which may say where it was taken, but keeps a small PNG", async () => {
  browser(800, 600)
  expect(await shrinkPhoto(jpeg)).toBe(small)
  expect(draw.mock.calls[0].slice(1)).toEqual([0, 0, 800, 600])
  const png = new File(["plan"], "a.png", { type: "image/png" })
  expect(await shrinkPhoto(png)).toBe(png)
})

it("sends the photo as it is when the browser cannot read or draw it", async () => {
  browser(4032, 3024, null)
  expect(await shrinkPhoto(jpeg)).toBe(jpeg)
  vi.stubGlobal("createImageBitmap", vi.fn(async () => { throw new Error("HEIC") }))
  expect(await shrinkPhoto(jpeg)).toBe(jpeg)
  vi.stubGlobal("createImageBitmap", undefined)
  expect(await shrinkPhoto(jpeg)).toBe(jpeg)
  // A canvas over the limit of the device throws only when it is read.
  browser(4032, 3024).toBlob.mockImplementation(() => { throw new Error("too large") })
  expect(await shrinkPhoto(jpeg)).toBe(jpeg)
})

it("gives the same bytes of a file each time and leaves a GIF and a document alone", async () => {
  browser(4032, 3024)
  const photo = new File(["photo"], "b.jpg", { type: "image/jpeg" }), gif = new File(["GIF89a"], "a.gif", { type: "image/gif" }), pdf = new File(["%PDF-"], "a.pdf", { type: "application/pdf" })
  expect(await bodyOf(photo)).toBe(small)
  expect(await bodyOf(photo)).toBe(small)
  expect(draw).toHaveBeenCalledTimes(1)
  expect(await bodyOf(gif)).toBe(gif)
  expect(await bodyOf(pdf)).toBe(pdf)
})

it("knows a picture by its type or its name", () => {
  expect([["a", "image/webp"], ["IMG.HEIC", ""], ["a.svg", "image/svg+xml"], ["plan.dxf", ""]].map(([name, type]) => isPicture({ name, type }))).toEqual([true, true, false, false])
})
