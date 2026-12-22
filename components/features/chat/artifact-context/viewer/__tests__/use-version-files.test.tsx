import { act, cleanup, render } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"
import { useRef } from "react"
import { useVersionFiles } from "../use-version-files"

const read = vi.hoisted(() => vi.fn())
vi.mock("../../projects/client", () => ({ fetchArtifactFile: read, artifactFileUrl: () => "/api/x" }))
afterEach(() => { cleanup(); read.mockReset() })

const files = Array.from({ length: 10 }, (_, i) => ({ path: `p/${i}.png`, sha256: String(i).repeat(64), size: 1, media_type: "image/png", inline: true }))
function Host({ version }: { version: number }) {
  const ref = useRef<HTMLIFrameElement>(null)
  return <><iframe ref={ref} title="f" />{useVersionFiles(ref, { workspaceId: "ws", slug: "s", version, files }, false).viewer}</>
}

it("reads at most four files at once, ignores other windows and unlisted paths, and stops when the version changes", async () => {
  const done: (() => void)[] = []
  read.mockImplementation(() => new Promise(resolve => done.push(() => resolve(new ArrayBuffer(1)))))
  const view = render(<Host version={1} />)
  // happy-dom gives an empty frame no window of its own.
  const frame = { postMessage: vi.fn() } as unknown as Window
  Object.defineProperty(document.querySelector("iframe")!, "contentWindow", { value: frame })
  const ask = (path: string, source: Window = frame) => act(async () => { window.dispatchEvent(Object.assign(new Event("message"), { source, data: { type: "crewship-artifact-file", path } })) })
  await ask("p/0.png", window); await ask("p/secret.png")
  expect(read).not.toHaveBeenCalled()
  for (const file of files) await ask(file.path)
  expect(read).toHaveBeenCalledTimes(4)
  await act(async () => { done[0]() })
  expect(read).toHaveBeenCalledTimes(5)
  view.rerender(<Host version={2} />)
  expect(read.mock.calls.every(call => (call[4] as AbortSignal).aborted)).toBe(true)
  await act(async () => { done.forEach(finish => finish()) })
  expect(read).toHaveBeenCalledTimes(5)
})
