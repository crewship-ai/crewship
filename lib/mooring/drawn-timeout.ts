const RECHECK_MS = 100

/**
 * A deadline for something only a drawn editor can answer. The editors take the page's requests in an animation frame,
 * and a browser gives none to a frame that is not displayed (a closed panel, a tab in the background). Silence means
 * nothing then: the time starts once the editor is drawn again. Returns what cancels it.
 */
export function drawnTimeout(expire: () => void, ms: number, drawn: () => boolean = () => true): () => void {
  let timer: ReturnType<typeof setTimeout>
  // Checked along the way too: a frame hidden for most of its time was not given that time.
  let left = ms
  const step = () => {
    const wait = Math.min(left, RECHECK_MS)
    timer = setTimeout(() => {
      if (!drawn()) left = ms
      else left -= wait
      if (left <= 0) expire()
      else step()
    }, drawn() ? wait : RECHECK_MS)
  }
  step()
  return () => clearTimeout(timer)
}

/** Whether the browser gives this frame animation frames now. A frame of another origin gets none out of view either. */
export function frameDrawn(frame: HTMLIFrameElement): boolean {
  if (document.visibilityState === "hidden") return false
  if (typeof frame.checkVisibility === "function" && !frame.checkVisibility()) return false
  const box = frame.getBoundingClientRect()
  // Without a layout there is nothing to tell from.
  if (!box.width || !box.height) return true
  return box.bottom > 0 && box.right > 0 && box.top < window.innerHeight && box.left < window.innerWidth
}
