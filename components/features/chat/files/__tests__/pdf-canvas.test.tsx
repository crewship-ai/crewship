import { act, fireEvent, screen, render, waitFor } from "@testing-library/react"
import { expect, it, vi } from "vitest"
import { FILE_WORDS } from "@/lib/pages/file-words"
import { PdfCanvas } from "../pdf-canvas"

const draws = vi.hoisted(() => [] as { canvas: HTMLCanvasElement; finish: () => void }[])
vi.mock("pdfjs-dist", () => ({
  GlobalWorkerOptions: {},
  getDocument: () => ({
    destroy: vi.fn(),
    promise: Promise.resolve({
      numPages: 2,
      getPage: async () => ({
        getViewport: () => ({ width: 100, height: 100 }),
        render: ({ canvas }: { canvas: HTMLCanvasElement }) => ({
          cancel: vi.fn(), promise: new Promise<void>(finish => draws.push({ canvas, finish })),
        }),
      }),
    }),
  }),
}))

it("swaps only finished canvases and ignores superseded renders", async () => {
  const painted = vi.fn()
  const view = (n: number) => <PdfCanvas bytes={new Uint8Array([n])} words={FILE_WORDS} onRendered={() => painted(n)} />
  const { container, rerender } = render(view(1))
  await waitFor(() => expect(draws).toHaveLength(1))
  expect(draws[0].canvas.isConnected).toBe(false)
  await act(async () => draws[0].finish())
  rerender(view(2))
  await waitFor(() => expect(draws).toHaveLength(2))
  rerender(view(3))
  await waitFor(() => expect(draws).toHaveLength(3))
  await act(async () => draws[1].finish())
  expect(container.querySelector("canvas")).toBe(draws[0].canvas)
  await act(async () => draws[2].finish())
  expect(container.querySelector("canvas")).toBe(draws[2].canvas)
  expect(painted.mock.calls).toEqual([[1], [3]])
  fireEvent.click(screen.getByRole("button", { name: FILE_WORDS.pdf.next }))
  await waitFor(() => expect(draws).toHaveLength(4))
  expect(screen.getByText(FILE_WORDS.pdf.page(1, 2))).toBeVisible()
  await act(async () => draws[3].finish())
  expect(screen.getByText(FILE_WORDS.pdf.page(2, 2))).toBeVisible()
  fireEvent.click(screen.getByRole("button", { name: FILE_WORDS.pdf.in }))
  await waitFor(() => expect(draws).toHaveLength(5))
  expect(screen.getByText("100%")).toBeVisible()
  await act(async () => draws[4].finish())
  expect(screen.getByText("125%")).toBeVisible()
})
