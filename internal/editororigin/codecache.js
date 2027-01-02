// The browser gives a credentialless frame no lasting HTTP cache, so an editor
// downloaded its whole WebAssembly on every opening. Studio, which has one,
// hands the file over instead: lib/mooring/editor-code.ts answers this script.
// The server puts it before the editor's own scripts (codecache.go).
(() => {
  "use strict"
  const own = window.fetch
  const directory = new URL("./", location.href).href
  const { port1, port2 } = new MessageChannel()
  let asked = false
  window.parent.postMessage({ type: "crewship:editor-code", protocol: 1 }, "*", [port2])
  const nameOf = input => {
    try {
      const { href } = new URL(input instanceof Request ? input.url : String(input), location.href)
      const name = href.startsWith(directory) ? href.slice(directory.length) : ""
      return /^[\w./-]+\.wasm$/.test(name) ? name : null
    } catch { return null }
  }
  window.fetch = function (input, init) {
    const name = asked ? null : nameOf(input)
    if (!name) return own.call(window, input, init)
    asked = true
    return new Promise(resolve => {
      let settled = false
      const settle = response => { settled = true; clearTimeout(timer); resolve(response) }
      const download = () => { if (!settled) settle(own.call(window, input, init)) }
      // A page that does not answer, or whose own request hangs, costs this long once.
      let timer = setTimeout(download, 1500)
      port1.onmessage = ({ data }) => {
        // Too late: the frame downloads it already.
        if (settled) { if (data instanceof ReadableStream) data.cancel().catch(() => {}); return }
        if (data === "coming") { clearTimeout(timer); timer = setTimeout(download, 8000); return }
        if (data instanceof ReadableStream) settle(new Response(data, { headers: { "Content-Type": "application/wasm" } }))
        else download()
      }
      port1.postMessage(name)
    })
  }
})()
