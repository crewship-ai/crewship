// @vitest-environment node
import { readFileSync } from "node:fs"
import { join } from "node:path"
import { expect, it } from "vitest"

// tools/craft-components/crewship-host.js runs inside a file application's editor frame. It says
// hello to the parent once, takes the private port, forwards the app's page-transport events, and
// refuses saves while read-only.
it("bridges the Mooring port to the app's page transport and enforces read-only", async () => {
  const src = readFileSync(join(process.cwd(), "tools/craft-components/crewship-host.js"), "utf8")
  type Listener = (event: { type: string; detail?: Record<string, unknown> }) => void
  const windowListeners: Record<string, ((event: unknown) => void)[]> = {}
  const canvasListeners: Record<string, Listener[]> = {}
  const posted: Record<string, unknown>[] = [], portSent: Record<string, unknown>[] = []
  const canvas = {
    attrs: {} as Record<string, string>,
    setAttribute(key: string, value: string) { this.attrs[key] = value },
    addEventListener(type: string, fn: Listener) { (canvasListeners[type] ??= []).push(fn) },
    dispatchEvent(event: { type: string; detail?: Record<string, unknown> }) { (canvasListeners[event.type] ?? []).forEach(fn => fn(event)); return true },
  }
  const parent = { postMessage(message: Record<string, unknown>) { posted.push(message) } }
  class Custom { constructor(readonly type: string, init?: { detail?: Record<string, unknown> }) { this.detail = init?.detail } detail?: Record<string, unknown> }
  const scope = {
    window: { parent, addEventListener(type: string, fn: (event: unknown) => void) { (windowListeners[type] ??= []).push(fn) }, removeEventListener() {} },
    location: { pathname: `/_editor/b/${"a".repeat(64)}/index.html` },
    document: { currentScript: { dataset: { app: "pdfcraft" } }, readyState: "complete", querySelector: () => canvas, addEventListener() {} },
    CustomEvent: Custom,
  }
  new Function("window", "location", "document", "CustomEvent", "setTimeout", src)(scope.window, scope.location, scope.document, Custom, setTimeout)
  await new Promise(resolve => setTimeout(resolve, 5))
  expect(posted).toEqual([{ type: "pdfcraft:hello", protocol: 1, bundle: "a".repeat(64) }])
  expect(canvas.attrs["data-host"]).toBe("page")

  const port = { postMessage(message: Record<string, unknown>) { portSent.push(message) }, start() {}, onmessage: null as null | ((event: { data: unknown }) => void) }
  // A message from anything but the parent is ignored.
  windowListeners.message[0]({ source: {}, data: { type: "pdfcraft:connect", protocol: 1 }, ports: [port] })
  expect(port.onmessage).toBeNull()
  windowListeners.message[0]({ source: parent, data: { type: "pdfcraft:connect", protocol: 1 }, ports: [port] })
  canvas.dispatchEvent(new Custom("pdfcraft:ready", { detail: { appVersion: "0.23.2" } }))
  expect(portSent.at(-1)).toMatchObject({ type: "ready", appVersion: "0.23.2", protocol: 1 })

  let opened: Record<string, unknown> | undefined
  canvasListeners["pdfcraft:open"] = [event => { opened = event.detail }]
  port.onmessage!({ data: { protocol: 1, type: "open", requestId: "r1", name: "document.pdf", bytes: new Uint8Array([37, 80, 68, 70]).buffer } })
  expect(opened?.name).toBe("document.pdf")
  expect(portSent.at(-1)).toMatchObject({ type: "opened", requestId: "r1" })

  // Read-only until the host says otherwise: the save never reaches the port.
  canvas.dispatchEvent(new Custom("pdfcraft:save", { detail: { name: "x.pdf", bytes: new Uint8Array([1]).buffer } }))
  expect(portSent.at(-1)).toMatchObject({ type: "save-refused", reason: "read_only" })
  port.onmessage!({ data: { protocol: 1, type: "set-access", requestId: "a", readOnly: false } })
  expect(portSent.at(-1)).toMatchObject({ type: "access", readOnly: false })
  canvas.dispatchEvent(new Custom("pdfcraft:save", { detail: { name: "x.pdf", bytes: new Uint8Array([1, 2]).buffer, id: "s1" } }))
  expect(portSent.at(-1)).toMatchObject({ type: "save", id: "s1", name: "x.pdf" })
  expect((portSent.at(-1)!.bytes as ArrayBuffer).byteLength).toBe(2)

  let saved: Record<string, unknown> | undefined
  canvasListeners["pdfcraft:saved"] = [event => { saved = event.detail }]
  port.onmessage!({ data: { protocol: 1, type: "saved", id: "s1" } })
  expect(saved).toEqual({ id: "s1" })
})
