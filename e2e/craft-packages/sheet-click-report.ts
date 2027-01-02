import type { ConsoleMessage, Frame, Page, Response } from "@playwright/test"

// The gate's log is public and keeps no screenshot. This says there why a click and a key did not open a cell:
// what page and editor reported since the start, where the click landed and whether the editor still draws.
// It only listens while the test runs. Everything it asks the page comes after the failure.

const MOST = 150
const ANSWER_MS = 4_000
type Point = { x: number; y: number }
type Seen = { atMs: number; what: string; on: string; focus: string; size: string }

/** No query, no fragment and nothing long enough to be a token, a key or an id. Plain lowercase names stay. */
export function withoutSecrets(text: string) {
  return text
    .replace(/\b(?:https?|wss?|blob):[^\s"'<>)]+/g, url => url.replace(/[?#].*$/, ""))
    .replace(/[?&][\w.-]+=[^\s"'<>)]*/g, "")
    .replace(/[\w.+-]+@[\w-]+(?:\.[\w-]+)+/g, "[mail]")
    .replace(/[A-Za-z0-9_+=-]{24,}/g, word => /^[a-z=-]+$/.test(word) ? word : "[removed]")
    .replace(/\s+/g, " ")
    .slice(0, 600)
}

export async function watchSheetClick(page: Page) {
  const started = Date.now()
  const lines: string[] = []
  const note = (text: string) => { if (lines.length < MOST) lines.push(`+${Date.now() - started} ms ${withoutSecrets(text)}`) }
  page.on("console", (message: ConsoleMessage) => note(`console ${message.type()}: ${message.text()}`))
  page.on("pageerror", error => note(`page error: ${error.message}`))
  page.on("crash", () => note("the page crashed"))
  page.on("framenavigated", frame => note(`${frame === page.mainFrame() ? "page" : "frame"} navigated: ${frame.url()}`))
  page.on("framedetached", frame => note(`frame removed: ${frame.url()}`))
  page.on("requestfailed", request => note(`request failed: ${request.method()} ${request.url()} ${request.failure()?.errorText ?? ""}`))
  page.on("response", (response: Response) => {
    if (response.status() >= 400 || response.url().includes("/craft/")) note(`${response.status()} ${response.request().method()} ${response.url()}`)
  })
  // Runs in the page and in the editor's frame. No typed text is kept, only that a key came.
  await page.addInitScript(most => {
    const name = (target: unknown) => target === window ? "window" : target === document ? "document" : target instanceof Element ? target.tagName : "?"
    const seen: Seen[] = []
    Object.assign(window, { __sheetClickSeen: seen })
    const keep = (what: string, on: string) => {
      const canvas = document.querySelector("canvas")
      seen.push({ atMs: Math.round(performance.timeOrigin + performance.now()), what, on, focus: name(document.activeElement), size: `${innerWidth}x${innerHeight} canvas ${canvas?.width ?? 0}x${canvas?.height ?? 0}` })
      if (seen.length > most) seen.shift()
    }
    for (const kind of ["pointerdown", "pointerup", "keydown", "focus", "blur"]) {
      window.addEventListener(kind, event => keep(kind, name(event.target) + (event instanceof PointerEvent ? ` ${Math.round(event.clientX)},${Math.round(event.clientY)}` : "")), { capture: true, passive: true })
    }
    window.addEventListener("resize", () => keep("resize", "window"))
    // The page can lock or hide the editor for a moment, which takes its keyboard. Seconds later nothing shows it.
    const locks = ["data-return-check", "data-editing", "data-dirty", "inert", "style", "aria-hidden", "tabindex"]
    new MutationObserver(changes => {
      for (const { target, attributeName } of changes) {
        const at = target as Element
        if (at !== document.documentElement && at.tagName !== "IFRAME" && !at.matches('[data-testid="sheet-panel-state"]') && attributeName !== "inert") continue
        const value = at.getAttribute(attributeName!)
        keep(`${attributeName} ${value === null ? "removed" : `is "${value}"`}`, at.getAttribute("data-testid") ?? at.tagName)
      }
    }).observe(document, { subtree: true, attributes: true, attributeFilter: locks })
    document.addEventListener("webglcontextlost", () => keep("the editor lost its drawing context", "canvas"), true)
  }, MOST)

  const ask = async (what: string, job: () => Promise<unknown>) => {
    let late: ReturnType<typeof setTimeout> | undefined
    const answer = await Promise.race([
      job().catch((error: Error) => `not known: ${error.message}`),
      new Promise(resolve => { late = setTimeout(() => resolve(`no answer in ${ANSWER_MS} ms`), ANSWER_MS) }),
    ])
    clearTimeout(late)
    const items = Array.isArray(answer) ? answer : [answer]
    return `${what}:${items.map(item => `\n    ${withoutSecrets(typeof item === "string" ? item : JSON.stringify(item))}`).join("") || " none"}`
  }

  /** `clicked`: where in the editor's frame the test clicked. */
  return async (frame: Frame, clicked: Point[]) => {
    const seenIn = (where: Page | Frame) => where.evaluate(from => {
      const seen = (window as unknown as { __sheetClickSeen?: Seen[] }).__sheetClickSeen ?? []
      return seen.map(({ atMs, what, on, focus, size }) => `+${atMs - from} ms ${what} on ${on}, focus ${focus}, ${size}`)
    }, started)
    const draws = (where: Page | Frame) => where.evaluate(() => new Promise<string>(resolve => {
      let frames = 0
      const count = () => { frames++; requestAnimationFrame(count) }
      requestAnimationFrame(count)
      setTimeout(() => resolve(`${frames} animation frames in 1 s, ${document.visibilityState}, window focus ${document.hasFocus()}`), 1_000)
    }))
    const focus = (where: Page | Frame) => where.evaluate(() => {
      const at = document.activeElement
      return at ? `${at.tagName} ${at.getAttribute("title") ?? at.getAttribute("aria-label") ?? at.getAttribute("data-testid") ?? ""}` : "nothing"
    })
    const parts = await Promise.all([
      ask("Focus in the page", () => focus(page)),
      ask("Focus in the editor", () => focus(frame)),
      ask("The page draws", () => draws(page)),
      ask("The editor draws", () => draws(frame)),
      ask("Editor frame and what covers the clicks in the page", () => page.evaluate(points => [...document.querySelectorAll("iframe")].flatMap(at => {
        const box = at.getBoundingClientRect(), style = getComputedStyle(at)
        const over = points.map(({ x, y }) => {
          const hit = document.elementFromPoint(box.x + x, box.y + y)
          return `${x},${y} -> ${hit === at ? "the frame itself" : hit ? `${hit.tagName} ${hit.getAttribute("role") ?? ""} ${hit.getAttribute("data-testid") ?? ""} ${(hit.textContent ?? "").slice(0, 80)}` : "nothing"}`
        })
        return [`${at.title}: ${Math.round(box.x)},${Math.round(box.y)} ${Math.round(box.width)}x${Math.round(box.height)}, inert ${Boolean(at.closest("[inert]"))}, pointer events ${style.pointerEvents}, opacity ${style.opacity}, visibility ${style.visibility}`, ...over]
      }), clicked)),
      ask("Canvas and what is under the clicks in the editor", () => frame.evaluate(points => {
        const canvases = [...document.querySelectorAll("canvas")].map(at => {
          const box = at.getBoundingClientRect()
          return `canvas ${Math.round(box.x)},${Math.round(box.y)} ${Math.round(box.width)}x${Math.round(box.height)}, bitmap ${at.width}x${at.height}, scale ${devicePixelRatio}`
        })
        return [...canvases, ...points.map(({ x, y }) => `${x},${y} -> ${document.elementFromPoint(x, y)?.tagName ?? "nothing"}`)]
      }, clicked)),
      ask("Lock and label", () => page.evaluate(() => [...document.querySelectorAll('[data-testid="sheet-panel-state"]')].map(at =>
        [...at.attributes].filter(({ name }) => name.startsWith("data-")).map(({ name, value }) => `${name}=${value}`).join(" ") + ` | ${(at as HTMLElement).innerText}`))),
      ask("Dialogs and notices in the page", () => page.evaluate(() => [...document.querySelectorAll('[role="dialog"],[role="alertdialog"],[role="alert"],[role="status"]')]
        .filter(at => at.getClientRects().length > 0 && at.textContent?.trim()).map(at => `${at.getAttribute("role")}: ${(at as HTMLElement).innerText}`))),
      ask("Text in the editor's frame", () => frame.evaluate(() => document.body.innerText)),
      // A dialog or a menu of the editor is drawn on the canvas: only the editor itself knows of it.
      ask("The editor about itself", () => frame.evaluate(async () => {
        const editor = (window as unknown as { gridcraft?: { uiInspect?: () => Promise<unknown> } }).gridcraft
        return editor?.uiInspect ? JSON.stringify(await editor.uiInspect()) : "it does not say"
      })),
      ask("Events in the page", () => seenIn(page)),
      ask("Events in the editor", () => seenIn(frame)),
    ])
    console.log(["The cell did not open after the click. No text of the workbook follows.", ...parts, `Console, errors and requests:${lines.map(line => `\n    ${line}`).join("") || " none"}`].join("\n  "))
  }
}
