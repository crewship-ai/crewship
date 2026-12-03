/** Scrollable ancestors of an element with their offsets now; the returned function puts them back. */
export function snapshotScroll(element: Element | null | undefined): () => void {
  const kept: [Element, number, number][] = []
  for (let node = element?.parentElement ?? null; node; node = node.parentElement) {
    if (node.scrollHeight > node.clientHeight || node.scrollTop > 0) kept.push([node, node.scrollTop, node.scrollLeft])
  }
  return () => { for (const [node, top, left] of kept) { node.scrollTop = top; node.scrollLeft = left } }
}

/**
 * After a document closes, the keyboard goes back to the thread card that opened it and the thread stays where it
 * was (P15). When the card is gone (virtualised away, deleted), the fallback takes it.
 */
export function returnFocusToOpener(opener: Element | null | undefined, fallback?: () => void) {
  const restore = snapshotScroll(opener)
  if (opener instanceof HTMLElement && opener.isConnected) opener.focus({ preventScroll: true })
  else fallback?.()
  restore()
}
