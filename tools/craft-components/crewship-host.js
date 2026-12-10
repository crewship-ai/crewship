// Crewship host bridge for a Craft file application (PDF, CAD, FigCraft).
//
// The build script copies this file into the editor bundle and loads it before the app's module.
// The app runs in Crewship's sandboxed editor frame (an opaque origin), where the upstream
// craft-web-host "parent" transport refuses to run, so the app is hosted in "page" mode: its
// messages are CustomEvents on its canvas (craft-libs crates/web-host, contract version 1).
//
// This bridge joins the two sides:
//   - Mooring: it says `<app>:hello {protocol: 1, bundle}` to the parent once, and takes the
//     private MessagePort the parent transfers in `<app>:connect`. Nothing else is read from or
//     sent to the window channel.
//   - web-host: it forwards `<app>:ready/save/dirty/failed` from the canvas to the port, and
//     `open/saved/set-access` from the port to the canvas.
// Read-only is enforced here as well as on the server: while read-only, a save is dropped and
// answered `save-refused`, and keyboard input to the app is stopped before the app sees it.
(() => {
  "use strict"
  const script = document.currentScript
  const app = script && script.dataset.app
  if (!app || !/^[a-z][a-z0-9]{1,23}craft$/.test(app)) return
  const bundle = (/\/b\/([0-9a-f]{64})\//.exec(location.pathname) || [])[1]
  if (!bundle || window.parent === window) return
  const MAX_BYTES = 32 * 1024 * 1024
  let port = null
  let canvas = null
  let readOnly = true // until the host says otherwise
  let appReady = null // the app's ready detail, once it sent one
  const pendingOpen = []
  const send = (message, transfer) => { if (port) port.postMessage({ ...message, protocol: 1 }, transfer || []) }
  const dispatch = (kind, detail) => {
    if (canvas) canvas.dispatchEvent(new CustomEvent(`${app}:${kind}`, { detail }))
  }
  const deliverOpen = message => {
    if (!appReady) { pendingOpen.push(message); return }
    const bytes = new Uint8Array(message.bytes)
    dispatch("open", { name: message.name, bytes: bytes.buffer })
    send({ type: "opened", requestId: message.requestId })
  }

  // The private port: the only channel for documents.
  const onPortMessage = event => {
    const m = event.data
    if (!m || typeof m !== "object" || m.protocol !== 1 || typeof m.type !== "string") return
    switch (m.type) {
      case "open":
        if (typeof m.requestId !== "string" || typeof m.name !== "string" || !(m.bytes instanceof ArrayBuffer) || m.bytes.byteLength > MAX_BYTES) return
        deliverOpen(m)
        return
      case "set-access":
        readOnly = m.readOnly !== false
        send({ type: "access", requestId: m.requestId, readOnly })
        return
      case "saved":
        if (typeof m.id === "string") dispatch("saved", { id: m.id })
        return
    }
  }
  const onWindowMessage = event => {
    if (event.source !== window.parent || port) return
    const m = event.data
    if (!m || typeof m !== "object" || m.type !== `${app}:connect` || m.protocol !== 1 || !event.ports || event.ports.length !== 1) return
    port = event.ports[0]
    port.onmessage = onPortMessage
    port.start()
    window.removeEventListener("message", onWindowMessage)
    if (appReady) send({ type: "ready", appVersion: appReady.appVersion })
  }
  window.addEventListener("message", onWindowMessage)

  // Keyboard input never reaches the app while read-only. Pointer input still pans and zooms;
  // nothing it changes can be saved.
  const guard = event => {
    if (!readOnly) return
    const nav = ["ArrowUp", "ArrowDown", "ArrowLeft", "ArrowRight", "PageUp", "PageDown", "Home", "End", "Tab", "Escape"]
    if (event.type === "keydown" && nav.includes(event.key) && !event.ctrlKey && !event.metaKey && !event.altKey) return
    event.stopImmediatePropagation()
    event.preventDefault()
  }
  for (const type of ["keydown", "keypress", "keyup", "paste", "cut", "drop", "beforeinput"]) window.addEventListener(type, guard, true)

  const attach = () => {
    canvas = document.querySelector("canvas")
    if (!canvas) return false
    canvas.setAttribute("data-host", "page")
    canvas.addEventListener(`${app}:ready`, event => {
      const d = event.detail || {}
      appReady = { appVersion: typeof d.appVersion === "string" ? d.appVersion.slice(0, 64) : "" }
      dispatch("host", { version: "1" })
      send({ type: "ready", appVersion: appReady.appVersion })
      for (const m of pendingOpen.splice(0)) deliverOpen(m)
    })
    canvas.addEventListener(`${app}:dirty`, event => {
      send({ type: "dirty", dirty: Boolean(event.detail && event.detail.dirty) })
    })
    canvas.addEventListener(`${app}:failed`, event => {
      const d = event.detail || {}
      send({ type: "failed", error: String(d.error || "").slice(0, 512), ...(typeof d.id === "string" ? { id: d.id } : {}) })
    })
    canvas.addEventListener(`${app}:save`, event => {
      const d = event.detail || {}
      const id = typeof d.id === "string" ? d.id.slice(0, 128) : undefined
      if (readOnly) { send({ type: "save-refused", reason: "read_only", ...(id ? { id } : {}) }); return }
      if (!(d.bytes instanceof ArrayBuffer) || !d.bytes.byteLength || d.bytes.byteLength > MAX_BYTES) {
        send({ type: "save-refused", reason: "too_large", ...(id ? { id } : {}) })
        return
      }
      const bytes = d.bytes.slice(0)
      send({ type: "save", name: String(d.name || "document").slice(0, 255), bytes, saveAs: d.saveAs === true, ...(id ? { id } : {}) }, [bytes])
    })
    // The parent accepts the hello only after its frame's load event, which follows this window's.
    const hello = () => setTimeout(() => window.parent.postMessage({ type: `${app}:hello`, protocol: 1, bundle }, "*"), 0)
    if (document.readyState === "complete") hello()
    else window.addEventListener("load", hello, { once: true })
    return true
  }
  if (!attach()) document.addEventListener("DOMContentLoaded", attach, { once: true })
})()
