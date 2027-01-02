import { act, cleanup, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"
import { useRef } from "react"
import { ArtifactRequestError } from "../../projects/client"
import { useVersionFiles } from "../use-version-files"

const read = vi.hoisted(() => vi.fn())
vi.mock("../../projects/client", async original => ({ ...await original<typeof import("../../projects/client")>(), fetchArtifactFile: read, artifactFileUrl: () => "/api/x" }))
afterEach(() => { cleanup(); read.mockReset() })

const files = Array.from({ length: 10 }, (_, i) => ({ path: `p/${i}.png`, sha256: String(i).repeat(64), size: 1, media_type: "image/png", inline: true }))
function Host({ version, onRefused }: { version: number; onRefused?: () => void }) {
  const ref = useRef<HTMLIFrameElement>(null)
  return <><iframe ref={ref} title="f" />{useVersionFiles(ref, { workspaceId: "ws", slug: "s", version, files, onRefused }, false).viewer}</>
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

it("offers a failed image again, asks for the artifact when it is refused, and never downloads one file twice at once", async () => {
  const onRefused = vi.fn()
  read.mockRejectedValueOnce(new ArtifactRequestError(404, "artifact_file_missing", ""))
  render(<Host version={1} onRefused={onRefused} />)
  const frame = { postMessage: vi.fn() } as unknown as Window
  Object.defineProperty(document.querySelector("iframe")!, "contentWindow", { value: frame })
  const send = (type: string, path: string) => act(async () => { window.dispatchEvent(Object.assign(new Event("message"), { source: frame, data: { type, path } })) })
  await send("crewship-artifact-file", "p/0.png")
  expect(screen.getByRole("alert")).toHaveTextContent("0.png could not be loaded.")
  expect(onRefused).not.toHaveBeenCalled()
  // Access is gone now, and then the read works.
  read.mockRejectedValueOnce(new ArtifactRequestError(404, "not_found", ""))
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Try again" })) })
  expect(onRefused).toHaveBeenCalledTimes(1)
  read.mockResolvedValueOnce(new ArrayBuffer(1))
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Try again" })) })
  expect(screen.queryByRole("alert")).toBeNull()
  expect(frame.postMessage).toHaveBeenLastCalledWith(expect.objectContaining({ path: "p/0.png", bytes: expect.anything() }), "*", expect.anything())
  files.push({ path: "a.zip", sha256: "a".repeat(64), size: 1, media_type: "application/zip", inline: false })
  read.mockClear(); read.mockImplementation(() => new Promise(() => {}))
  await send("crewship-artifact-file-open", "a.zip"); await send("crewship-artifact-file-open", "a.zip")
  expect(read).toHaveBeenCalledTimes(1)
  files.pop()
})
