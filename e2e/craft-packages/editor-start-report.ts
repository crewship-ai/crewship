import type { ConsoleMessage, Page, Request } from "@playwright/test"

const SAID: Record<string, string> = {
  "code-asked": "editor asked for its code",
  hello: "editor said hello",
  loaded: "editor page loaded",
}

/**
 * Reports each step an editor's frame takes before it is ready: its page, its WebAssembly, its load event and its
 * first two messages. A start that stops without an error then shows which step never came. Only fixed names, HTTP
 * codes and times go out, never an address, a message body or a console text. It only watches: a report that cannot
 * start or end says so and fails nothing.
 */
export async function watchEditorStart(page: Page, app: string, mark: (stage: string) => void): Promise<() => Promise<void>> {
  const origin = new URL(page.url()).origin
  const part = (request: Request) => {
    const url = new URL(request.url())
    if (url.origin !== origin || !url.pathname.startsWith("/_editor/b/")) return
    if (url.pathname.endsWith("/index.html")) return "editor page"
    // The page hands the code over from its cache; an editor it does not answer downloads it itself.
    if (url.pathname.endsWith(".wasm")) return request.frame() === page.mainFrame() ? "editor code for the page" : "editor code for the editor"
  }
  const requested = (request: Request) => { const what = part(request); if (what) mark(`${what} requested`) }
  const failed = (request: Request) => { const what = part(request); if (what) mark(`${what} failed`) }
  const finished = async (request: Request) => {
    const what = part(request)
    if (what) mark(`${what} HTTP ${(await request.response().catch(() => null))?.status() ?? 0}`)
  }
  const said = (entry: ConsoleMessage) => {
    const step = entry.text().match(/^craft-gate-start:([a-z-]+)$/)?.[1]
    if (step && Object.hasOwn(SAID, step)) mark(SAID[step])
  }
  const crashed = () => mark("page crashed")
  page.on("request", requested)
  page.on("requestfailed", failed)
  page.on("requestfinished", finished)
  page.on("console", said)
  page.on("crash", crashed)
  const watching = page.evaluate(app => {
    const say = (step: string) => console.debug("craft-gate-start:" + step)
    const title = app === "wordcraft" ? "WordCraft editor" : "GridCraft editor"
    const selector = `iframe[title="${title}"][sandbox="allow-scripts"]`
    const message = (event: MessageEvent) => {
      // The sandbox makes the origin opaque. Only an editor window can report a step.
      if (event.origin !== "null" || !event.source) return
      const frames = document.querySelectorAll<HTMLIFrameElement>(selector)
      if (!Array.from(frames).some(frame => event.source === frame.contentWindow)) return
      const { data } = event
      if (data?.type === "crewship:editor-code") say("code-asked")
      else if (data?.type === app + ":hello") say("hello")
    }
    const load = ({ target }: Event) => { if (target instanceof HTMLIFrameElement && target.matches(selector)) say("loaded") }
    let last = performance.now(), longest = 0
    const beat = setInterval(() => { const now = performance.now(); longest = Math.max(longest, now - last - 100); last = now }, 100)
    window.addEventListener("message", message)
    document.addEventListener("load", load, true)
    Object.assign(window, { craftGateStart: () => {
      clearInterval(beat)
      window.removeEventListener("message", message)
      document.removeEventListener("load", load, true)
      return Math.round(Math.max(longest, performance.now() - last - 100))
    } })
  }, app)
  const stuck = "no answer"
  const within = <T>(work: Promise<T>) => Promise.race([
    work.catch(() => stuck),
    new Promise<string>(resolve => setTimeout(resolve, 2000, stuck)),
  ])
  if (await within(watching) === stuck) mark("page's messages not watched")
  return async () => {
    const longest = await within(page.evaluate(() => (window as unknown as { craftGateStart(): number }).craftGateStart()))
    mark(`page's longest stall ${longest === stuck ? stuck : `${longest}ms`}`)
    page.off("request", requested)
    page.off("requestfailed", failed)
    page.off("requestfinished", finished)
    page.off("console", said)
    page.off("crash", crashed)
  }
}
