// Slide shows of a presentation, started by Crewship's Present button.
//
// The build script copies this file into DeckCraft's editor bundle, next to the shared
// crewship-host.js that carries the document. It holds no document and saves nothing:
//   - from the parent, once: `deckcraft:show-connect {protocol: 1}` with a private MessagePort.
//   - on that port, from the parent: `start` and `end`; to the parent: `started`, `ended`, `failed`.
// It drives DeckCraft through its own page API (`window.deckcraft`, craft-web-api).
(() => {
  "use strict"
  if (window.parent === window) return
  const POLL_MS = 300
  let port = null
  let show = null // what ui.inspect says about the running show, {} until the first answer
  const send = type => { if (port) port.postMessage({ type, protocol: 1 }) }
  const request = (method, params) => {
    const api = window.deckcraft
    return api && typeof api.request === "function" ? api.request(method, params || {}) : Promise.reject(new Error("not ready"))
  }
  const wait = ms => new Promise(resolve => setTimeout(resolve, ms))

  const start = async () => {
    if (show) return
    show = {}
    try {
      // Presenter view opens a second window, which this frame may not do.
      await request("command", { command: "show.presenter", params: { on: false } })
      await request("show.start", { from: 0 })
      const canvas = document.querySelector("canvas")
      if (canvas) canvas.focus()
      send("started")
      for (;;) {
        const state = await request("ui.inspect")
        if (!state || !state.showing) break
        show = state.showing
        await wait(POLL_MS)
      }
      send("ended")
    } catch {
      send("failed")
    } finally {
      show = null
    }
  }
  const end = () => { if (show) request("show.end").catch(() => {}) }

  // The show listens on DeckCraft's canvas. A key that lands on the page instead (nothing in it has
  // the focus yet) goes to the show here, also for someone who only views the presentation.
  const KEYS = { ArrowRight: "right", ArrowLeft: "left", ArrowDown: "down", ArrowUp: "up", PageDown: "PageDown", PageUp: "PageUp", Home: "Home", End: "End", " ": "space", Enter: "enter", Escape: "escape" }
  window.addEventListener("keydown", event => {
    const key = KEYS[event.key]
    if (!show || !key || event.target !== document.body || event.ctrlKey || event.metaKey || event.altKey) return
    event.stopImmediatePropagation()
    event.preventDefault()
    // After the last slide a key would reach the editor, so it ends the show instead.
    if (show.ended || key === "escape") end()
    else request("ui.key", { key }).catch(() => {})
  }, true)

  const connect = event => {
    if (event.source !== window.parent || port) return
    const m = event.data
    if (!m || typeof m !== "object" || m.type !== "deckcraft:show-connect" || m.protocol !== 1 || !event.ports || event.ports.length !== 1) return
    window.removeEventListener("message", connect)
    port = event.ports[0]
    port.onmessage = e => {
      const c = e.data
      if (!c || typeof c !== "object" || c.protocol !== 1) return
      if (c.type === "start") void start()
      if (c.type === "end") end()
    }
    port.start()
  }
  window.addEventListener("message", connect)
})()
